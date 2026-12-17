package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFakeDSH(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake DSH CLI script is Unix-only")
	}
	binDir := t.TempDir()
	path := filepath.Join(binDir, "dsh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir
}

func dshTestProbe(context.Context, Config) dshProbe {
	return dshProbe{Available: true, Version: "0.2.2-rc.1", Control: true, SupportsSessionID: true, SupportsApprovalPolicy: true}
}

func TestProbeDSHCLI(t *testing.T) {
	binDir := writeFakeDSH(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	t.Setenv("DEEPSEEK_API_KEY", "test")
	probe := probeDSHCLI(context.Background(), Config{})
	if !probe.Available || !probe.Control || !probe.SupportsSessionID || !probe.SupportsApprovalPolicy {
		t.Fatalf("probe = %+v", probe)
	}
	if probe.Version != "0.2.2-rc.1" {
		t.Fatalf("version = %q", probe.Version)
	}
	t.Setenv("PATH", t.TempDir())
	missing := probeDSHCLI(context.Background(), Config{})
	if missing.Available || missing.Control {
		t.Fatalf("missing probe = %+v", missing)
	}
}

func TestBuildDSHCatalog(t *testing.T) {
	probe := dshProbe{Available: true, Version: "0.2.2-rc.1", Control: true, SupportsSessionID: true, SupportsApprovalPolicy: true}
	encoded, revision := buildDSHCatalog(Config{WorkspaceRoots: []string{"/tmp/dsh-project"}}, probe)
	if revision == "" || !strings.HasPrefix(revision, "dsh-0.2.2-rc.1-") {
		t.Fatalf("revision = %q", revision)
	}
	var catalog harnessCatalog
	if err := json.Unmarshal([]byte(encoded), &catalog); err != nil {
		t.Fatal(err)
	}
	if !catalog.Capabilities["create"] || !catalog.Capabilities["send"] || !catalog.Capabilities["interrupt"] || !catalog.Capabilities["resume"] {
		t.Fatalf("capabilities = %+v", catalog.Capabilities)
	}
	if catalog.Capabilities["approve"] || catalog.Capabilities["attachments"] || catalog.Capabilities["selection"] {
		t.Fatalf("unsafe capabilities = %+v", catalog.Capabilities)
	}
	if catalog.Defaults["permissionMode"] != "workspace-write" {
		t.Fatalf("default permission = %q", catalog.Defaults["permissionMode"])
	}
	if len(catalog.Fields["permissionMode"].Options) != 3 || len(catalog.Fields["cwd"].Roots) != 1 {
		t.Fatalf("fields = %+v", catalog.Fields)
	}
	readOnly, _ := buildDSHCatalog(Config{}, dshProbe{Available: true, Version: "0.2.2-rc.1", Control: false})
	var readOnlyCatalog harnessCatalog
	if err := json.Unmarshal([]byte(readOnly), &readOnlyCatalog); err != nil {
		t.Fatal(err)
	}
	if readOnlyCatalog.Capabilities["create"] || readOnlyCatalog.Capabilities["send"] ||
		readOnlyCatalog.Capabilities["interrupt"] || readOnlyCatalog.Capabilities["resume"] {
		t.Fatalf("read-only capabilities = %+v", readOnlyCatalog.Capabilities)
	}
}

func TestBuildDSHArgs(t *testing.T) {
	resume := buildDSHArgs("hello", "session-1", "read-only", true, true)
	wantResume := []string{
		"--profile", "headless", "--json", "--session-id", "session-1",
		"--permission-mode", "read-only", "--approval-policy", "never", "hello",
	}
	if strings.Join(resume, "\x00") != strings.Join(wantResume, "\x00") {
		t.Fatalf("resume args = %#v, want %#v", resume, wantResume)
	}
	create := buildDSHArgs("hello", "ignored", "workspace-write", false, false)
	wantCreate := []string{"--profile", "headless", "--json", "--permission-mode", "workspace-write", "hello"}
	if strings.Join(create, "\x00") != strings.Join(wantCreate, "\x00") {
		t.Fatalf("create args = %#v, want %#v", create, wantCreate)
	}
	stdin := buildDSHStdinArgs("session-1", "read-only", true, true)
	wantStdin := []string{
		"--profile", "headless", "--json", "--session-id", "session-1",
		"--permission-mode", "read-only", "--approval-policy", "never", "-",
	}
	if strings.Join(stdin, "\x00") != strings.Join(wantStdin, "\x00") {
		t.Fatalf("stdin args = %#v, want %#v", stdin, wantStdin)
	}
}

func TestParseDSHHeadlessOutput(t *testing.T) {
	output := `{"type":"session","sessionId":"session-new","cwd":"/tmp"}
{"type":"status","phase":"running","turn":1}
{"type":"final","sessionId":"session-new","reason":{"kind":"ok"},"text":"DSH OK"}
`
	sessionID, message, isError, errorMessage := parseDSHHeadlessOutput(output)
	if sessionID != "session-new" || message != "DSH OK" || isError || errorMessage != "" {
		t.Fatalf("headless result = %q %q %v %q", sessionID, message, isError, errorMessage)
	}
	errorOutput := `{"type":"session","sessionId":"session-err"}
{"type":"final","sessionId":"session-err","reason":{"kind":"error","error":{"code":"MISSING_CREDENTIAL","message":"no key"}},"text":""}
`
	sessionID, _, isError, errorMessage = parseDSHHeadlessOutput(errorOutput)
	if sessionID != "session-err" || !isError || errorMessage != "no key" {
		t.Fatalf("headless error = %q %v %q", sessionID, isError, errorMessage)
	}
}

func TestProbeDSHCLIOpenCodeGoKeyAllowsControl(t *testing.T) {
	binDir := writeFakeDSH(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_GO_API_KEY", "test-key")
	probe := probeDSHCLI(context.Background(), Config{})
	if !probe.Available || !probe.Control || !probe.SupportsSessionID || probe.Error != "" {
		t.Fatalf("opencode-go probe = %+v", probe)
	}
}

func TestProbeDSHCLIOpenCodeKeyAllowsControl(t *testing.T) {
	binDir := writeFakeDSH(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY", "test-key")
	t.Setenv("OPENCODE_GO_API_KEY", "")
	probe := probeDSHCLI(context.Background(), Config{})
	if !probe.Available || !probe.Control || !probe.SupportsSessionID || probe.Error != "" {
		t.Fatalf("opencode probe = %+v", probe)
	}
}
