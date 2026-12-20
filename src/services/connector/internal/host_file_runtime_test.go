package internal

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func hostFileTestRuntime(roots ...string) *Runtime {
	return &Runtime{cfg: Config{WorkspaceRoots: roots}, scan: ScanResult{ByID: map[string]*ParsedSession{}}}
}

func hostFileRequest(t *testing.T, runtime *Runtime, request *waystationv2.HostFileRequest) *waystationv2.HostFileResult {
	t.Helper()
	peer := newV2TestPeer()
	runtime.handleHostFile(context.Background(), peer, "req-1", request)
	select {
	case frame := <-peer.send:
		if msg := frame.GetHostFile(); msg != nil {
			return msg
		}
		t.Fatalf("unexpected frame body: %T", frame.GetBody())
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for host file result")
	}
	return nil
}

func hostFileStatRequest(t *testing.T, runtime *Runtime, paths ...string) []*waystationv2.HostFileStatEntry {
	t.Helper()
	peer := newV2TestPeer()
	runtime.handleHostFileStat(context.Background(), peer, "req-stat", &waystationv2.HostFileStatRequest{Paths: paths})
	select {
	case frame := <-peer.send:
		msg := frame.GetHostFileStat()
		if msg == nil {
			t.Fatalf("unexpected frame body: %T", frame.GetBody())
		}
		return msg.GetEntries()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for host file stat result")
	}
	return nil
}

func TestHostFileServesRegularFileWithChunkSemantics(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "report.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := hostFileTestRuntime(root)

	result := hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: path, MaxBytes: 5})
	if result.ErrorCode != "" || string(result.Data) != "hello" || result.Eof {
		t.Fatalf("first chunk = code %q data %q eof %v", result.ErrorCode, result.Data, result.Eof)
	}
	if result.Offset != 0 || result.Size != 11 || result.Name != "report.txt" {
		t.Fatalf("first chunk metadata = %+v", result)
	}
	result = hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: path, Offset: 5, MaxBytes: 100})
	if result.ErrorCode != "" || string(result.Data) != " world" || !result.Eof {
		t.Fatalf("second chunk = code %q data %q eof %v", result.ErrorCode, result.Data, result.Eof)
	}
	result = hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: path, Offset: 99})
	if result.ErrorCode != "file_range" {
		t.Fatalf("past-end offset code = %q, want file_range", result.ErrorCode)
	}
}

func TestHostFileRejectsSymlinkEscapeAndTraversal(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "escape.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(root, "inside.txt")
	if err := os.WriteFile(inside, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := hostFileTestRuntime(root)

	for _, path := range []string{
		filepath.Join(root, "escape.txt"),
		filepath.Join(root, "escape-dir", "secret.txt"),
		secret,
		filepath.Join(root, "..", filepath.Base(outside), "secret.txt"),
		"relative.txt",
	} {
		result := hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: path})
		if result.ErrorCode == "" || string(result.Data) == "top secret" {
			t.Fatalf("path %q was not rejected: code=%q data=%q", path, result.ErrorCode, result.Data)
		}
		if result.ErrorCode != "file_forbidden" {
			t.Fatalf("path %q error code = %q, want file_forbidden", path, result.ErrorCode)
		}
	}
	// A relative symlink that resolves inside the root is still a regular
	// in-root file (os.Root permits relative in-root links, never absolute
	// ones or links escaping the root).
	if err := os.Symlink("inside.txt", filepath.Join(root, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	result := hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: filepath.Join(root, "alias.txt")})
	if result.ErrorCode != "" || string(result.Data) != "inside" {
		t.Fatalf("in-root symlink = code %q data %q", result.ErrorCode, result.Data)
	}
	result = hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: filepath.Join(root, "missing.txt")})
	if result.ErrorCode != "file_not_found" {
		t.Fatalf("missing file code = %q, want file_not_found", result.ErrorCode)
	}
}

