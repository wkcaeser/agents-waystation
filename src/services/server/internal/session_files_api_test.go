package internal

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestExtractFilePathsAcrossHarnesses(t *testing.T) {
	cwd := "/home/user/project"
	cases := []struct {
		name string
		data map[string]any
		want []string
	}{
		{
			name: "claude write",
			data: map[string]any{"body": map[string]any{"toolCall": map[string]any{
				"name": "Write", "argumentsJson": `{"file_path":"/home/user/project/out.md","content":"hello"}`,
			}}},
			want: []string{"/home/user/project/out.md"},
		},
		{
			name: "codex apply patch",
			data: map[string]any{"body": map[string]any{"toolCall": map[string]any{
				"name": "apply_patch", "argumentsJson": `{"patch":"*** Begin Patch\n*** Add File: docs/new.md\n+hello\n*** End Patch"}`,
			}}},
			want: []string{"/home/user/project/docs/new.md"},
		},
		{
			name: "dsh relative edit",
			data: map[string]any{"body": map[string]any{"toolCall": map[string]any{
				"name": "edit", "argumentsJson": `{"file_path":"src/main.ts","old_string":"a","new_string":"b"}`,
			}}},
			want: []string{"/home/user/project/src/main.ts"},
		},
		{
			name: "shell changed source",
			data: map[string]any{"body": map[string]any{"toolCall": map[string]any{
				"name": "bash", "argumentsJson": `{"command":"cd /home/user/project && python3 - <<'PY'\nfrom pathlib import Path\nPath('src/apps/client/vendor/dsh/packages/dsh-client-ui-chat/lib/index.js').write_text('x')\nPath('/tmp/build.log').write_text('log')\nPY"}`,
			}}},
			want: []string{"/home/user/project/src/apps/client/vendor/dsh/packages/dsh-client-ui-chat/lib/index.js"},
		},
		{
			name: "read-only is ignored",
			data: map[string]any{"body": map[string]any{"toolCall": map[string]any{
				"name": "Read", "argumentsJson": `{"file_path":"/home/user/project/secret"}`,
			}}},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			got := extractFilePaths(raw, cwd)
			want := tc.want
			for index := range want {
				want[index] = filepath.Clean(want[index])
			}
			if len(got) != len(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			for index := range want {
				if got[index] != want[index] {
					t.Fatalf("got %v, want %v", got, want)
				}
			}
		})
	}
}
