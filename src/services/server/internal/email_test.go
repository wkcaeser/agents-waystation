package internal

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func serveTestSMTP(conn net.Conn, messages chan<- string, advertiseStartTLS bool) {
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	write := func(value string) {
		_, _ = writer.WriteString(value)
		_ = writer.Flush()
	}
	write("220 test.local ESMTP\r\n")
	dataMode := false
	var message strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		if dataMode {
			if line == ".\r\n" || line == ".\n" {
				dataMode = false
				messages <- message.String()
				message.Reset()
				write("250 message accepted\r\n")
				continue
			}
			message.WriteString(line)
			continue
		}
		command := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(command, "EHLO"):
			if advertiseStartTLS {
				write("250-test.local\r\n250-AUTH PLAIN\r\n250-STARTTLS\r\n250 HELP\r\n")
			} else {
				write("250-test.local\r\n250 HELP\r\n")
			}
		case strings.HasPrefix(command, "AUTH"):
			write("235 2.7.0 Authentication successful\r\n")
		case strings.HasPrefix(command, "HELO"), strings.HasPrefix(command, "MAIL FROM"), strings.HasPrefix(command, "RCPT TO"):
			write("250 OK\r\n")
		case strings.HasPrefix(command, "DATA"):
			dataMode = true
			write("354 end with <CRLF>.<CRLF>\r\n")
		case strings.HasPrefix(command, "QUIT"):
			write("221 bye\r\n")
			return
		default:
			write("250 OK\r\n")
		}
	}
}

func startTestSMTPServer(t *testing.T) (string, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	messages := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		serveTestSMTP(conn, messages, false)
	}()
	return listener.Addr().String(), messages
}

func testTLSCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

func startTestSMTPServerTLS(t *testing.T) (string, <-chan string, *x509.CertPool) {
	t.Helper()
	certificate, pool := testTLSCertificate(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	messages := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		serveTestSMTP(conn, messages, true)
	}()
	return listener.Addr().String(), messages, pool
}

func checkVerificationBody(t *testing.T, raw, link string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.Header.Get("Content-Transfer-Encoding"); got != "base64" {
		t.Fatalf("transfer encoding = %q, want base64", got)
	}
	body, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, msg.Body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), link) {
		t.Fatal("decoded verification email is missing the link")
	}
}

func TestSMTPEmailDeliverySendsVerificationMessage(t *testing.T) {
	address, messages := startTestSMTPServer(t)
	delivery, err := newSMTPEmailDelivery("smtp://"+address, "no-reply@example.com")
	if err != nil {
		t.Fatal(err)
	}
	link := "http://127.0.0.1:8080/api/v1/auth/email/verify?token=test-token"
	if err := delivery.SendVerification(context.Background(), "user@example.com", link); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-messages:
		for _, expected := range []string{
			`From: "Agents Waystation" <no-reply@example.com>`,
			"To: undisclosed-recipients:;",
			"Subject: Verify your Agents Waystation email",
		} {
			if !strings.Contains(message, expected) {
				t.Fatalf("email message missing %q:\n%s", expected, message)
			}
		}
		checkVerificationBody(t, message, link)
	case <-time.After(3 * time.Second):
		t.Fatal("SMTP server did not receive a message")
	}
}

func TestSMTPEmailDeliverySendsVerificationMessageImplicitTLS(t *testing.T) {
	address, messages, pool := startTestSMTPServerTLS(t)
	delivery, err := newSMTPEmailDelivery("smtps://user:secret@"+address, "no-reply@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !delivery.endpoint.implicitTLS {
		t.Fatal("smtps:// endpoint did not enable implicit TLS")
	}
	delivery.tlsConfig = &tls.Config{RootCAs: pool}
	link := "https://waystation.example.com/api/v1/auth/email/verify?token=test-token"
	if err := delivery.SendVerification(context.Background(), "user@example.com", link); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-messages:
		checkVerificationBody(t, message, link)
	case <-time.After(3 * time.Second):
		t.Fatal("implicit-TLS SMTP server did not receive a message")
	}
}

