package internal

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	emailVerificationTTL      = 24 * time.Hour
	emailVerificationCooldown = 60 * time.Second
	emailDeliveryTimeout      = 10 * time.Second
	emailVerificationPath     = "/api/v1/auth/email/verify"
	emailVerificationDonePath = "/auth/email/verified"
)

var errEmailDelivery = errors.New("email delivery failed")

// EmailDelivery isolates SMTP from the HTTP/auth flow so tests can capture
// verification messages without a network dependency.
type EmailDelivery interface {
	SendVerification(ctx context.Context, to, link string) error
}

type logEmailDelivery struct {
	logger *slog.Logger
}

func (d logEmailDelivery) SendVerification(_ context.Context, _ string, link string) error {
	if d.logger != nil {
		// The link is only logged when SMTP is intentionally absent in
		// development. Do not include the recipient address.
		d.logger.Warn("email verification link (development fallback)", "link", link)
	}
	return nil
}

type unavailableEmailDelivery struct {
	err error
}

func (d unavailableEmailDelivery) SendVerification(context.Context, string, string) error {
	return d.err
}

type smtpEndpoint struct {
	address     string
	host        string
	auth        smtp.Auth
	from        *mail.Address
	implicitTLS bool
}

type smtpEmailDelivery struct {
	endpoint smtpEndpoint
	timeout  time.Duration
	// tlsConfig overrides the client TLS settings for implicit-TLS (smtps://)
	// connections. Tests inject a trust pool here; production leaves it nil.
	tlsConfig *tls.Config
}

// plainAuthOverTLS implements PLAIN for connections that are already protected
// by TLS (implicit TLS, e.g. port 465). smtp.PlainAuth refuses to send
// credentials unless the client upgraded the connection itself via STARTTLS,
// which never happens for an implicit-TLS session.
type plainAuthOverTLS struct {
	username string
	password string
}

func (a plainAuthOverTLS) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (plainAuthOverTLS) Next(_ []byte, more bool) ([]byte, error) {
	// PLAIN sends the credential in the initial response, so the server
	// answers 235 without a challenge. A real challenge is unexpected.
	if more {
		return nil, errors.New("unexpected SMTP authentication challenge")
	}
	return nil, nil
}

func newEmailDelivery(cfg Config, logger *slog.Logger) EmailDelivery {
	if strings.TrimSpace(cfg.SMTPURL) == "" {
		if cfg.Env == "" || cfg.Env == "development" {
			return logEmailDelivery{logger: logger}
		}
		return unavailableEmailDelivery{err: errors.New("SMTP is not configured")}
	}
	delivery, err := newSMTPEmailDelivery(cfg.SMTPURL, cfg.EmailFrom)
	if err != nil {
		return unavailableEmailDelivery{err: err}
	}
	return delivery
}

func newSMTPEmailDelivery(rawURL, rawFrom string) (*smtpEmailDelivery, error) {
	endpoint, err := parseSMTPEndpoint(rawURL, rawFrom)
	if err != nil {
		return nil, err
	}
	return &smtpEmailDelivery{endpoint: endpoint, timeout: emailDeliveryTimeout}, nil
}

func parseSMTPEndpoint(rawURL, rawFrom string) (smtpEndpoint, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		// Do not include the raw URL: it may contain SMTP credentials.
		return smtpEndpoint{}, errors.New("SMTP URL is invalid")
	}
	if u.Scheme != "smtp" && u.Scheme != "smtps" {
		return smtpEndpoint{}, fmt.Errorf("unsupported SMTP URL scheme %q", u.Scheme)
	}
	implicitTLS := u.Scheme == "smtps"
	host := u.Hostname()
	if host == "" {
		return smtpEndpoint{}, errors.New("SMTP URL is missing a host")
	}
	if u.Path != "" && u.Path != "/" {
		return smtpEndpoint{}, errors.New("SMTP URL must not contain a path")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return smtpEndpoint{}, errors.New("SMTP URL must not contain query parameters or a fragment")
	}
	port := u.Port()
	if port == "" {
		if implicitTLS {
			port = "465"
		} else {
			port = "587"
		}
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return smtpEndpoint{}, errors.New("SMTP URL has an invalid port")
	}
	from, err := mail.ParseAddress(strings.TrimSpace(rawFrom))
	if err != nil || from.Address == "" {
		return smtpEndpoint{}, errors.New("WAYSTATION_EMAIL_FROM must be a valid email address")
	}
	if from.Name == "" {
		from.Name = "Agents Waystation"
	}
	var auth smtp.Auth
	if u.User != nil {
		username := u.User.Username()
		password, _ := u.User.Password()
		if implicitTLS {
			auth = plainAuthOverTLS{username: username, password: password}
		} else {
			auth = smtp.PlainAuth("", username, password, host)
		}
	}
	return smtpEndpoint{
		address:     net.JoinHostPort(host, port),
		host:        host,
		auth:        auth,
		from:        from,
		implicitTLS: implicitTLS,
	}, nil
}

