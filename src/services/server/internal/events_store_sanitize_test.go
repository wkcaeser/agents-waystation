package internal

import (
	"strings"
	"testing"
)

func TestSanitizeEventJSONReplacesNUL(t *testing.T) {
	input := []byte(`{"text":"a\u0000b","literal":"\\u0000"}`)
	output := string(sanitizeEventJSON(input))
	if output == string(input) {
		t.Fatal("NUL escape was not replaced")
	}
	if want := "a\\uFFFD"; !strings.Contains(output, want) {
		t.Fatalf("expected replacement in %s", output)
	}
}