func TestParseSMTPEndpointSupportsImplicitTLS(t *testing.T) {
	starttls, err := parseSMTPEndpoint("smtp://user:pass@mail.example.com", "no-reply@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if starttls.implicitTLS || starttls.address != "mail.example.com:587" {
		t.Fatalf("smtp endpoint = %+v", starttls)
	}
	if starttls.auth == nil {
		t.Fatal("smtp endpoint has no authentication")
	}
	if _, ok := starttls.auth.(plainAuthOverTLS); ok {
		t.Fatalf("smtp endpoint unexpected auth type %T", starttls.auth)
	}

	implicit, err := parseSMTPEndpoint("smtps://user:pass@mail.example.com", "no-reply@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !implicit.implicitTLS || implicit.address != "mail.example.com:465" {
		t.Fatalf("smtps endpoint = %+v", implicit)
	}
	if _, ok := implicit.auth.(plainAuthOverTLS); !ok {
		t.Fatalf("smtps endpoint auth = %T", implicit.auth)
	}

	custom, err := parseSMTPEndpoint("smtps://mail.example.com:2465", "no-reply@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if custom.address != "mail.example.com:2465" || custom.auth != nil {
		t.Fatalf("custom-port smtps endpoint = %+v", custom)
	}
}

func TestDevelopmentLogDeliveryDoesNotLogRecipient(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, nil))
	delivery := newEmailDelivery(Config{Env: "development"}, logger)
	link := "http://127.0.0.1:8080/api/v1/auth/email/verify?token=test-token"
	if err := delivery.SendVerification(context.Background(), "private@example.com", link); err != nil {
		t.Fatal(err)
	}
	logged := output.String()
	if !strings.Contains(logged, link) {
		t.Fatalf("development fallback did not log link: %s", logged)
	}
	if strings.Contains(logged, "private@example.com") {
		t.Fatalf("development fallback logged recipient: %s", logged)
	}
}

func TestLoadConfigOptionalSMTPAndVerificationDefault(t *testing.T) {
	t.Setenv("WAYSTATION_ENV", "production")
	t.Setenv("WAYSTATION_PUBLIC_URL", "https://waystation.example.com")
	t.Setenv("WAYSTATION_DB_URL", "postgresql://waystation:password@127.0.0.1:5432/waystation")
	t.Setenv("WAYSTATION_SECRET", strings.Repeat("s", 32))
	t.Setenv("WAYSTATION_EMAIL_FROM", "no-reply@example.com")
	t.Setenv("WAYSTATION_SMTP_URL", "")
	t.Setenv("WAYSTATION_REQUIRE_EMAIL_VERIFICATION", "")
	t.Setenv("WAYSTATION_GOOGLE_CLIENT_ID", "")
	t.Setenv("WAYSTATION_GOOGLE_CLIENT_SECRET", "")
	t.Setenv("WAYSTATION_GOOGLE_REDIRECT_URL", "")
	t.Setenv("WAYSTATION_ALLOWED_ORIGINS", "https://waystation.example.com")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("production config without SMTP: %v", err)
	}
	if cfg.RequireEmailVerification {
		t.Fatal("email verification must default to off when SMTP is not configured")
	}

	t.Setenv("WAYSTATION_SMTP_URL", "smtp://127.0.0.1:587")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SMTPURL != "smtp://127.0.0.1:587" || !cfg.RequireEmailVerification {
		t.Fatalf("SMTP config = %q requireVerification=%v", cfg.SMTPURL, cfg.RequireEmailVerification)
	}

	// An explicit override wins in either direction.
	t.Setenv("WAYSTATION_REQUIRE_EMAIL_VERIFICATION", "false")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequireEmailVerification {
		t.Fatal("explicit WAYSTATION_REQUIRE_EMAIL_VERIFICATION=false was ignored")
	}
}

func TestNormalizeEmailRejectsHeaderInjection(t *testing.T) {
	if _, err := normalizeEmail("user@example.com\r\nBcc: victim@example.com"); err == nil {
		t.Fatal("email with a line break was accepted")
	}
	if _, err := normalizeEmail("User <user@example.com>"); err == nil {
		t.Fatal("email with a display name was accepted")
	}
	normalized, err := normalizeEmail(" User@Example.COM ")
	if err != nil {
		t.Fatal(err)
	}
	if normalized != "user@example.com" {
		t.Fatalf("normalized email = %q", normalized)
	}
}

func TestVerificationURLs(t *testing.T) {
	link, err := verificationLink("https://waystation.example.com", "raw token")
	if err != nil {
		t.Fatal(err)
	}
	if link != "https://waystation.example.com/api/v1/auth/email/verify?token=raw+token" {
		t.Fatalf("verification link = %q", link)
	}
	result, err := verificationResultURL("https://waystation.example.com", "success")
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://waystation.example.com/auth/email/verified?status=success" {
		t.Fatalf("verification result URL = %q", result)
	}
}

func TestSMTPConfigErrorDoesNotExposeCredentials(t *testing.T) {
	_, err := parseSMTPEndpoint("smtp://user:super-secret%zz@127.0.0.1:587", "no-reply@example.com")
	if err == nil {
		t.Fatal("invalid SMTP URL was accepted")
	}
	if strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("SMTP configuration error exposed credentials: %v", err)
	}
}