func (d *smtpEmailDelivery) clientTLSConfig() *tls.Config {
	config := &tls.Config{ServerName: d.endpoint.host, MinVersion: tls.VersionTLS12}
	if d.tlsConfig == nil {
		return config
	}
	config = d.tlsConfig.Clone()
	if config.ServerName == "" {
		config.ServerName = d.endpoint.host
	}
	if config.MinVersion == 0 {
		config.MinVersion = tls.VersionTLS12
	}
	return config
}

func (d *smtpEmailDelivery) SendVerification(ctx context.Context, to, link string) error {
	recipient, err := mail.ParseAddress(strings.TrimSpace(to))
	if err != nil || recipient.Address == "" {
		return fmt.Errorf("%w: invalid recipient", errEmailDelivery)
	}
	message, err := verificationMessage(d.endpoint.from, link, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("%w: %v", errEmailDelivery, err)
	}

	dialer := &net.Dialer{Timeout: d.timeout}
	conn, err := dialer.DialContext(ctx, "tcp", d.endpoint.address)
	if err != nil {
		return fmt.Errorf("%w: connect SMTP: %v", errEmailDelivery, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(d.timeout))

	if d.endpoint.implicitTLS {
		tlsConn := tls.Client(conn, d.clientTLSConfig())
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("%w: start TLS: %v", errEmailDelivery, err)
		}
		conn = tlsConn
	}

	client, err := smtp.NewClient(conn, d.endpoint.host)
	if err != nil {
		return fmt.Errorf("%w: start SMTP session: %v", errEmailDelivery, err)
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); ok && !d.endpoint.implicitTLS {
		if err := client.StartTLS(&tls.Config{ServerName: d.endpoint.host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("%w: start TLS: %v", errEmailDelivery, err)
		}
	}
	if d.endpoint.auth != nil {
		if err := client.Auth(d.endpoint.auth); err != nil {
			return fmt.Errorf("%w: authenticate SMTP: %v", errEmailDelivery, err)
		}
	}
	if err := client.Mail(d.endpoint.from.Address); err != nil {
		return fmt.Errorf("%w: MAIL FROM: %v", errEmailDelivery, err)
	}
	if err := client.Rcpt(recipient.Address); err != nil {
		return fmt.Errorf("%w: RCPT TO: %v", errEmailDelivery, err)
	}
	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("%w: DATA: %v", errEmailDelivery, err)
	}
	if _, err := writer.Write(message); err != nil {
		_ = writer.Close()
		return fmt.Errorf("%w: write message: %v", errEmailDelivery, err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("%w: finish message: %v", errEmailDelivery, err)
	}
	if err := client.Quit(); err != nil {
		return fmt.Errorf("%w: quit SMTP: %v", errEmailDelivery, err)
	}
	return nil
}

func verificationMessage(from *mail.Address, link string, now time.Time) ([]byte, error) {
	if from == nil || from.Address == "" {
		return nil, errors.New("from address is required")
	}
	if strings.ContainsAny(link, "\r\n") {
		return nil, errors.New("verification link contains a line break")
	}
	body := "Verify your email address for Agents Waystation.\r\n\r\n" +
		"Open this link to finish verification:\r\n\r\n" + link + "\r\n\r\n" +
		"This link expires in 24 hours and can only be used once.\r\n" +
		"If you did not create this account, you can ignore this message.\r\n"
	// Keep the recipient only in the SMTP envelope. Encode the body as MIME
	// base64 so body data cannot alter the message headers or line framing.
	message := "From: " + from.String() + "\r\n" +
		"To: undisclosed-recipients:;\r\n" +
		"Subject: Verify your Agents Waystation email\r\n" +
		"Date: " + now.Format(time.RFC1123Z) + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	var out strings.Builder
	out.WriteString(message)
	for len(encoded) > 0 {
		n := min(len(encoded), 76)
		out.WriteString(encoded[:n])
		out.WriteString("\r\n")
		encoded = encoded[n:]
	}
	return []byte(out.String()), nil
}

func normalizeEmail(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > 254 {
		return "", errors.New("email address is invalid")
	}
	address, err := mail.ParseAddress(value)
	if err != nil || address.Address == "" || !strings.EqualFold(address.Address, value) {
		return "", errors.New("email address is invalid")
	}
	return strings.ToLower(address.Address), nil
}

func verificationLink(publicURL, rawToken string) (string, error) {
	return publicURLWithQuery(publicURL, emailVerificationPath, url.Values{"token": {rawToken}})
}

func verificationResultURL(publicURL, status string) (string, error) {
	if status != "success" && status != "invalid" && status != "error" {
		return "", errors.New("invalid verification status")
	}
	return publicURLWithQuery(publicURL, emailVerificationDonePath, url.Values{"status": {status}})
}

func publicURLWithQuery(rawBase, targetPath string, query url.Values) (string, error) {
	base, err := url.Parse(strings.TrimSpace(rawBase))
	if err != nil {
		return "", fmt.Errorf("parse public URL: %w", err)
	}
	if base.Scheme == "" || base.Host == "" {
		return "", errors.New("public URL must include scheme and host")
	}
	base.Path = strings.TrimRight(base.Path, "/") + targetPath
	base.RawPath = ""
	base.RawQuery = query.Encode()
	base.Fragment = ""
	return base.String(), nil
}
