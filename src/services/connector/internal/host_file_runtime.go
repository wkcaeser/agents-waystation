package internal

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const (
	capabilityHostFile = "host.file.v1"
	maxHostFileChunk   = 1 << 20
)

// hostFileError carries the stable wire error code alongside the internal
// error so both download and stat paths classify failures identically.
type hostFileError struct {
	Code string
	Err  error
}

func (e *hostFileError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *hostFileError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func hostFileErrorf(code string, err error) *hostFileError {
	if err == nil {
		err = errors.New(code)
	}
	return &hostFileError{Code: code, Err: err}
}

// hostFileRootEscape reports whether an os.Root error is a containment refusal
// (for example a symlink inside the root that resolves outside it). Go does
// not export a sentinel for this class yet, so the platform errno and the
// documented message are both checked.
func hostFileRootEscape(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EXDEV) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, fragment := range []string{"escapes from parent", "path escapes", "outside root", "not in root"} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

func classifyHostFileOpenError(err error) string {
	switch {
	case err == nil:
		return ""
	case hostFileRootEscape(err):
		return "file_forbidden"
	case errors.Is(err, os.ErrNotExist):
		return "file_not_found"
	default:
		return "file_read_failed"
	}
}

// hostFileRoots snapshots the allowed roots for one request. Downloads may use
// the requested session's cwd in addition to the configured workspace roots.
func (r *Runtime) hostFileRoots(sessionID string) []string {
	r.mu.Lock()
	roots := append([]string(nil), r.cfg.WorkspaceRoots...)
	if sessionID != "" {
		if session := r.scan.ByID[sessionID]; session != nil {
			if cwd := strings.TrimSpace(session.Cwd); cwd != "" {
				roots = append(roots, cwd)
			}
		}
	}
	r.mu.Unlock()
	return roots
}

// normalizeHostFilePath validates and cleans the requested absolute path.
func normalizeHostFilePath(rawPath string) (string, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || strings.IndexByte(rawPath, 0) >= 0 {
		return "", errors.New("path is required")
	}
	if !filepath.IsAbs(rawPath) {
		return "", errors.New("path must be absolute")
	}
	clean, err := filepath.Abs(filepath.Clean(rawPath))
	if err != nil {
		return "", err
	}
	return clean, nil
}

// lexicalHostFileRoot returns the cleaned root and the relative path of clean
// inside it. It only decides which roots are candidates; the actual open goes
// through os.Root so symlinks cannot escape the root.
func lexicalHostFileRoot(root, clean string) (string, string, bool) {
	if strings.TrimSpace(root) == "" {
		return "", "", false
	}
	rootAbs, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return "", "", false
	}
	rel, err := filepath.Rel(rootAbs, clean)
	if err != nil {
		return "", "", false
	}
	if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return rootAbs, rel, true
	}
	return "", "", false
}

// openAllowedHostFile opens a regular file through os.Root containment. Every
// candidate root is tried independently: os.Root resolves symlinks but refuses
// any link that leaves that root, so a path whose symlink escapes the workspace
// is rejected even though a lexical check would have accepted it.
func (r *Runtime) openAllowedHostFile(rawPath, sessionID string) (*os.File, string, error) {
	clean, err := normalizeHostFilePath(rawPath)
	if err != nil {
		return nil, "file_forbidden", hostFileErrorf("file_forbidden", err)
	}
	candidate := false
	forbidden := false
	notFound := false
	for _, root := range r.hostFileRoots(sessionID) {
		rootAbs, rel, ok := lexicalHostFileRoot(root, clean)
		if !ok {
			continue
		}
		candidate = true
		handle, err := os.OpenRoot(rootAbs)
		if err != nil {
			if hostFileRootEscape(err) {
				forbidden = true
			} else if errors.Is(err, os.ErrNotExist) {
				notFound = true
			}
			continue
		}
		file, openErr := handle.Open(rel)
		_ = handle.Close()
		if openErr != nil {
			if hostFileRootEscape(openErr) {
				forbidden = true
			} else if errors.Is(openErr, os.ErrNotExist) {
				notFound = true
			}
			continue
		}
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return nil, "file_read_failed", hostFileErrorf("file_read_failed", statErr)
		}
		if !info.Mode().IsRegular() {
			_ = file.Close()
			return nil, "file_read_failed", hostFileErrorf("file_read_failed", errors.New("not a regular file"))
		}
		return file, clean, nil
	}
	switch {
	case !candidate:
		return nil, "file_forbidden", hostFileErrorf("file_forbidden", errors.New("path is outside the allowed workspace roots"))
	case forbidden:
		return nil, "file_forbidden", hostFileErrorf("file_forbidden", errors.New("path escapes the allowed workspace roots through a symlink"))
	case notFound:
		return nil, "file_not_found", hostFileErrorf("file_not_found", os.ErrNotExist)
	default:
		return nil, "file_read_failed", hostFileErrorf("file_read_failed", errors.New("file could not be read"))
	}
}

