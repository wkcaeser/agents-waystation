//go:build linux

package internal

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const (
	codexWriterLockDirectory = "thread-writer-locks"
	codexWriterLockSuffix    = ".lock"
	codexCoordinationLock    = ".coordination.lock"
	maxCodexProcFileBytes    = 1 << 20
	maxCodexAncestorDepth    = 128
)

var errCodexWriterLockAbsent = errors.New("codex thread writer lock file is absent")

// codexExternalWriter records the identity of a verified, dedicated
// `codex exec ... resume <thread>` process that owns the upstream writer lock.
// The zero value means that no external writer may be interrupted. Every field
// is comparable so callers can compare values directly.
type codexExternalWriter struct {
	pid       int
	startTime uint64
	uid       uint32
	codexHome string
	threadID  string
	lockDev   uint64
	lockIno   uint64
	exeDev    uint64
	exeIno    uint64
}

type codexThreadLock struct {
	home     string
	threadID string
	path     string
	file     *os.File
	dev      uint64
	ino      uint64
}

// probeCodexWriter checks the upstream thread writer lock without creating or
// writing anything. Availability is proven with a short nonblocking flock,
// coordinated through the existing .coordination.lock when it is present so a
// writer cannot be in the middle of acquiring the lock we probe. The thread
// lock file itself is never created or removed.
func probeCodexWriter(codexHome, threadID string) (sessionAccessResult, codexExternalWriter) {
	unknown := sessionAccessResult{Status: "unknown"}
	lock, err := openCodexThreadLock(codexHome, threadID)
	if errors.Is(err, errCodexWriterLockAbsent) {
		return sessionAccessResult{Status: "available"}, codexExternalWriter{}
	}
	if err != nil {
		return unknown, codexExternalWriter{}
	}
	defer lock.file.Close()

	coordFile, coordPresent, err := openCodexCoordinationLock(filepath.Dir(lock.path))
	if err != nil {
		return unknown, codexExternalWriter{}
	}
	coordLocked := false
	if coordFile != nil {
		defer coordFile.Close()
	}
	if coordPresent {
		coordLocked, err = codexTryFlock(coordFile)
		if err != nil {
			return unknown, codexExternalWriter{}
		}
		if !coordLocked {
			// A writer is acquiring a thread lock or publishing under the
			// coordination lock. Do not touch the thread lock in that window.
			// /proc/locks can still prove the thread is occupied, but it cannot
			// prove it is free, so an unlisted lock stays unknown.
			locks, readErr := readCodexProcLocks()
			if readErr == nil && codexLockFileState(locks, lock.dev, lock.ino) == codexLockFileHeld {
				return sessionAccessResult{Status: "occupied"}, codexExternalWriter{}
			}
			return unknown, codexExternalWriter{}
		}
		defer func() {
			if coordLocked {
				codexUnlockFile(coordFile)
			}
		}()
	}

	threadLocked, err := codexTryFlock(lock.file)
	if err != nil {
		return unknown, codexExternalWriter{}
	}
	if threadLocked {
		codexUnlockFile(lock.file)
		return sessionAccessResult{Status: "available"}, codexExternalWriter{}
	}

	// The thread lock is actively held. Release coordination before slower
	// process inspection so unrelated writers are not blocked.
	if coordLocked {
		codexUnlockFile(coordFile)
		coordLocked = false
	}
	if !coordPresent {
		// A current Codex writer always creates and holds the coordination lock
		// while acquiring a thread lock. Without that file this is not a
		// verifiable upstream writer, even though the thread lock is occupied.
		return sessionAccessResult{Status: "occupied"}, codexExternalWriter{}
	}

	writer, err := verifyCodexWriter(lock)
	if err != nil {
		return sessionAccessResult{Status: "occupied"}, codexExternalWriter{}
	}
	return sessionAccessResult{Status: "occupied"}, writer
}

