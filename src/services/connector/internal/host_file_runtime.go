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

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const (
	capabilityHostFile = "host.file.v1"
	maxHostFileChunk   = 1 << 20
)

// handleHostFile serves a bounded chunk of a host file. Paths are restricted to
// the connector's configured workspace roots (or the requested session's cwd)
// so a compromised server cannot turn this into an arbitrary file oracle.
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
	path, err := r.allowedHostFilePath(request.GetPath(), request.GetSessionId())
	if err != nil {
		result.ErrorCode, result.ErrorMessage = "file_forbidden", err.Error()
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	file, err := os.Open(path)
	if err != nil {
		result.ErrorCode = "file_not_found"
		if !errors.Is(err, os.ErrNotExist) {
			result.ErrorCode = "file_read_failed"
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
	if offset > uint64(info.Size()) {
		result.ErrorCode, result.ErrorMessage = "file_range", "offset is past end of file"
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	limit := int(request.GetMaxBytes())
	if limit <= 0 || limit > maxHostFileChunk {
		limit = maxHostFileChunk
	}
	remaining := info.Size() - int64(offset)
	if int64(limit) > remaining {
		limit = int(remaining)
	}
	if _, err := file.Seek(int64(offset), io.SeekStart); err != nil {
		result.ErrorCode, result.ErrorMessage = "file_read_failed", err.Error()
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	buf := make([]byte, limit)
	n, readErr := io.ReadFull(file, buf)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		result.ErrorCode, result.ErrorMessage = "file_read_failed", readErr.Error()
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
		return
	}
	buf = buf[:n]
	result.Data = buf
	result.Offset = offset
	result.Size = uint64(info.Size())
	result.Eof = offset+uint64(n) >= uint64(info.Size())
	result.Name = filepath.Base(path)
	if media := mime.TypeByExtension(filepath.Ext(path)); media != "" {
		result.Mime = media
	} else if len(buf) > 0 {
		result.Mime = http.DetectContentType(buf)
	}
	peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFile{HostFile: result}})
}

func (r *Runtime) allowedHostFilePath(rawPath, sessionID string) (string, error) {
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
	candidates := append([]string(nil), r.cfg.WorkspaceRoots...)
	if sessionID != "" {
		if session := r.scan.ByID[sessionID]; session != nil && strings.TrimSpace(session.Cwd) != "" {
			candidates = append(candidates, session.Cwd)
		}
	}
	for _, root := range candidates {
		if strings.TrimSpace(root) == "" {
			continue
		}
		rootAbs, err := filepath.Abs(filepath.Clean(root))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(rootAbs, clean)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return clean, nil
		}
	}
	return "", errors.New("path is outside the allowed workspace roots")
}

// handleHostFileStat answers a batch of existence/mtime checks for the session
// file list. Paths use the same workspace-root restriction as downloads.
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
		path, err := r.allowedHostFilePath(raw, "")
		if err == nil {
			if info, statErr := os.Stat(path); statErr == nil && info.Mode().IsRegular() {
				entry.Exists = true
				entry.Size = uint64(info.Size())
				entry.MtimeUnixMs = info.ModTime().UnixMilli()
			}
		}
		result.Entries = append(result.Entries, entry)
	}
	peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostFileStat{HostFileStat: result}})
}
