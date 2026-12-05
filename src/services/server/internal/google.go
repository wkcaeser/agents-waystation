package internal

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// googleIdentity is derived exclusively from a verified OIDC id_token. The
// userinfo endpoint is never consulted for identity decisions.
type googleIdentity struct {
	Sub           string
	Email         string
	EmailVerified bool
	Name          string
	Nonce         string
}

type googleTokenVerifier interface {
	Verify(ctx context.Context, rawIDToken string) (googleIdentity, error)
}

type oidcGoogleTokenVerifier struct {
	verifier *oidc.IDTokenVerifier
}

// newGoogleOIDCTokenVerifier is the production verifier factory. It performs
// OIDC discovery for the configured issuer and verifies signature, issuer,
// audience, and expiry through go-oidc. Nonce and email_verified checks belong
// to the callback because they depend on the login attempt and claims policy.
func newGoogleOIDCTokenVerifier(ctx context.Context, issuer, clientID string) (googleTokenVerifier, error) {
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(clientID) == "" {
		return nil, errors.New("Google OIDC issuer and client ID are required")
	}
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("discover Google OIDC provider: %w", err)
	}
	return &oidcGoogleTokenVerifier{verifier: provider.Verifier(&oidc.Config{ClientID: clientID})}, nil
}

func (v *oidcGoogleTokenVerifier) Verify(ctx context.Context, rawIDToken string) (googleIdentity, error) {
	if v == nil || v.verifier == nil {
		return googleIdentity{}, errors.New("Google OIDC verifier is not configured")
	}
	token, err := v.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return googleIdentity{}, fmt.Errorf("verify Google ID token: %w", err)
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
	}
	if err := token.Claims(&claims); err != nil {
		return googleIdentity{}, fmt.Errorf("decode Google ID token claims: %w", err)
	}
	return googleIdentity{
		Sub:           token.Subject,
		Email:         strings.TrimSpace(claims.Email),
		EmailVerified: claims.EmailVerified,
		Name:          strings.TrimSpace(claims.Name),
		Nonce:         token.Nonce,
	}, nil
}

// googleTokenVerifier returns the configured verifier. Tests may inject a
// factory (or a verifier) before invoking the callback; production caches the
// discovery-backed verifier for the lifetime of the Server.
func (s *Server) googleTokenVerifier(ctx context.Context) (googleTokenVerifier, error) {
	s.googleVerifierMu.Lock()
	defer s.googleVerifierMu.Unlock()
	if s.googleVerifier != nil {
		return s.googleVerifier, nil
	}
	if s.googleVerifierFactory == nil {
		return nil, errors.New("Google OIDC verifier is not configured")
	}
	clientID := s.cfg.GoogleClientID
	if clientID == "" && s.oauth != nil {
		clientID = s.oauth.ClientID
	}
	verifier, err := s.googleVerifierFactory(ctx, s.cfg.GoogleIssuer, clientID)
	if err != nil {
		return nil, err
	}
	s.googleVerifier = verifier
	return verifier, nil
}

// googleNativeVerifier returns a cached verifier for one app OAuth client
// audience (Android Credential Manager or the desktop loopback client).
func (s *Server) googleNativeVerifier(ctx context.Context, audience string) (googleTokenVerifier, error) {
	if strings.TrimSpace(audience) == "" {
		return nil, errors.New("Google OIDC audience is empty")
	}
	s.nativeVerifierMu.Lock()
	defer s.nativeVerifierMu.Unlock()
	if verifier, ok := s.nativeVerifiers[audience]; ok {
		return verifier, nil
	}
	if s.googleVerifierFactory == nil {
		return nil, errors.New("Google OIDC verifier is not configured")
	}
	verifier, err := s.googleVerifierFactory(ctx, s.cfg.GoogleIssuer, audience)
	if err != nil {
		return nil, err
	}
	s.nativeVerifiers[audience] = verifier
	return verifier, nil
}

func validGoogleNonce(expected, actual string) bool {
	if expected == "" || actual == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) == 1
}