// releaseCodexWriter independently revalidates the stored writer identity and
// sends one graceful SIGINT through a pidfd. It never escalates to SIGKILL and
// never waits for the process to exit.
func releaseCodexWriter(writer codexExternalWriter) error {
	zero := codexExternalWriter{}
	if writer == zero {
		return errors.New("no verified external codex writer")
	}
	if writer.pid <= 1 {
		return errors.New("invalid codex writer pid")
	}
	canonical, ok := canonicalCodexThreadID(writer.threadID)
	if !ok || canonical != writer.threadID {
		return errors.New("invalid codex writer thread id")
	}
	if writer.codexHome == "" || !filepath.IsAbs(writer.codexHome) || filepath.Clean(writer.codexHome) != writer.codexHome {
		return errors.New("invalid codex writer home")
	}
	if writer.uid != uint32(os.Geteuid()) {
		return errors.New("codex writer is owned by another user")
	}
	if writer.pid == os.Getpid() {
		return errors.New("refusing to signal the current process")
	}

	lock, err := openCodexThreadLockAt(writer.codexHome, writer.threadID)
	if err != nil {
		if errors.Is(err, errCodexWriterLockAbsent) {
			return errors.New("codex writer lock file is no longer present")
		}
		return fmt.Errorf("revalidate codex writer lock: %w", err)
	}
	defer lock.file.Close()
	if lock.dev != writer.lockDev || lock.ino != writer.lockIno {
		return errors.New("codex writer lock file identity changed")
	}

	pidfd, err := unix.PidfdOpen(writer.pid, 0)
	if err != nil {
		return fmt.Errorf("open pidfd for codex writer: %w", err)
	}
	defer unix.Close(pidfd)

	locks, err := readCodexProcLocks()
	if err != nil {
		return err
	}
	pid, err := codexLockHolder(locks, lock.dev, lock.ino)
	if err != nil || pid != writer.pid {
		return errors.New("codex writer lock holder changed")
	}

	if _, err := validateCodexWriterProcess(writer.pid, lock, &writer); err != nil {
		return err
	}

	// Recheck the kernel lock table and process identity immediately before the
	// signal. The pidfd pins the validated process even if its pid is reused.
	locks, err = readCodexProcLocks()
	if err != nil {
		return err
	}
	pid, err = codexLockHolder(locks, lock.dev, lock.ino)
	if err != nil || pid != writer.pid {
		return errors.New("codex writer lock holder changed before signal")
	}
	stat, err := readCodexProcStat(writer.pid)
	if err != nil {
		return err
	}
	if stat.startTime != writer.startTime || !codexProcessRunning(stat.state) {
		return errors.New("codex writer changed before signal")
	}
	if !codexLockPathMatches(lock) {
		return errors.New("codex writer lock path changed before signal")
	}

	if err := unix.PidfdSendSignal(pidfd, unix.SIGINT, nil, 0); err != nil {
		return fmt.Errorf("interrupt codex writer: %w", err)
	}
	return nil
}

func canonicalCodexThreadID(threadID string) (string, bool) {
	if threadID == "" || len(threadID) > 64 {
		return "", false
	}
	parsed, err := uuid.Parse(threadID)
	if err != nil {
		return "", false
	}
	canonical := parsed.String()
	if canonical != threadID {
		return "", false
	}
	return canonical, true
}

