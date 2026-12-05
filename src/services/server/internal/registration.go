package internal

import (
	"crypto/rand"
	"strings"
)

// The alphabet omits characters that are easy to confuse when a code is read
// out or copied by hand (0/O, 1/I/L).
const registrationCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// NormalizeRegistrationCode canonicalizes a human-typed invite code: it trims
// surrounding space, drops separators and upper-cases every letter, so
// "abcd-efgh" and "ABCDEFGH" hash to the same value.
func NormalizeRegistrationCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		switch r {
		case '-', ' ', '\t', '\n', '\r', '_', '.':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// NewRegistrationCode mints a code shaped like "ABCD-EFGH-JKLM-NPQR".
func NewRegistrationCode() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	var b strings.Builder
	for i, value := range buf {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(registrationCodeAlphabet[int(value)%len(registrationCodeAlphabet)])
	}
	return b.String(), nil
}
