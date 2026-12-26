package internal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const codexAccessTestThread = "019abcde-1234-7abc-8abc-112233445566"

func setupCodexAccessTest(t *testing.T) (*Runtime, *ParsedSession) {
	t.Helper()
	r, _ := newCommandTestRuntime(t)
	r.cfg.CodexHome = t.TempDir()
	if err := os.Mkdir(filepath.Join(r.cfg.CodexHome, "thread-writer-locks"), 0700); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	r.cfg.WorkspaceRoots = []string{cwd}
	s := &ParsedSession{SessionID: "codex-local", HarnessKind: "codex", Cwd: cwd, NativeSessionID: codexAccessTestThread}
	return r, s
}

func TestCodexAppServerWriterConflictDoesNotFallbackToExec(t *testing.T) {
	r, s := setupCodexAccessTest(t)
	r.approvalAvailable = true
	client, fake := pipeAppServer(t)
	r.startAppServer = func(context.Context) (*appServerClient, error) { return client, nil }
	go func() {
		init := fake.read()
		fake.expectMethod(init, "initialize")
		fake.respond(init["id"], map[string]any{})
		fake.expectMethod(fake.read(), "initialized")
		resume := fake.read()
		fake.expectMethod(resume, "thread/resume")
		fake.write(map[string]any{
			"id": resume["id"], "error": map[string]any{
				"code": -32600, "message": "thread-store conflict: thread " + s.NativeSessionID + " already has an active writer",
			},
		})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := r.runCodexResume(ctx, "blocked-send", s, "continue", nil)
	var commandErr *commandError
	if !errors.As(err, &commandErr) || commandErr.Code != codexWriterConflict {
		t.Fatalf("resume error = %v, want %s without exec fallback", err, codexWriterConflict)
	}
}