func resolveCodexHome(codexHome string) (string, error) {
	if codexHome == "" || strings.IndexByte(codexHome, 0) >= 0 {
		return "", errors.New("codex home is empty or invalid")
	}
	abs, err := filepath.Abs(codexHome)
	if err != nil {
		return "", fmt.Errorf("resolve codex home: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(abs))
	if err != nil {
		return "", fmt.Errorf("resolve codex home: %w", err)
	}
	resolved = filepath.Clean(resolved)
	if !filepath.IsAbs(resolved) {
		return "", errors.New("resolved codex home is not absolute")
	}
	return resolved, nil
}

func openCodexThreadLock(codexHome, threadID string) (*codexThreadLock, error) {
	canonical, ok := canonicalCodexThreadID(threadID)
	if !ok {
		return nil, errors.New("invalid codex thread id")
	}
	home, err := resolveCodexHome(codexHome)
	if err != nil {
		return nil, err
	}
	return openCodexThreadLockAt(home, canonical)
}

func openCodexThreadLockAt(home, threadID string) (*codexThreadLock, error) {
	if !filepath.IsAbs(home) || filepath.Clean(home) != home {
		return nil, errors.New("codex home is not a clean absolute path")
	}
	homeInfo, err := os.Lstat(home)
	if err != nil {
		return nil, fmt.Errorf("inspect codex home: %w", err)
	}
	if !homeInfo.IsDir() {
		return nil, fmt.Errorf("codex home %q is not a directory", home)
	}

	lockDir := filepath.Join(home, codexWriterLockDirectory)
	lockDirInfo, err := os.Lstat(lockDir)
	if err != nil {
		return nil, fmt.Errorf("inspect codex writer lock directory: %w", err)
	}
	if !lockDirInfo.IsDir() {
		return nil, fmt.Errorf("codex writer lock directory %q is not a regular directory", lockDir)
	}

	lockPath := filepath.Join(lockDir, threadID+codexWriterLockSuffix)
	pathInfo, err := os.Lstat(lockPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, codexLockFileAbsent(lockDir)
		}
		return nil, fmt.Errorf("inspect codex writer lock: %w", err)
	}
	if !pathInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("codex writer lock %q is not a regular file", lockPath)
	}

	file, err := os.OpenFile(lockPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, codexLockFileAbsent(lockDir)
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("codex writer lock %q is a symbolic link", lockPath)
		}
		return nil, fmt.Errorf("open codex writer lock: %w", err)
	}
	fail := func(err error) (*codexThreadLock, error) {
		_ = file.Close()
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return fail(fmt.Errorf("stat codex writer lock: %w", err))
	}
	if !info.Mode().IsRegular() {
		return fail(fmt.Errorf("codex writer lock %q is not a regular file", lockPath))
	}
	dev, ino := statDevIno(info)
	latest, err := os.Lstat(lockPath)
	if err != nil {
		return fail(fmt.Errorf("reinspect codex writer lock: %w", err))
	}
	if !latest.Mode().IsRegular() {
		return fail(fmt.Errorf("codex writer lock %q is not a regular file", lockPath))
	}
	if latestDev, latestIno := statDevIno(latest); latestDev != dev || latestIno != ino {
		return fail(fmt.Errorf("codex writer lock %q changed while opening", lockPath))
	}
	return &codexThreadLock{
		home:     home,
		threadID: threadID,
		path:     lockPath,
		file:     file,
		dev:      dev,
		ino:      ino,
	}, nil
}

// codexLockFileAbsent only reports the lock file as absent when its verified
// lock directory still exists as a real directory.
func codexLockFileAbsent(lockDir string) error {
	info, err := os.Lstat(lockDir)
	if err != nil {
		return fmt.Errorf("reinspect codex writer lock directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("codex writer lock directory changed")
	}
	return errCodexWriterLockAbsent
}

// openCodexCoordinationLock opens the existing upstream coordination lock
// read-only. It never creates the file. The returned bool reports whether the
// file was present; a missing coordination file is not an error so callers can
// fall back to the actual thread flock.
func openCodexCoordinationLock(lockDir string) (*os.File, bool, error) {
	path := filepath.Join(lockDir, codexCoordinationLock)
	pathInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("inspect codex writer coordination lock: %w", err)
	}
	if !pathInfo.Mode().IsRegular() {
		return nil, false, fmt.Errorf("codex writer coordination lock %q is not a regular file", path)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, fmt.Errorf("codex writer coordination lock %q is a symbolic link", path)
		}
		return nil, false, fmt.Errorf("open codex writer coordination lock: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("stat codex writer coordination lock: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, false, fmt.Errorf("codex writer coordination lock %q is not a regular file", path)
	}
	dev, ino := statDevIno(info)
	latest, err := os.Lstat(path)
	if err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("reinspect codex writer coordination lock: %w", err)
	}
	if !latest.Mode().IsRegular() {
		_ = file.Close()
		return nil, false, fmt.Errorf("codex writer coordination lock %q is not a regular file", path)
	}
	if latestDev, latestIno := statDevIno(latest); latestDev != dev || latestIno != ino {
		_ = file.Close()
		return nil, false, fmt.Errorf("codex writer coordination lock %q changed while opening", path)
	}
	return file, true, nil
}