// statAllowedHostFile applies the same root containment rules as downloads.
// The stat protocol request carries no session id, so only the configured
// workspace roots apply here (a session-cwd-only file is reported as absent).
func (r *Runtime) statAllowedHostFile(rawPath string) (os.FileInfo, error) {
	clean, err := normalizeHostFilePath(rawPath)
	if err != nil {
		return nil, hostFileErrorf("file_forbidden", err)
	}
	candidate := false
	forbidden := false
	for _, root := range r.hostFileRoots("") {
		rootAbs, rel, ok := lexicalHostFileRoot(root, clean)
		if !ok {
			continue
		}
		candidate = true
		handle, err := os.OpenRoot(rootAbs)
		if err != nil {
			if hostFileRootEscape(err) {
				forbidden = true
			}
			continue
		}
		info, statErr := handle.Stat(rel)
		_ = handle.Close()
		if statErr != nil {
			if hostFileRootEscape(statErr) {
				forbidden = true
			}
			continue
		}
		return info, nil
	}
	switch {
	case !candidate:
		return nil, hostFileErrorf("file_forbidden", errors.New("path is outside the allowed workspace roots"))
	case forbidden:
		return nil, hostFileErrorf("file_forbidden", errors.New("path escapes the allowed workspace roots through a symlink"))
	default:
		return nil, hostFileErrorf("file_not_found", os.ErrNotExist)
	}
}

// allowedHostFilePath is the lexical containment check kept for callers/tests
// that only need the normalized path. File access must go through
// openAllowedHostFile/statAllowedHostFile so symlinks are contained by os.Root.
func (r *Runtime) allowedHostFilePath(rawPath, sessionID string) (string, error) {
	clean, err := normalizeHostFilePath(rawPath)
	if err != nil {
		return "", err
	}
	for _, root := range r.hostFileRoots(sessionID) {
		if _, _, ok := lexicalHostFileRoot(root, clean); ok {
			return clean, nil
		}
	}
	return "", errors.New("path is outside the allowed workspace roots")
}

// handleHostFile serves a bounded chunk of a host file. Paths are restricted to
// the connector's configured workspace roots (or the requested session's cwd)
// and resolved through os.Root so a symlink cannot escape those roots.
func (r *Runtime) handleHostFile(ctx context.Context, peer *wsPeer, requestID string, request *waystationv2.HostFileRequest) {
	result := &waystationv2.HostFileResult{}
	if r == nil || peer == nil || request == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-peer.done:
		return
	default:
	}
	file, cleanPath, err := r.openAllowedHostFile(request.GetPath(), request.GetSessionId())
	if err != nil {
		result.ErrorCode = "file_forbidden"
		var hostErr *hostFileError
		if errors.As(err, &hostErr) && hostErr.Code != "" {
			result.ErrorCode = hostErr.Code
		}
		result.ErrorMessage = err.Error()
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		result.ErrorCode, result.ErrorMessage = "file_read_failed", "not a regular file"
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	offset := request.GetOffset()
	if info.Size() < 0 || offset > uint64(info.Size()) {
		result.ErrorCode, result.ErrorMessage = "file_range", "offset is past end of file"
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	limit := int64(request.GetMaxBytes())
	if limit == 0 || limit > maxHostFileChunk {
		limit = maxHostFileChunk
	}
	limit = min(limit, info.Size()-int64(offset))
	if _, err := file.Seek(int64(offset), io.SeekStart); err != nil {
		result.ErrorCode, result.ErrorMessage = "file_read_failed", err.Error()
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	// Grow the result only from bytes actually read; never preallocate from
	// a request field. The reader enforces the upper bound even if the file grows.
	buf, readErr := io.ReadAll(io.LimitReader(file, limit))
	if readErr != nil {
		result.ErrorCode, result.ErrorMessage = "file_read_failed", readErr.Error()
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	result.Data = buf
	result.Offset = offset
	result.Size = uint64(info.Size())
	result.Eof = offset+uint64(len(buf)) >= uint64(info.Size())
	result.Name = filepath.Base(cleanPath)
	if media := mime.TypeByExtension(filepath.Ext(cleanPath)); media != "" {
		result.Mime = media
	} else if len(buf) > 0 {
		result.Mime = http.DetectContentType(buf)
	}
	peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
}

// handleHostFileStat answers a batch of existence/mtime checks for the session
// file list. Paths use the same workspace-root restriction and os.Root
// resolution as downloads.
func (r *Runtime) handleHostFileStat(ctx context.Context, peer *wsPeer, requestID string, request *waystationv2.HostFileStatRequest) {
	result := &waystationv2.HostFileStatResult{}
	if r == nil || peer == nil || request == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-peer.done:
		return
	default:
	}
	for _, raw := range request.GetPaths() {
		entry := &waystationv2.HostFileStatEntry{Path: raw}
		if info, err := r.statAllowedHostFile(raw); err == nil && info.Mode().IsRegular() {
			entry.Exists = true
			entry.Size = uint64(info.Size())
			entry.MtimeUnixMs = info.ModTime().UnixMilli()
		}
		result.Entries = append(result.Entries, entry)
	}
	peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFileStat{HostFileStat: result}})
}
