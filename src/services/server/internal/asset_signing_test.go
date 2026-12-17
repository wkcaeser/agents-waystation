package internal

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAssetSignerURLRoundTrip(t *testing.T) {
	signer := NewAssetSigner(strings.Repeat("s", 32))
	now := time.Unix(1_700_000_000, 0).UTC()
	raw := signer.URL("https://waystation.example", "asset-123", 10*time.Minute, now)
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Path != "/api/v1/assets/asset-123/content" {
		t.Fatalf("path = %q", parsed.Path)
	}
	expiresRaw := parsed.Query().Get("expires")
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if expires != now.Add(10*time.Minute).Unix() {
		t.Fatalf("expires = %d", expires)
	}
	signature := parsed.Query().Get("sig")
	if len(signature) != 64 {
		t.Fatalf("signature length = %d", len(signature))
	}
	if err := signer.Verify("asset-123", expires, signature, now); err != nil {
		t.Fatalf("fresh signature rejected: %v", err)
	}
	if err := signer.Verify("asset-123", expires, signature, now.Add(11*time.Minute)); !errors.Is(err, ErrAssetSignatureInvalid) {
		t.Fatalf("expired signature error = %v", err)
	}
}

func TestAssetSignerRejectsTampering(t *testing.T) {
	signer := NewAssetSigner(strings.Repeat("s", 32))
	now := time.Now().UTC()
	expires := now.Add(10 * time.Minute).Unix()
	signature := signer.Sign("asset-123", expires)
	otherSigner := NewAssetSigner(strings.Repeat("x", 32))

	cases := []struct {
		name      string
		assetID   string
		expires   int64
		signature string
		now       time.Time
	}{
		{"different asset", "asset-456", expires, signature, now},
		{"different expiry", "asset-123", expires + 1, signature, now},
		{"tampered signature", "asset-123", expires, strings.Repeat("0", 64), now},
		{"short signature", "asset-123", expires, signature[:63], now},
		{"missing signature", "asset-123", expires, "", now},
		{"empty asset", "", expires, signature, now},
		{"expired", "asset-123", now.Add(-time.Second).Unix(), signature, now},
		{"wrong secret", "asset-123", expires, otherSigner.Sign("asset-123", expires), now},
	}
	for _, tc := range cases {
		if err := signer.Verify(tc.assetID, tc.expires, tc.signature, tc.now); !errors.Is(err, ErrAssetSignatureInvalid) {
			t.Fatalf("%s: Verify error = %v, want ErrAssetSignatureInvalid", tc.name, err)
		}
	}
}

func TestAssetSignerUsesPublicURLBase(t *testing.T) {
	signer := NewAssetSigner(strings.Repeat("s", 32))
	now := time.Now().UTC()
	withSlash := signer.URL("https://example.test/", "asset-1", time.Minute, now)
	withoutSlash := signer.URL("https://example.test", "asset-1", time.Minute, now)
	if withSlash != withoutSlash {
		t.Fatalf("public URL trailing slash changed the signed URL:\n%s\n%s", withSlash, withoutSlash)
	}
	if !strings.HasPrefix(withSlash, "https://example.test/api/v1/assets/asset-1/content?") {
		t.Fatalf("URL = %s", withSlash)
	}
}