// codexTryFlock attempts one nonblocking exclusive flock. It never blocks.
func codexTryFlock(file *os.File) (bool, error) {
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return false, nil
		}
		return false, fmt.Errorf("probe codex writer lock: %w", err)
	}
}

func codexUnlockFile(file *os.File) {
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

func verifyCodexWriter(lock *codexThreadLock) (codexExternalWriter, error) {
	var zero codexExternalWriter
	locks, err := readCodexProcLocks()
	if err != nil {
		return zero, err
	}
	pid, err := codexLockHolder(locks, lock.dev, lock.ino)
	if err != nil {
		return zero, err
	}
	if pid == os.Getpid() {
		return zero, errors.New("codex writer lock is held by this process")
	}

	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return zero, fmt.Errorf("open pidfd for codex writer: %w", err)
	}
	defer unix.Close(pidfd)

	locks, err = readCodexProcLocks()
	if err != nil {
		return zero, err
	}
	pidAgain, err := codexLockHolder(locks, lock.dev, lock.ino)
	if err != nil || pidAgain != pid {
		return zero, errors.New("codex writer lock holder changed during validation")
	}

	writer, err := validateCodexWriterProcess(pid, lock, nil)
	if err != nil {
		return zero, err
	}

	locks, err = readCodexProcLocks()
	if err != nil {
		return zero, err
	}
	pidFinal, err := codexLockHolder(locks, lock.dev, lock.ino)
	if err != nil || pidFinal != pid {
		return zero, errors.New("codex writer lock holder changed during validation")
	}
	if !codexLockPathMatches(lock) {
		return zero, errors.New("codex writer lock path changed during validation")
	}
	return writer, nil
}

// validateCodexWriterProcess proves that pid is a dedicated codex exec resume
// for lock.threadID, owned by the current user, holds the exact lock file, and
// is not part of this connector process tree. expected is non-nil during
// release and must match the observed identity exactly.
func validateCodexWriterProcess(pid int, lock *codexThreadLock, expected *codexExternalWriter) (codexExternalWriter, error) {
	var zero codexExternalWriter
	if pid <= 1 || pid == os.Getpid() {
		return zero, errors.New("invalid codex writer process")
	}
	protected, err := codexWriterProtectedByConnector(pid)
	if err != nil {
		return zero, err
	}
	if protected {
		return zero, errors.New("codex writer belongs to a running connector")
	}

	stat, err := readCodexProcStat(pid)
	if err != nil {
		return zero, err
	}
	if !codexProcessRunning(stat.state) || stat.startTime == 0 {
		return zero, errors.New("codex writer is not running")
	}

	uids, err := readCodexProcUIDs(pid)
	if err != nil {
		return zero, err
	}
	uid := uint32(os.Geteuid())
	for _, candidate := range uids {
		if candidate != uid {
			return zero, errors.New("codex writer is not owned by the current user")
		}
	}

	_, exeDev, exeIno, err := readCodexProcExe(pid)
	if err != nil {
		return zero, err
	}
	args, err := readCodexProcCmdline(pid)
	if err != nil {
		return zero, err
	}
	if !codexExecResumeTargetsThread(args, lock.threadID) {
		return zero, errors.New("codex writer is not a dedicated codex exec resume for this thread")
	}
	holds, err := codexProcessHoldsLock(pid, lock.dev, lock.ino)
	if err != nil {
		return zero, err
	}
	if !holds {
		return zero, errors.New("codex writer does not hold the thread writer lock file")
	}

	// Guard against exec/pid races while the process was being inspected.
	statAfter, err := readCodexProcStat(pid)
	if err != nil {
		return zero, err
	}
	if statAfter.startTime != stat.startTime || !codexProcessRunning(statAfter.state) {
		return zero, errors.New("codex writer changed during validation")
	}

	writer := codexExternalWriter{
		pid:       pid,
		startTime: stat.startTime,
		uid:       uid,
		codexHome: lock.home,
		threadID:  lock.threadID,
		lockDev:   lock.dev,
		lockIno:   lock.ino,
		exeDev:    exeDev,
		exeIno:    exeIno,
	}
	if expected != nil && writer != *expected {
		return zero, errors.New("codex writer identity changed")
	}
	return writer, nil
}

