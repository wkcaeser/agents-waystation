package internal

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestFinishRegistrationVerificationPolicy covers self-hosted onboarding: with
// SMTP/verification disabled the first user must be verified immediately (so a
// Connector pairing code can be created), while enabled instances keep the email
// link flow.
func TestFinishRegistrationVerificationPolicy(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	cache, cacheErr := NewCache("")
	if cacheErr != nil {
		t.Fatal(cacheErr)
	}
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute,
		RateLimitDisabled: true, AssetDir: t.TempDir(),
	}, store, cache, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })

	user, err := store.CreateUser(ctx, "auto-verify-"+strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")+"@example.com", "hash", "Auto")
	if err != nil {
		t.Fatal(err)
	}
	server.cfg.RequireEmailVerification = false
	verified := server.finishRegistration(ctx, user)
	if verified.EmailVerifiedAt == nil {
		t.Fatal("registration was not auto-verified while email verification is disabled")
	}
	stored, err := store.GetUserByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.EmailVerifiedAt == nil {
		t.Fatal("auto-verified user was not persisted as verified")
	}

	second, err := store.CreateUser(ctx, "verify-required-"+strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")+"@example.com", "hash", "Manual")
	if err != nil {
		t.Fatal(err)
	}
	server.cfg.RequireEmailVerification = true
	pending := server.finishRegistration(ctx, second)
	if pending.EmailVerifiedAt != nil {
		t.Fatal("registration was auto-verified while email verification is enabled")
	}
}
