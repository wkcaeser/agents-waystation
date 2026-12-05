package internal

import (
	"encoding/json"
	"testing"
)

func TestHarnessViewSerializesEntry(t *testing.T) {
	assertEntry := func(t *testing.T, view HarnessView, want string) {
		t.Helper()
		body, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		got, ok := decoded["entry"]
		if !ok {
			t.Fatalf("entry missing from %s", body)
		}
		if got != want {
			t.Fatalf("entry = %#v, want %q", got, want)
		}
	}

	assertEntry(t, HarnessView{ID: "harness-1", Kind: "codex", Entry: "codex-cli"}, "codex-cli")
	// Legacy connectors have no entry; the view must still expose the empty
	// string so clients do not infer an implementation entry from kind.
	assertEntry(t, HarnessView{ID: "harness-1", Kind: "codex"}, "")
}