// codexWriterProtectedByConnector reports whether this connector process is an
// ancestor of pid. The connector's own codex exec children must never be
// interrupted through the external-takeover path; the connector manages those
// runs itself.
func codexWriterProtectedByConnector(pid int) (bool, error) {
	self := os.Getpid()
	seen := make(map[int]struct{})
	for current, depth := pid, 0; current > 1 && depth < maxCodexAncestorDepth; depth++ {
		if current == self {
			return true, nil
		}
		if _, ok := seen[current]; ok {
			return false, errors.New("codex writer process ancestry contains a cycle")
		}
		seen[current] = struct{}{}
		stat, err := readCodexProcStat(current)
		if err != nil {
			// An uninspectable ancestor is inconclusive, not safe. Fail closed
			// rather than risk interrupting one of the connector's own runs.
			return false, fmt.Errorf("inspect codex writer ancestor %d: %w", current, err)
		}
		if stat.ppid <= 1 || stat.ppid == current {
			return false, nil
		}
		current = stat.ppid
	}
	if len(seen) >= maxCodexAncestorDepth {
		return false, errors.New("codex writer process ancestry is too deep")
	}
	return false, nil
}

func codexProcessRunning(state string) bool {
	if len(state) != 1 {
		return false
	}
	return state != "Z" && state != "X" && state != "x"
}

type codexProcStat struct {
	state     string
	ppid      int
	startTime uint64
}

func readCodexProcStat(pid int) (codexProcStat, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return codexProcStat{}, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	return parseCodexProcStat(pid, data)
}

func parseCodexProcStat(pid int, data []byte) (codexProcStat, error) {
	text := string(data)
	open := strings.IndexByte(text, '(')
	close := strings.LastIndexByte(text, ')')
	if open <= 0 || close <= open || close+1 >= len(text) {
		return codexProcStat{}, errors.New("malformed /proc stat")
	}
	if strings.TrimSpace(text[:open]) != strconv.Itoa(pid) {
		return codexProcStat{}, errors.New("unexpected pid in /proc stat")
	}
	rest := strings.Fields(text[close+1:])
	if len(rest) < 20 {
		return codexProcStat{}, errors.New("malformed /proc stat fields")
	}
	ppid, err := strconv.Atoi(rest[1])
	if err != nil {
		return codexProcStat{}, fmt.Errorf("parse /proc stat parent pid: %w", err)
	}
	startTime, err := strconv.ParseUint(rest[19], 10, 64)
	if err != nil {
		return codexProcStat{}, fmt.Errorf("parse /proc stat start time: %w", err)
	}
	return codexProcStat{state: rest[0], ppid: ppid, startTime: startTime}, nil
}

func readCodexProcUIDs(pid int) ([4]uint32, error) {
	var uids [4]uint32
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return uids, fmt.Errorf("read /proc/%d/status: %w", pid, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return uids, errors.New("malformed Uid line in /proc status")
		}
		for i := 0; i < len(uids); i++ {
			value, err := strconv.ParseUint(fields[i+1], 10, 32)
			if err != nil {
				return [4]uint32{}, fmt.Errorf("parse Uid in /proc status: %w", err)
			}
			uids[i] = uint32(value)
		}
		return uids, nil
	}
	return uids, errors.New("missing Uid line in /proc status")
}

