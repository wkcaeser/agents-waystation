//go:build linux

package internal

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	codexWriterTestHelperEnv     = "WAYSTATION_CODEX_WRITER_TEST_HELPER"
	codexWriterTestHelperLockEnv = "WAYSTATION_CODEX_WRITER_TEST_LOCK"
	codexWriterTestHelperOutEnv  = "WAYSTATION_CODEX_WRITER_TEST_OUT"
	codexWriterTestHelperPIDEnv  = "WAYSTATION_CODEX_WRITER_TEST_PID"

	codexWriterTestThreadA = "11111111-1111-4111-8111-11111111111a"
	codexWriterTestThreadB = "22222222-2222-4222-8222-22222222222b"
)

var codexWriterTestHelperFile *os.File

// The test binary doubles as a tiny lock-holding helper: re-execute it as
// `codex` with the helper environment set, and init acquires the flock before
// the testing package runs. Production probe/release code never uses this hook.
func init() {
	if os.Getenv(codexWriterTestHelperEnv) != "1" {
		return
	}
	lockPath := os.Getenv(codexWriterTestHelperLockEnv)
	file, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "codex writer helper: open lock: %v\n", err)
		os.Exit(3)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		fmt.Fprintf(os.Stderr, "codex writer helper: flock: %v\n", err)
		os.Exit(4)
	}
	codexWriterTestHelperFile = file
	// Background jobs inherit SIGINT as ignored from the shell. Install a
	// handler so the helper exits like Codex does on its normal interrupt path.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	fmt.Fprintln(os.Stdout, "READY")
	go func() {
		<-interrupts
		os.Exit(0)
	}()
	for {
		time.Sleep(time.Hour)
	}
}

