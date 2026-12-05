package internal

import "testing"

func TestNormalizeRegistrationCode(t *testing.T) {
	cases := map[string]string{
		"":                    "",
		"  abcd-efgh  ":       "ABCDEFGH",
		"ABCD EFGH":           "ABCDEFGH",
		"a-b_c.d":             "ABCD",
		"ab12-cd34-ef56-gh78": "AB12CD34EF56GH78",
	}
	for input, want := range cases {
		if got := NormalizeRegistrationCode(input); got != want {
			t.Fatalf("NormalizeRegistrationCode(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestNewRegistrationCodeShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		code, err := NewRegistrationCode()
		if err != nil {
			t.Fatalf("NewRegistrationCode: %v", err)
		}
		if len(code) != 19 || code[4] != '-' || code[9] != '-' || code[14] != '-' {
			t.Fatalf("unexpected code shape %q", code)
		}
		if NormalizeRegistrationCode(code) == "" {
			t.Fatalf("code normalizes to empty: %q", code)
		}
		if seen[code] {
			t.Fatalf("duplicate code generated: %q", code)
		}
		seen[code] = true
	}
}