func readCodexProcExe(pid int) (string, uint64, uint64, error) {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", 0, 0, fmt.Errorf("read executable of codex writer: %w", err)
	}
	if !filepath.IsAbs(exe) || strings.HasSuffix(exe, " (deleted)") {
		return "", 0, 0, errors.New("codex writer executable is not a live absolute path")
	}
	if !isCodexExecutableName(filepath.Base(exe)) {
		return "", 0, 0, errors.New("codex writer executable is not codex")
	}
	info, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", 0, 0, fmt.Errorf("stat codex writer executable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", 0, 0, errors.New("codex writer executable is not a regular executable")
	}
	dev, ino := statDevIno(info)
	return exe, dev, ino, nil
}

func isCodexExecutableName(name string) bool {
	switch name {
	case "codex",
		"codex-x86_64-unknown-linux-musl",
		"codex-aarch64-unknown-linux-musl",
		"codex-x86_64-unknown-linux-gnu",
		"codex-aarch64-unknown-linux-gnu":
		return true
	}
	return false
}

func readCodexProcCmdline(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, fmt.Errorf("read command line of codex writer: %w", err)
	}
	if len(data) > maxCodexProcFileBytes {
		return nil, errors.New("codex writer command line is too large")
	}
	if len(data) == 0 {
		return nil, errors.New("codex writer command line is empty")
	}
	if data[len(data)-1] == 0 {
		data = data[:len(data)-1]
	}
	parts := bytes.Split(data, []byte{0})
	if len(parts) == 0 || len(parts[0]) == 0 {
		return nil, errors.New("codex writer command line has no executable")
	}
	args := make([]string, len(parts))
	for i, part := range parts {
		args[i] = string(part)
	}
	return args, nil
}

func codexProcessHoldsLock(pid int, dev, ino uint64) (bool, error) {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("list codex writer file descriptors: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !isDecimal(name) {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, fmt.Errorf("inspect codex writer file descriptor: %w", err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		fdDev, fdIno := statDevIno(info)
		if fdDev == dev && fdIno == ino {
			return true, nil
		}
	}
	return false, nil
}