func TestCodexWriterProbePathsAndValidation(t *testing.T) {
	threadID := codexWriterTestThreadA
	zero := codexExternalWriter{}

	t.Run("missing codex home is unknown and creates nothing", func(t *testing.T) {
		root := t.TempDir()
		missing := filepath.Join(root, "missing-home")
		result, writer := probeCodexWriter(missing, threadID)
		if result.Status != "unknown" || writer != zero {
			t.Fatalf("probe = (%q, %#v), want unknown/zero", result.Status, writer)
		}
		if result.TakeoverToken != "" {
			t.Fatalf("platform probe set takeover token %q", result.TakeoverToken)
		}
		if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("probe created or changed the missing codex home: %v", err)
		}
	})

	t.Run("missing lock directory is unknown and creates nothing", func(t *testing.T) {
		home := t.TempDir()
		result, writer := probeCodexWriter(home, threadID)
		if result.Status != "unknown" || writer != zero {
			t.Fatalf("probe = (%q, %#v), want unknown/zero", result.Status, writer)
		}
		if _, err := os.Lstat(filepath.Join(home, "thread-writer-locks")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("probe created or changed the lock directory: %v", err)
		}
	})

	t.Run("absent lock file in verified lock directory is available", func(t *testing.T) {
		home := t.TempDir()
		lockDir := filepath.Join(home, "thread-writer-locks")
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		result, writer := probeCodexWriter(home, threadID)
		if result.Status != "available" || writer != zero {
			t.Fatalf("probe = (%q, %#v), want available/zero", result.Status, writer)
		}
		entries, err := os.ReadDir(lockDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("probe created entries in %s: %v", lockDir, entries)
		}
	})

	t.Run("stale unlocked lock file is available and untouched", func(t *testing.T) {
		home, lockPath := newCodexWriterTestHome(t, threadID)
		coordPath := filepath.Join(filepath.Dir(lockPath), codexCoordinationLock)
		beforeInfo, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeData, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeCoord, err := os.ReadFile(coordPath)
		if err != nil {
			t.Fatal(err)
		}
		result, writer := probeCodexWriter(home, threadID)
		if result.Status != "available" || writer != zero {
			t.Fatalf("probe = (%q, %#v), want available/zero", result.Status, writer)
		}
		afterInfo, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		afterData, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(beforeData) != string(afterData) || beforeData[0] != 's' {
			t.Fatalf("unlocked lock content changed: before %q after %q", beforeData, afterData)
		}
		afterCoord, err := os.ReadFile(coordPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(beforeCoord) != string(afterCoord) {
			t.Fatalf("coordination content changed: before %q after %q", beforeCoord, afterCoord)
		}
		beforeDev, beforeIno := statDevIno(beforeInfo)
		afterDev, afterIno := statDevIno(afterInfo)
		if beforeDev != afterDev || beforeIno != afterIno {
			t.Fatalf("lock identity changed: %d:%d -> %d:%d", beforeDev, beforeIno, afterDev, afterIno)
		}
	})

	t.Run("stale lock without coordination is still probed by flock without creating it", func(t *testing.T) {
		home, lockPath := newCodexWriterTestHome(t, threadID)
		coordPath := filepath.Join(filepath.Dir(lockPath), codexCoordinationLock)
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		result, writer := probeCodexWriter(home, threadID)
		if result.Status != "available" || writer != zero {
			t.Fatalf("probe = (%q, %#v), want available/zero", result.Status, writer)
		}
		if _, err := os.Lstat(coordPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("probe created the coordination file: %v", err)
		}
		if data, err := os.ReadFile(lockPath); err != nil || string(data) != "sentinel" {
			t.Fatalf("lock file after probe = %q, err %v; want untouched sentinel", data, err)
		}
	})

	t.Run("invalid thread ids are unknown", func(t *testing.T) {
		home, _ := newCodexWriterTestHome(t, threadID)
		invalidIDs := []string{
			"",
			"not-a-uuid",
			strings.ToUpper(threadID),
			strings.ReplaceAll(threadID, "-", ""),
			"urn:uuid:" + threadID,
			"../" + threadID,
			threadID + ".lock",
			threadID + "\n",
		}
		for _, invalid := range invalidIDs {
			result, writer := probeCodexWriter(home, invalid)
			if result.Status != "unknown" || writer != zero {
				t.Errorf("probe(%q) = (%q, %#v), want unknown/zero", invalid, result.Status, writer)
			}
		}
	})

	t.Run("unexpected path types are unknown", func(t *testing.T) {
		regularFile := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if result, writer := probeCodexWriter(regularFile, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("codex home as file = (%q, %#v), want unknown/zero", result.Status, writer)
		}

		homeWithFileLockDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(homeWithFileLockDir, "thread-writer-locks"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if result, writer := probeCodexWriter(homeWithFileLockDir, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("lock directory as file = (%q, %#v), want unknown/zero", result.Status, writer)
		}

		homeWithSymlinkLockDir := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(homeWithSymlinkLockDir, "thread-writer-locks")); err != nil {
			t.Fatal(err)
		}
		if result, writer := probeCodexWriter(homeWithSymlinkLockDir, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("symlink lock directory = (%q, %#v), want unknown/zero", result.Status, writer)
		}

		homeWithSymlinkFile, _ := newCodexWriterTestHome(t, threadID)
		symlinkPath := filepath.Join(homeWithSymlinkFile, "thread-writer-locks", threadID+".lock")
		targetPath := filepath.Join(t.TempDir(), "target.lock")
		if err := os.WriteFile(targetPath, []byte("target"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(symlinkPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetPath, symlinkPath); err != nil {
			t.Fatal(err)
		}
		if result, writer := probeCodexWriter(homeWithSymlinkFile, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("symlink lock file = (%q, %#v), want unknown/zero", result.Status, writer)
		}

		homeWithDirLock, _ := newCodexWriterTestHome(t, threadID)
		dirLockPath := filepath.Join(homeWithDirLock, "thread-writer-locks", threadID+".lock")
		if err := os.Remove(dirLockPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dirLockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if result, writer := probeCodexWriter(homeWithDirLock, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("lock file as directory = (%q, %#v), want unknown/zero", result.Status, writer)
		}

		homeWithSymlinkCoord, _ := newCodexWriterTestHome(t, threadID)
		coordPath := filepath.Join(homeWithSymlinkCoord, "thread-writer-locks", codexCoordinationLock)
		coordTarget := filepath.Join(t.TempDir(), "coord-target")
		if err := os.WriteFile(coordTarget, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(coordTarget, coordPath); err != nil {
			t.Fatal(err)
		}
		if result, writer := probeCodexWriter(homeWithSymlinkCoord, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("symlink coordination lock = (%q, %#v), want unknown/zero", result.Status, writer)
		}
	})

	t.Run("permission failures are unknown", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permission checks")
		}
		home, lockPath := newCodexWriterTestHome(t, threadID)
		if err := os.Chmod(lockPath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })
		if result, writer := probeCodexWriter(home, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("unreadable lock file = (%q, %#v), want unknown/zero", result.Status, writer)
		}

		home2, lockDir2 := newCodexWriterTestHome(t, threadID)
		dir := filepath.Dir(lockDir2)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if result, writer := probeCodexWriter(home2, threadID); result.Status != "unknown" || writer != zero {
			t.Fatalf("unreadable lock directory = (%q, %#v), want unknown/zero", result.Status, writer)
		}
	})
}

func TestCodexWriterProbeLockHeldBySelfNeverSignals(t *testing.T) {
	home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
	file, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	result, writer := probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "occupied" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe with self-held lock = (%q, %#v), want occupied/zero", result.Status, writer)
	}
	if result.TakeoverToken != "" {
		t.Fatalf("platform probe set takeover token %q", result.TakeoverToken)
	}
	if err := releaseCodexWriter(codexExternalWriter{}); err == nil {
		t.Fatal("release accepted the zero writer")
	}

	if err := unix.Flock(int(file.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	result, writer = probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "available" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe after unlocking = (%q, %#v), want available/zero", result.Status, writer)
	}
	data, err := os.ReadFile(lockPath)
	if err != nil || string(data) != "sentinel" {
		t.Fatalf("lock file after probe/release = %q, err %v; want untouched sentinel", data, err)
	}
}

func TestCodexWriterProbeCoordinationContention(t *testing.T) {
	home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
	coordPath := filepath.Join(filepath.Dir(lockPath), codexCoordinationLock)
	coord, err := os.OpenFile(coordPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer coord.Close()
	if err := unix.Flock(int(coord.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	// Coordination is busy and the thread lock is not visible as held in
	// /proc/locks: availability is not provable.
	result, writer := probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "unknown" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe with busy coordination and free thread lock = (%q, %#v), want unknown/zero", result.Status, writer)
	}

	thread, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer thread.Close()
	if err := unix.Flock(int(thread.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	result, writer = probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "occupied" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe with busy coordination and held thread lock = (%q, %#v), want occupied/zero", result.Status, writer)
	}
	if err := unix.Flock(int(coord.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(thread.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	result, writer = probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "available" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe after coordination and thread unlock = (%q, %#v), want available/zero", result.Status, writer)
	}
}

func TestCodexWriterProbeRequiresCoordinationForTakeover(t *testing.T) {
	home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
	proc := startCodexWriterTestProcess(t, home, "codex", []string{"exec", "resume", codexWriterTestThreadA, "--json"})
	coordPath := filepath.Join(filepath.Dir(lockPath), codexCoordinationLock)
	if err := os.Remove(coordPath); err != nil {
		t.Fatal(err)
	}
	result, writer := probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "occupied" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe without coordination file = (%q, %#v), want occupied/zero writer", result.Status, writer)
	}
	proc.requireAlive(t)
	if _, err := os.Lstat(coordPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probe recreated the removed coordination file: %v", err)
	}
}

func TestCodexWriterProbeRejectsUnverifiedHolders(t *testing.T) {
	cases := []struct {
		name string
		exe  string
		args []string
	}{
		{name: "app server", exe: "codex", args: []string{"app-server"}},
		{name: "interactive resume", exe: "codex", args: []string{"resume", codexWriterTestThreadA}},
		{name: "other thread", exe: "codex", args: []string{"exec", "resume", codexWriterTestThreadB, "--json"}},
		{name: "last thread", exe: "codex", args: []string{"exec", "resume", "--last"}},
		{name: "remote client", exe: "codex", args: []string{"exec", "resume", codexWriterTestThreadA, "--remote", "ws://127.0.0.1:1"}},
		{name: "unknown flag", exe: "codex", args: []string{"exec", "resume", codexWriterTestThreadA, "--not-a-codex-flag"}},
		{name: "wrong executable", exe: "notcodex", args: []string{"exec", "resume", codexWriterTestThreadA, "--json"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
			proc := startCodexWriterTestProcess(t, home, tc.exe, tc.args)
			result, writer := probeCodexWriter(home, codexWriterTestThreadA)
			if result.Status != "occupied" || writer != (codexExternalWriter{}) {
				t.Fatalf("probe = (%q, %#v), want occupied/zero writer", result.Status, writer)
			}
			if result.TakeoverToken != "" {
				t.Fatalf("platform probe set takeover token %q", result.TakeoverToken)
			}
			proc.requireAlive(t)
			data, err := os.ReadFile(lockPath)
			if err != nil || string(data) != "sentinel" {
				t.Fatalf("lock file after probe = %q, err %v; want untouched sentinel", data, err)
			}
		})
	}
}

func TestCodexWriterProbeProtectsOwnChild(t *testing.T) {
	home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
	helper := codexWriterTestBinary(t, "codex")
	outPath := filepath.Join(t.TempDir(), "out")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helper, "exec", "resume", codexWriterTestThreadA, "--json")
	cmd.Env = append(os.Environ(),
		codexWriterTestHelperEnv+"=1",
		codexWriterTestHelperLockEnv+"="+lockPath,
	)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		out.Close()
		t.Fatalf("start direct codex helper child: %v", err)
	}
	out.Close()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitCodexWriterTestOutput(t, outPath)

	result, writer := probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "occupied" || writer != (codexExternalWriter{}) {
		t.Fatalf("probe of connector's own child = (%q, %#v), want occupied/zero writer", result.Status, writer)
	}
	if err := cmd.Process.Signal(os.Interrupt); err == nil {
		_ = cmd.Wait()
	}
	if data, err := os.ReadFile(lockPath); err != nil || string(data) != "sentinel" {
		t.Fatalf("lock file after own-child probe = %q, err %v; want untouched sentinel", data, err)
	}
}

func TestCodexWriterTakeoverSignalsVerifiedDedicatedExec(t *testing.T) {
	home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
	proc := startCodexWriterTestProcess(t, home, "codex", []string{
		"exec", "resume", codexWriterTestThreadA, "--json", "--skip-git-repo-check", "-",
	})
	result, writer := probeCodexWriter(home, codexWriterTestThreadA)
	if result.Status != "occupied" || writer == (codexExternalWriter{}) {
		t.Fatalf("probe = (%q, %#v), want occupied/verified writer", result.Status, writer)
	}
	if result.TakeoverToken != "" {
		t.Fatalf("platform probe set takeover token %q", result.TakeoverToken)
	}
	if writer.pid != proc.pid {
		t.Fatalf("writer pid = %d, want helper pid %d", writer.pid, proc.pid)
	}
	if data, err := os.ReadFile(lockPath); err != nil || string(data) != "sentinel" {
		t.Fatalf("lock file after probe = %q, err %v; want untouched sentinel", data, err)
	}
	coordPath := filepath.Join(filepath.Dir(lockPath), codexCoordinationLock)
	if data, err := os.ReadFile(coordPath); err != nil || string(data) != "coordination-sentinel" {
		t.Fatalf("coordination file after probe = %q, err %v; want untouched sentinel", data, err)
	}

	bad := writer
	bad.lockIno++
	if err := releaseCodexWriter(bad); err == nil {
		t.Fatal("release accepted a changed lock inode")
	}
	bad = writer
	bad.startTime++
	if err := releaseCodexWriter(bad); err == nil {
		t.Fatal("release accepted a changed process start time")
	}
	bad = writer
	bad.pid = os.Getpid()
	if err := releaseCodexWriter(bad); err == nil {
		t.Fatal("release accepted the current pid")
	}
	proc.requireAlive(t)

	if err := releaseCodexWriter(writer); err != nil {
		t.Fatalf("release verified writer: %v", err)
	}
	if !proc.waitExit(3 * time.Second) {
		t.Fatal("verified codex helper did not exit after SIGINT")
	}
	if data, err := os.ReadFile(lockPath); err != nil || string(data) != "sentinel" {
		t.Fatalf("lock file after release = %q, err %v; want untouched sentinel", data, err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("release removed or changed the lock file: %v", err)
	}
	if data, err := os.ReadFile(coordPath); err != nil || string(data) != "coordination-sentinel" {
		t.Fatalf("coordination file after release = %q, err %v; want untouched sentinel", data, err)
	}
	// A process can stop appearing live before the kernel drops its flock.
	// The release path also waits for a fresh probe before claiming availability.
	deadline := time.Now().Add(3 * time.Second)
	for {
		result, next := probeCodexWriter(home, codexWriterTestThreadA)
		if result.Status == "available" && next == (codexExternalWriter{}) {
			break
		}
		if next != (codexExternalWriter{}) || time.Now().After(deadline) {
			t.Fatalf("probe after helper exit = (%q, %#v), want available/zero", result.Status, next)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := releaseCodexWriter(writer); err == nil {
		t.Fatal("release of an already-exited writer unexpectedly succeeded")
	}
}

func TestCodexWriterReleaseRejectsReplacedLockOrHolder(t *testing.T) {
	t.Run("replaced lock file", func(t *testing.T) {
		home, lockPath := newCodexWriterTestHome(t, codexWriterTestThreadA)
		first := startCodexWriterTestProcess(t, home, "codex", []string{"exec", "resume", codexWriterTestThreadA})
		_, writer := probeCodexWriter(home, codexWriterTestThreadA)
		if writer == (codexExternalWriter{}) {
			t.Fatal("probe did not verify the first dedicated exec")
		}

		if err := os.Rename(lockPath, lockPath+".held"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockPath, []byte("replacement"), 0o600); err != nil {
			t.Fatal(err)
		}
		second := startCodexWriterTestProcess(t, home, "codex", []string{"exec", "resume", codexWriterTestThreadA, "--json"})
		if err := releaseCodexWriter(writer); err == nil {
			t.Fatal("release accepted a replaced lock file")
		}
		first.requireAlive(t)
		second.requireAlive(t)
		if data, err := os.ReadFile(lockPath); err != nil || string(data) != "replacement" {
			t.Fatalf("replacement lock file changed: %q, err %v", data, err)
		}
	})

	t.Run("replaced holder of same lock file", func(t *testing.T) {
		home, _ := newCodexWriterTestHome(t, codexWriterTestThreadA)
		first := startCodexWriterTestProcess(t, home, "codex", []string{"exec", "resume", codexWriterTestThreadA})
		_, writer := probeCodexWriter(home, codexWriterTestThreadA)
		if writer == (codexExternalWriter{}) {
			t.Fatal("probe did not verify the first dedicated exec")
		}
		first.kill()
		second := startCodexWriterTestProcess(t, home, "codex", []string{"exec", "resume", codexWriterTestThreadA, "--json"})
		if err := releaseCodexWriter(writer); err == nil {
			t.Fatal("release accepted a different holder of the same lock file")
		}
		second.requireAlive(t)
	})
}

func TestCodexWriterExecResumeArgParsing(t *testing.T) {
	id := codexWriterTestThreadA
	other := codexWriterTestThreadB
	valid := [][]string{
		{"codex", "exec", "resume", id},
		{"codex", "exec", "resume", id, "--json"},
		{"codex", "exec", "--json", "resume", id},
		{"codex", "exec", "--skip-git-repo-check", "-C", "/tmp/work", "resume", id, "--json", "-m", "gpt-5", "-c", `model_reasoning_effort="high"`, "-i", "/tmp/a.png", "-"},
		{"/usr/local/bin/codex", "exec", "resume", id, "continue the task"},
		{"codex-x86_64-unknown-linux-musl", "exec", "resume", id, "--json"},
		{"codex-aarch64-unknown-linux-musl", "exec", "resume", id, "--json"},
		{"codex", "exec", "--config=model=x", "resume", id, "prompt"},
		{"codex", "exec", "resume", "--json", id},
		{"codex", "exec", "resume", id, "--", "--last"},
		{"codex", "exec", "resume", "--", id, "prompt"},
		{"codex", "exec", "resume", id, "-"},
	}
	for _, args := range valid {
		if !codexExecResumeTargetsThread(args, id) {
			t.Errorf("codexExecResumeTargetsThread(%q) = false, want true", args)
		}
	}

	invalid := [][]string{
		nil,
		{"codex"},
		{"codex", "exec"},
		{"codex", "exec", "resume"},
		{"codex", "exec", "resume", other},
		{"codex", "exec", "resume", "--last"},
		{"codex", "exec", "resume", id, "--last"},
		{"codex", "exec", "resume", id, "--all"},
		{"codex", "exec", "resume", id, "--remote", "ws://127.0.0.1:1"},
		{"codex", "exec", "resume", id, "--remote-auth-token-env", "TOKEN"},
		{"codex", "exec", "resume", id, "--cloud"},
		{"codex", "exec", "resume", id, "--env", "env-1"},
		{"codex", "exec", "resume", id, "--not-a-codex-flag"},
		{"codex", "exec", "resume", id, "-x"},
		{"codex", "exec", "resume", id, "--json=1"},
		{"codex", "exec", "resume", id, "-m"},
		{"codex", "exec", "resume", id, "-m=gpt-5"},
		{"codex", "exec", "resume", id, "one", "two"},
		{"codex", "exec", "resume", id, "--help"},
		{"codex", "exec", "--help"},
		{"codex", "app-server"},
		{"codex", "mcp-server"},
		{"codex", "resume", id},
		{"codex", "exec", id},
		{"codex", "exec", "--", "resume", id},
		{"notcodex", "exec", "resume", id},
		{"codex", "exec", "--remote", "ws://127.0.0.1:1", "resume", id},
		{"codex", "exec", "resume", id, "--web-search"},
		{"codex", "exec", "resume", id, "prompt", "--json", "extra"},
	}
	for _, args := range invalid {
		if codexExecResumeTargetsThread(args, id) {
			t.Errorf("codexExecResumeTargetsThread(%q) = true, want false", args)
		}
	}
}

func TestCodexWriterProcParsing(t *testing.T) {
	statLine := "123 (codex (test) worker) S 1 123 123 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 987654321 0 0\n"
	stat, err := parseCodexProcStat(123, []byte(statLine))
	if err != nil {
		t.Fatalf("parseCodexProcStat: %v", err)
	}
	if stat.state != "S" || stat.ppid != 1 || stat.startTime != 987654321 {
		t.Fatalf("parseCodexProcStat = %+v", stat)
	}
	if _, err := parseCodexProcStat(124, []byte(statLine)); err == nil {
		t.Fatal("parseCodexProcStat accepted a mismatched pid")
	}
	if _, err := parseCodexProcStat(123, []byte("not a stat line")); err == nil {
		t.Fatal("parseCodexProcStat accepted malformed input")
	}

	locksText := `1: FLOCK  ADVISORY  WRITE 123 08:01:111 0 EOF
2: -> FLOCK  ADVISORY  WRITE 456 08:01:111 0 EOF
3: POSIX  ADVISORY  WRITE 789 08:01:222 0 EOF
4: FLOCK  ADVISORY  READ 321 08:01:333 0 EOF
not a lock line
5: FLOCK  ADVISORY  WRITE 999 fd:02:111 0 EOF
`
	locks := parseCodexProcLocks([]byte(locksText))
	if len(locks) != 5 {
		t.Fatalf("parseCodexProcLocks returned %d entries, want 5", len(locks))
	}
	dev := unix.Mkdev(8, 1)
	if pid, err := codexLockHolder(locks, dev, 111); err == nil || pid != 0 {
		t.Fatalf("codexLockHolder with waiter = (%d, %v), want error", pid, err)
	}
	single := parseCodexProcLocks([]byte("1: FLOCK  ADVISORY  WRITE 123 08:01:111 0 EOF\n"))
	pid, err := codexLockHolder(single, dev, 111)
	if err != nil || pid != 123 {
		t.Fatalf("codexLockHolder single = (%d, %v), want 123", pid, err)
	}
	readOnly := parseCodexProcLocks([]byte("1: FLOCK  ADVISORY  READ 123 08:01:111 0 EOF\n"))
	if _, err := codexLockHolder(readOnly, dev, 111); err == nil {
		t.Fatal("codexLockHolder accepted a shared flock")
	}
	posixOnly := parseCodexProcLocks([]byte("1: POSIX  ADVISORY  WRITE 123 08:01:111 0 EOF\n"))
	if _, err := codexLockHolder(posixOnly, dev, 111); err == nil {
		t.Fatal("codexLockHolder accepted a POSIX lock")
	}
	if _, err := codexLockHolder(single, dev, 112); err == nil {
		t.Fatal("codexLockHolder accepted a different inode")
	}
	if _, err := codexLockHolder(parseCodexProcLocks([]byte("1: FLOCK  ADVISORY  WRITE 123 fd:02:111 0 EOF\n")), dev, 111); err == nil {
		t.Fatal("codexLockHolder matched only the inode and ignored the device")
	}
}

func TestCodexWriterCanonicalIDAndExecutableNames(t *testing.T) {
	id := codexWriterTestThreadA
	if canonical, ok := canonicalCodexThreadID(id); !ok || canonical != id {
		t.Fatalf("canonicalCodexThreadID(%q) = (%q, %v)", id, canonical, ok)
	}
	for _, invalid := range []string{"", "not-a-uuid", strings.ToUpper(id), strings.ReplaceAll(id, "-", ""), "urn:uuid:" + id} {
		if canonical, ok := canonicalCodexThreadID(invalid); ok || canonical != "" {
			t.Errorf("canonicalCodexThreadID(%q) = (%q, %v), want false", invalid, canonical, ok)
		}
	}
	for _, name := range []string{"codex", "codex-x86_64-unknown-linux-musl", "codex-aarch64-unknown-linux-musl"} {
		if !isCodexExecutableName(name) {
			t.Errorf("isCodexExecutableName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "notcodex", "codex.js", "codex-custom", "Codex", "codex "} {
		if isCodexExecutableName(name) {
			t.Errorf("isCodexExecutableName(%q) = true, want false", name)
		}
	}
}

func newCodexWriterTestHome(t *testing.T, threadID string) (string, string) {
	t.Helper()
	home := t.TempDir()
	lockDir := filepath.Join(home, "thread-writer-locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(lockDir, threadID+".lock")
	if err := os.WriteFile(lockPath, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockDir, codexCoordinationLock), []byte("coordination-sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, lockPath
}

func codexWriterTestBinary(t *testing.T, name string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	target := filepath.Join(t.TempDir(), name)
	if err := os.Link(self, target); err != nil {
		// Copying the whole package test binary is too heavy for a fixture.
		t.Skipf("cannot hard-link test binary as %s for the codex writer fixture: %v", name, err)
	}
	return target
}

type codexWriterTestProcess struct {
	t         *testing.T
	pid       int
	startTime uint64
	pidfd     int
	outPath   string
}

// startCodexWriterTestProcess re-executes the test binary as a lock-holding
// helper through a short-lived shell, so the helper is not a descendant of the
// test process. That makes it an external writer, matching the production
// takeover boundary instead of the connector's own-run protection.
func startCodexWriterTestProcess(t *testing.T, home, exeName string, args []string) *codexWriterTestProcess {
	t.Helper()
	helper := codexWriterTestBinary(t, exeName)
	lockPath := filepath.Join(home, "thread-writer-locks", codexWriterTestThreadA+".lock")
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out")
	pidPath := filepath.Join(dir, "pid")
	script := `"$0" "$@" >"$WAYSTATION_CODEX_WRITER_TEST_OUT" 2>&1 & echo $! >"$WAYSTATION_CODEX_WRITER_TEST_PID"; exit 0`
	shellArgs := append([]string{"-c", script, helper}, args...)
	cmd := exec.Command("/bin/sh", shellArgs...)
	cmd.Env = append(os.Environ(),
		codexWriterTestHelperEnv+"=1",
		codexWriterTestHelperLockEnv+"="+lockPath,
		codexWriterTestHelperOutEnv+"="+outPath,
		codexWriterTestHelperPIDEnv+"="+pidPath,
	)
	cmd.Stdin = nil
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("launch codex writer helper: %v: %s", err, stderr.String())
	}
	pid, err := waitCodexWriterTestPID(pidPath)
	if err != nil {
		t.Fatalf("codex writer helper pid: %v", err)
	}
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatalf("pidfd for codex writer helper %d: %v", pid, err)
	}
	proc := &codexWriterTestProcess{t: t, pid: pid, pidfd: pidfd, outPath: outPath}
	t.Cleanup(proc.cleanup)
	waitCodexWriterTestOutput(t, outPath)

	deadline := time.Now().Add(5 * time.Second)
	for {
		stat, statErr := readCodexProcStat(pid)
		if statErr == nil && stat.ppid != os.Getpid() && stat.ppid > 0 {
			proc.startTime = stat.startTime
			break
		}
		if time.Now().After(deadline) {
			proc.cleanup()
			t.Fatalf("codex writer helper %d was not detached from the test process", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return proc
}

func waitCodexWriterTestPID(path string) (int, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(path); err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 1 {
				return pid, nil
			}
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("timed out waiting for helper pid file %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitCodexWriterTestOutput(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		if bytes.Contains(data, []byte("READY\n")) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("codex writer helper did not become ready; output: %q", data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *codexWriterTestProcess) alive() bool {
	stat, err := readCodexProcStat(p.pid)
	if err != nil {
		return false
	}
	if p.startTime != 0 && stat.startTime != p.startTime {
		return false
	}
	return codexProcessRunning(stat.state)
}

func (p *codexWriterTestProcess) waitExit(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for p.alive() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func (p *codexWriterTestProcess) requireAlive(t *testing.T) {
	t.Helper()
	time.Sleep(100 * time.Millisecond)
	if !p.alive() {
		data, _ := os.ReadFile(p.outPath)
		t.Fatalf("codex writer helper exited unexpectedly; output: %q", data)
	}
}

func (p *codexWriterTestProcess) kill() {
	if p.alive() {
		_ = unix.PidfdSendSignal(p.pidfd, unix.SIGKILL, nil, 0)
		p.waitExit(2 * time.Second)
	}
}

func (p *codexWriterTestProcess) cleanup() {
	if p == nil || p.pidfd < 0 {
		return
	}
	p.kill()
	_ = unix.Close(p.pidfd)
	p.pidfd = -1
}
