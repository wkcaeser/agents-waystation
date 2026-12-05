package internal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrAssetSignatureInvalid is returned for a missing, malformed, tampered, or
// expired asset content URL. Callers must not distinguish these cases to the
// client.
var ErrAssetSignatureInvalid = errors.New("asset signature is invalid or expired")

// assetSigningContext domain-separates the asset signing key from every other
// use of WAYSTATION_SECRET.
const assetSigningContext = "waystation.asset.url.v1"

// AssetSigner signs short-lived content URLs. The key is derived from
// WAYSTATION_SECRET; no new secret is introduced.
type AssetSigner struct {
	key []byte
}

func NewAssetSigner(secret string) *AssetSigner {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(assetSigningContext))
	return &AssetSigner{key: mac.Sum(nil)}
}

func (s *AssetSigner) Sign(assetID string, expires int64) string {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(assetSignaturePayload(assetID, expires)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks the HMAC first and only then the expiry. Signature comparison
// is constant time and the URL is bound to one asset id and expiry.
func (s *AssetSigner) Verify(assetID string, expires int64, signature string, now time.Time) error {
	if s == nil || strings.TrimSpace(assetID) == "" || expires <= 0 || expires <= now.Unix() {
		return ErrAssetSignatureInvalid
	}
	if len(signature) != hex.EncodedLen(sha256.Size) {
		return ErrAssetSignatureInvalid
	}
	expected := s.Sign(assetID, expires)
	if !hmac.Equal([]byte(expected), []byte(strings.ToLower(signature))) {
		return ErrAssetSignatureInvalid
	}
	return nil
}

// URL builds the absolute signed content URL used in asset responses and in
// resolved connector command payloads.
func (s *AssetSigner) URL(publicURL, assetID string, ttl time.Duration, now time.Time) string {
	if ttl <= 0 {
		ttl = defaultAssetURLTTL
	}
	expires := now.Add(ttl).Unix()
	query := url.Values{}
	query.Set("expires", strconv.FormatInt(expires, 10))
	query.Set("sig", s.Sign(assetID, expires))
	base := strings.TrimRight(publicURL, "/")
	return base + "/api/v1/assets/" + url.PathEscape(assetID) + "/content?" + query.Encode()
}

func assetSignaturePayload(assetID string, expires int64) string {
	return assetSigningContext + "\n" + assetID + "\n" + strconv.FormatInt(expires, 10)
}