func isDecimal(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

type codexProcLock struct {
	blocked bool
	mode    string
	kind    string
	access  string
	pid     int
	dev     uint64
	ino     uint64
}

func readCodexProcLocks() ([]codexProcLock, error) {
	data, err := os.ReadFile("/proc/locks")
	if err != nil {
		return nil, fmt.Errorf("read /proc/locks: %w", err)
	}
	return parseCodexProcLocks(data), nil
}

func parseCodexProcLocks(data []byte) []codexProcLock {
	var locks []codexProcLock
	for _, line := range strings.Split(string(data), "\n") {
		if lock, ok := parseCodexProcLockLine(line); ok {
			locks = append(locks, lock)
		}
	}
	return locks
}

func parseCodexProcLockLine(line string) (codexProcLock, bool) {
	fields := strings.Fields(line)
	if len(fields) < 8 {
		return codexProcLock{}, false
	}
	if !strings.HasSuffix(fields[0], ":") {
		return codexProcLock{}, false
	}
	if _, err := strconv.Atoi(strings.TrimSuffix(fields[0], ":")); err != nil {
		return codexProcLock{}, false
	}
	index := 1
	blocked := false
	if index < len(fields) && fields[index] == "->" {
		blocked = true
		index++
	}
	if len(fields) < index+7 {
		return codexProcLock{}, false
	}
	pid, err := strconv.Atoi(fields[index+3])
	if err != nil {
		return codexProcLock{}, false
	}
	device := strings.Split(fields[index+4], ":")
	if len(device) != 3 {
		return codexProcLock{}, false
	}
	major, err := strconv.ParseUint(device[0], 16, 32)
	if err != nil {
		return codexProcLock{}, false
	}
	minor, err := strconv.ParseUint(device[1], 16, 32)
	if err != nil {
		return codexProcLock{}, false
	}
	ino, err := strconv.ParseUint(device[2], 10, 64)
	if err != nil {
		return codexProcLock{}, false
	}
	return codexProcLock{
		blocked: blocked,
		mode:    fields[index+1],
		kind:    fields[index],
		access:  fields[index+2],
		pid:     pid,
		dev:     unix.Mkdev(uint32(major), uint32(minor)),
		ino:     ino,
	}, true
}

// codexLockHolder returns the single exclusive flock holder for dev:ino.
// Waiters, shared locks, other lock kinds, and multiple holders all fail closed.
func codexLockHolder(locks []codexProcLock, dev, ino uint64) (int, error) {
	var matches []codexProcLock
	for _, lock := range locks {
		if lock.dev == dev && lock.ino == ino {
			matches = append(matches, lock)
		}
	}
	if len(matches) == 0 {
		return 0, errors.New("codex writer lock has no kernel holder")
	}
	if len(matches) != 1 {
		return 0, errors.New("codex writer lock has multiple kernel holders or waiters")
	}
	holder := matches[0]
	if holder.blocked || holder.kind != "FLOCK" || holder.access != "WRITE" || holder.pid <= 1 {
		return 0, errors.New("codex writer lock is not a single exclusive flock")
	}
	return holder.pid, nil
}

type codexLockFileStatus int

const (
	codexLockFileFree codexLockFileStatus = iota
	codexLockFileHeld
	codexLockFileAnomalous
)

// codexLockFileState distinguishes a provably free upstream writer lock from
// an occupied one. The upstream lock file is only used with flock, so any
// non-flock or waiter-only entry is treated as anomalous (unknown) instead of
// claiming the lock is free.
func codexLockFileState(locks []codexProcLock, dev, ino uint64) codexLockFileStatus {
	matched := false
	for _, lock := range locks {
		if lock.dev != dev || lock.ino != ino {
			continue
		}
		matched = true
		if !lock.blocked && lock.kind == "FLOCK" {
			return codexLockFileHeld
		}
	}
	if matched {
		return codexLockFileAnomalous
	}
	return codexLockFileFree
}

func codexLockPathMatches(lock *codexThreadLock) bool {
	info, err := os.Lstat(lock.path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	dev, ino := statDevIno(info)
	return dev == lock.dev && ino == lock.ino
}

type codexOptionSpec struct {
	takesValue bool
	forbidden  bool
}

var codexExecOptions = map[string]codexOptionSpec{
	"-c":                      {takesValue: true},
	"--config":                {takesValue: true},
	"--web-search":            {takesValue: true},
	"--approvals-reviewer":    {takesValue: true},
	"--enable":                {takesValue: true},
	"--disable":               {takesValue: true},
	"--service-tier":          {takesValue: true},
	"--env":                   {takesValue: true, forbidden: true},
	"--reasoning-summary":     {takesValue: true},
	"--verbosity":             {takesValue: true},
	"--effort":                {takesValue: true},
	"--remote":                {takesValue: true, forbidden: true},
	"--remote-auth-token-env": {takesValue: true, forbidden: true},
	"-i":                      {takesValue: true},
	"--image":                 {takesValue: true},
	"-m":                      {takesValue: true},
	"--model":                 {takesValue: true},
	"--local-provider":        {takesValue: true},
	"-p":                      {takesValue: true},
	"--profile":               {takesValue: true},
	"-s":                      {takesValue: true},
	"--sandbox":               {takesValue: true},
	"-C":                      {takesValue: true},
	"--cd":                    {takesValue: true},
	"--add-dir":               {takesValue: true},
	"--thread-source":         {takesValue: true},
	"--cyber-access-program":  {takesValue: true},
	"--output-schema":         {takesValue: true},
	"--color":                 {takesValue: true},
	"-o":                      {takesValue: true},
	"--output-last-message":   {takesValue: true},
	"--read-memories":         {},
	"--no-read-memories":      {},
	"--subagents":             {},
	"--no-subagents":          {},
	"--cloud":                 {forbidden: true},
	"--strict-config":         {},
	"--oss":                   {},
	"--approve-for-me":        {},
	"--dangerously-bypass-approvals-and-sandbox": {},
	"--dangerously-bypass-hook-trust":            {},
	"--worktree":                                 {},
	"--skip-git-repo-check":                      {},
	"--trust":                                    {},
	"--ephemeral":                                {},
	"--ignore-user-config":                       {},
	"--ignore-rules":                             {},
	"--json":                                     {},
}

var codexResumeOptions = map[string]codexOptionSpec{
	"-c":                      {takesValue: true},
	"--config":                {takesValue: true},
	"--web-search":            {takesValue: true},
	"--approvals-reviewer":    {takesValue: true},
	"--enable":                {takesValue: true},
	"--disable":               {takesValue: true},
	"--last":                  {forbidden: true},
	"--all":                   {forbidden: true},
	"-i":                      {takesValue: true},
	"--image":                 {takesValue: true},
	"--cloud":                 {forbidden: true},
	"--env":                   {takesValue: true, forbidden: true},
	"--reasoning-summary":     {takesValue: true},
	"--verbosity":             {takesValue: true},
	"--effort":                {takesValue: true},
	"--remote":                {takesValue: true, forbidden: true},
	"--remote-auth-token-env": {takesValue: true, forbidden: true},
	"--strict-config":         {},
	"-m":                      {takesValue: true},
	"--model":                 {takesValue: true},
	"--dangerously-bypass-approvals-and-sandbox": {},
	"--dangerously-bypass-hook-trust":            {},
	"--thread-source":                            {takesValue: true},
	"--cyber-access-program":                     {takesValue: true},
	"--skip-git-repo-check":                      {},
	"--trust":                                    {},
	"--ephemeral":                                {},
	"--ignore-user-config":                       {},
	"--ignore-rules":                             {},
	"--output-schema":                            {takesValue: true},
	"--json":                                     {},
	"-o":                                         {takesValue: true},
	"--output-last-message":                      {takesValue: true},
}

// codexExecResumeTargetsThread accepts only the conservative subset of
// `codex exec ... resume <exact UUID>` invocations documented by Codex 0.180.
// Unknown flags, shared-server modes, --last/--all, remote/cloud clients, and
// extra positionals all fail closed.
func codexExecResumeTargetsThread(args []string, threadID string) bool {
	if len(args) < 4 {
		return false
	}
	if !isCodexExecutableName(filepath.Base(args[0])) {
		return false
	}
	if args[1] != "exec" {
		return false
	}
	index := 2
	for index < len(args) {
		token := args[index]
		if token == "--" {
			return false
		}
		if token == "-" || !strings.HasPrefix(token, "-") {
			break
		}
		next, ok := consumeCodexOption(args, index, token, codexExecOptions)
		if !ok {
			return false
		}
		index = next
	}
	if index >= len(args) || args[index] != "resume" {
		return false
	}
	index++

	positionals := 0
	endOptions := false
	for index < len(args) {
		token := args[index]
		if !endOptions && token == "--" {
			endOptions = true
			index++
			continue
		}
		if !endOptions && token != "-" && strings.HasPrefix(token, "-") {
			next, ok := consumeCodexOption(args, index, token, codexResumeOptions)
			if !ok {
				return false
			}
			index = next
			continue
		}
		positionals++
		switch positionals {
		case 1:
			if token != threadID {
				return false
			}
		case 2:
			// Optional prompt (including "-" for stdin).
		default:
			return false
		}
		index++
	}
	return positionals >= 1
}

func consumeCodexOption(args []string, index int, token string, specs map[string]codexOptionSpec) (int, bool) {
	name := token
	hasInline := false
	if strings.HasPrefix(token, "--") {
		if equals := strings.IndexByte(token, '='); equals >= 0 {
			name = token[:equals]
			hasInline = true
		}
	} else if len(token) > 2 {
		// Attached short-option values are rejected to keep parsing simple and
		// conservative.
		return index, false
	}
	spec, ok := specs[name]
	if !ok || spec.forbidden {
		return index, false
	}
	if !spec.takesValue {
		if hasInline {
			return index, false
		}
		return index + 1, true
	}
	if hasInline {
		return index + 1, true
	}
	if index+1 >= len(args) {
		return index, false
	}
	return index + 2, true
}

func statDevIno(info os.FileInfo) (uint64, uint64) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0
	}
	return uint64(stat.Dev), uint64(stat.Ino)
}