func TestHostFileStatUsesSameContainmentRules(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(root, "inside.txt")
	if err := os.WriteFile(inside, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "escape.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	runtime := hostFileTestRuntime(root)
	entries := hostFileStatRequest(t, runtime, inside, filepath.Join(root, "escape.txt"), secret, filepath.Join(root, "missing.txt"))
	if len(entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(entries))
	}
	if !entries[0].Exists || entries[0].Size != 6 {
		t.Fatalf("inside stat = %+v", entries[0])
	}
	for index, entry := range entries[1:] {
		if entry.Exists {
			t.Fatalf("entry %d (%s) should not exist: %+v", index+1, entry.Path, entry)
		}
	}
}

func TestHostFileAllowsExplicitRootSlashAndSessionCwd(t *testing.T) {
	fileRoot := t.TempDir()
	filePath := filepath.Join(fileRoot, "any.txt")
	if err := os.WriteFile(filePath, []byte("root slash"), 0o600); err != nil {
		t.Fatal(err)
	}
	slashRuntime := hostFileTestRuntime(string(filepath.Separator))
	result := hostFileRequest(t, slashRuntime, &waystationv2.HostFileRequest{Path: filePath})
	if result.ErrorCode != "" || string(result.Data) != "root slash" {
		t.Fatalf("root / request = code %q data %q", result.ErrorCode, result.Data)
	}

	workspace := t.TempDir()
	sessionDir := filepath.Join(workspace, "project")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionFile := filepath.Join(sessionDir, "notes.md")
	if err := os.WriteFile(sessionFile, []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := hostFileTestRuntime(workspace)
	runtime.scan.ByID["session-1"] = &ParsedSession{SessionID: "session-1", Cwd: sessionDir}
	result = hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: sessionFile, SessionId: "session-1"})
	if result.ErrorCode != "" || string(result.Data) != "notes" {
		t.Fatalf("session cwd request = code %q data %q", result.ErrorCode, result.Data)
	}
	// Without the session id the session-cwd-only path stays outside workspace roots.
	result = hostFileRequest(t, runtime, &waystationv2.HostFileRequest{Path: filepath.Join(workspace, "..", "elsewhere.txt")})
	if result.ErrorCode != "file_forbidden" {
		t.Fatalf("outside path code = %q, want file_forbidden", result.ErrorCode)
	}
}

func TestAllowedHostFilePathLexicalCheck(t *testing.T) {
	root := t.TempDir()
	runtime := hostFileTestRuntime(root)
	if _, err := runtime.allowedHostFilePath(filepath.Join(root, "report.txt"), ""); err != nil {
		t.Fatalf("root file rejected: %v", err)
	}
	if _, err := runtime.allowedHostFilePath("/etc/passwd", ""); err == nil {
		t.Fatal("path outside workspace root accepted")
	}
	if _, err := runtime.allowedHostFilePath("relative.txt", ""); err == nil {
		t.Fatal("relative path accepted")
	}
}

// TestHostFileConcurrentWithSessionUpdates is exercised under -race: a host
// file request reads the session cwd while another goroutine replaces the
// runtime's session snapshot copy-on-write.
func TestHostFileConcurrentWithSessionUpdates(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "report.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionDir := filepath.Join(root, "project")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runtime := hostFileTestRuntime(root)
	base := &ParsedSession{SessionID: "session-race", NativeSessionID: "native-race", HarnessKind: "mock", Cwd: sessionDir}
	runtime.scan = ScanResult{
		ByID: map[string]*ParsedSession{base.SessionID: base}, Sessions: []*ParsedSession{base},
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for index := 0; index < 100; index++ {
			peer := newV2TestPeer()
			runtime.handleHostFile(context.Background(), peer, "req", &waystationv2.HostFileRequest{
				Path: path, SessionId: "session-race", MaxBytes: 1024,
			})
			select {
			case <-peer.send:
			case <-time.After(2 * time.Second):
				t.Error("host file request timed out")
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for index := 0; index < 100; index++ {
			runtime.mu.Lock()
			updated := cloneParsedSession(base)
			updated.Model = "model-" + time.Now().String()
			updated.Cwd = sessionDir
			replaceSessionLocked(&runtime.scan, updated)
			runtime.mu.Unlock()
		}
	}()
	wg.Wait()
}
