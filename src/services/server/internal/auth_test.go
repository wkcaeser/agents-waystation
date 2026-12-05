package internal

import (
	"testing"
	"time"
)

func TestPasswordHasherRoundTrip(t *testing.T) {
	h := DefaultPasswordHasher()
	encoded, err := h.Hash("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if encoded == "correct horse battery staple" {
		t.Fatal("password was not hashed")
	}
	if !h.Verify(encoded, "correct horse battery staple") {
		t.Fatal("correct password did not verify")
	}
	if h.Verify(encoded, "wrong password") {
		t.Fatal("wrong password verified")
	}
}

func TestTokenIssuerRoundTrip(t *testing.T) {
	issuer := NewTokenIssuer("0123456789abcdef0123456789abcdef", time.Hour)
	token, err := issuer.Issue("user-1", "user@example.com", "device-1")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := issuer.Parse(token)
	if err != nil {
		t.Fatal(err)
	}
	if claims.UserID != "user-1" || claims.DeviceID != "device-1" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestPairingCodeShape(t *testing.T) {
	code, err := RandomPairingCode()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 8 {
		t.Fatalf("pairing code length = %d", len(code))
	}
	for _, r := range code {
		if !((r >= 'A' && r <= 'Z') || (r >= '2' && r <= '9')) {
			t.Fatalf("unexpected pairing character: %q", r)
		}
	}
}
