package internal

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const (
	capabilityHostFile     = "host.file.v1"
	hostFileChunkBytes     = 1 << 20
	hostFileMaxBytes       = 256 << 20
	hostFileRequestTimeout = 25 * time.Second
)

type hostFileChunk struct {
	data    []byte
	offset  uint64
	size    uint64
	eof     bool
	name    string
	mime    string
	errCode string
	errMsg  string
}

type hostFileStatResult struct {
	entries []*waystationv2.HostFileStatEntry
	err     error
}

type hostFileService struct {
	mu          sync.Mutex
	pending     map[string]chan hostFileChunk
	statPending map[string]chan hostFileStatResult
}

func newHostFileService() *hostFileService {
	return &hostFileService{
		pending:     map[string]chan hostFileChunk{},
		statPending: map[string]chan hostFileStatResult{},
	}
}

func (s *hostFileService) resolve(requestID string, chunk hostFileChunk) {
	if s == nil || requestID == "" {
		return
	}
	s.mu.Lock()
	ch := s.pending[requestID]
	delete(s.pending, requestID)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- chunk:
		default:
		}
	}
}

func (s *hostFileService) drop(requestID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.pending, requestID)
	s.mu.Unlock()
}

func (s *Server) handleConnectorHostFile(frame *waystationv2.ConnectorFrame, result *waystationv2.HostFileResult) {
	if s.hostFile == nil || result == nil || frame.GetRequestId() == "" {
		return
	}
	s.hostFile.resolve(frame.GetRequestId(), hostFileChunk{
		data: result.GetData(), offset: result.GetOffset(), size: result.GetSize(),
		eof: result.GetEof(), name: result.GetName(), mime: result.GetMime(),
		errCode: result.GetErrorCode(), errMsg: result.GetErrorMessage(),
	})
}

// handleHostFileDownload proxies a host file through the authenticated
// connector. It serves both the stock DSH route (`/api/file?path=`) and an
// explicit `/api/v1/files` route; callers may pass sessionId/hostId to select a
// host when the user has more than one.
func (s *Server) handleHostFileDownload(w http.ResponseWriter, r *http.Request, user User) {
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if rawPath == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "path is required", false, "")
		return
	}
	if !filepath.IsAbs(rawPath) || strings.IndexByte(rawPath, 0) >= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "path must be absolute", false, "")
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	hostID := strings.TrimSpace(r.URL.Query().Get("hostId"))
	if sessionID != "" {
		sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	}
	hosts, err := s.hostFileCandidates(r.Context(), user.ID, hostID, sessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", err.Error(), false, "")
		return
	}
	var lastErr error
	for _, candidate := range hosts {
		if !containsCapability(s.hubV2.ConnectorCapabilities(candidate), capabilityHostFile) {
			lastErr = errors.New("host does not support file download")
			continue
		}
		first, err := s.requestHostFileChunk(r.Context(), candidate, rawPath, sessionID, 0)
		if err != nil {
			lastErr = err
			continue
		}
		if first.errCode != "" {
			lastErr = errors.New(strings.TrimSpace(first.errMsg))
			if first.errCode == "file_not_found" || first.errCode == "file_forbidden" || first.errCode == "file_range" {
				continue
			}
			break
		}
		name := first.name
		if name == "" {
			name = filepath.Base(rawPath)
		}
		media := first.mime
		if media == "" {
			media = "application/octet-stream"
		}
		// Audit the download without the absolute path (paths can reveal
		// usernames/workspace layout); the basename, host and session identify
		// it inside the owner's audit timeline.
		s.audit(r.Context(), user.ID, auditActionHostFileDownload, "file", "", map[string]any{
			"hostId": candidate, "sessionId": sessionID, "name": name,
		}, r)
		w.Header().Set("Content-Type", media)
		w.Header().Set("Content-Disposition", contentDisposition(name))
		if first.size > 0 && first.size <= hostFileMaxBytes {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", first.size))
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		offset := first.offset
		chunk := first
		written := 0
		for {
			if len(chunk.data) > 0 {
				if _, err := w.Write(chunk.data); err != nil {
					return
				}
				written += len(chunk.data)
				if written > hostFileMaxBytes {
					return
				}
				offset = chunk.offset + uint64(len(chunk.data))
			}
			if chunk.eof || len(chunk.data) == 0 || (chunk.size > 0 && offset >= chunk.size) {
				return
			}
			next, err := s.requestHostFileChunk(r.Context(), candidate, rawPath, sessionID, offset)
			if err != nil || next.errCode != "" {
				return
			}
			chunk = next
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no host is online")
	}
	writeError(w, http.StatusBadGateway, "file_download_failed", lastErr.Error(), true, "")
}

func (s *Server) hostFileCandidates(ctx context.Context, userID, hostID, sessionID string) ([]string, error) {
	if sessionID != "" {
		session, err := s.store.GetSession(ctx, userID, sessionID)
		if err != nil {
			return nil, errors.New("session not found")
		}
		if hostID != "" && hostID != session.HostID {
			return nil, errors.New("session does not belong to the requested host")
		}
		return []string{session.HostID}, nil
	}
	if hostID != "" {
		var owner string
		var revoked *time.Time
		if err := s.store.pool.QueryRow(ctx, `SELECT user_id,revoked_at FROM devices WHERE id=$1`, hostID).Scan(&owner, &revoked); err != nil || owner != userID || revoked != nil {
			return nil, errors.New("host not found")
		}
		return []string{hostID}, nil
	}
	rows, err := s.store.pool.Query(ctx, `SELECT id FROM devices WHERE user_id=$1 AND role IN ('host','both') AND revoked_at IS NULL ORDER BY last_seen_at DESC NULLS LAST`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil && s.hubV2.Connector(id) != nil {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no host is online")
	}
	return out, nil
}

func (s *Server) requestHostFileChunk(ctx context.Context, hostID, path, sessionID string, offset uint64) (hostFileChunk, error) {
	connector := s.hubV2.Connector(hostID)
	if connector == nil {
		return hostFileChunk{}, errors.New("host is offline")
	}
	requestID := uuid.NewString()
	ch := make(chan hostFileChunk, 1)
	s.hostFile.mu.Lock()
	s.hostFile.pending[requestID] = ch
	s.hostFile.mu.Unlock()
	if !connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: requestID,
		Body: &waystationv2.ServerToConnectorFrame_HostFile{HostFile: &waystationv2.HostFileRequest{
			Path: path, SessionId: sessionID, Offset: offset, MaxBytes: hostFileChunkBytes,
		}}}) {
		s.hostFile.drop(requestID)
		return hostFileChunk{}, errors.New("host is offline")
	}
	timer := time.NewTimer(hostFileRequestTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		s.hostFile.drop(requestID)
		return hostFileChunk{}, ctx.Err()
	case chunk := <-ch:
		return chunk, nil
	case <-timer.C:
		s.hostFile.drop(requestID)
		return hostFileChunk{}, errors.New("host file request timed out")
	}
}

func contentDisposition(name string) string {
	value := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if value == "" {
		return "attachment"
	}
	return value
}

func (s *Server) handleConnectorHostFileStat(frame *waystationv2.ConnectorFrame, result *waystationv2.HostFileStatResult) {
	if s.hostFile == nil || result == nil || frame.GetRequestId() == "" {
		return
	}
	s.hostFile.mu.Lock()
	ch := s.hostFile.statPending[frame.GetRequestId()]
	delete(s.hostFile.statPending, frame.GetRequestId())
	s.hostFile.mu.Unlock()
	if ch != nil {
		select {
		case ch <- hostFileStatResult{entries: result.GetEntries()}:
		default:
		}
	}
}

// statHostFiles asks one connector for existence/mtime without transferring
// file bytes. It is best-effort: callers keep unfiltered candidates on failure.
func (s *Server) statHostFiles(ctx context.Context, hostID string, paths []string) (map[string]*waystationv2.HostFileStatEntry, error) {
	if s.hostFile == nil || len(paths) == 0 {
		return nil, errors.New("no paths")
	}
	connector := s.hubV2.Connector(hostID)
	if connector == nil || !containsCapability(s.hubV2.ConnectorCapabilities(hostID), capabilityHostFile) {
		return nil, errors.New("host file stat unavailable")
	}
	requestID := uuid.NewString()
	ch := make(chan hostFileStatResult, 1)
	s.hostFile.mu.Lock()
	s.hostFile.statPending[requestID] = ch
	s.hostFile.mu.Unlock()
	// Always remove the waiter entry on every exit path (response, timeout,
	// cancellation or enqueue failure) so the map cannot leak request ids.
	defer func() {
		s.hostFile.mu.Lock()
		delete(s.hostFile.statPending, requestID)
		s.hostFile.mu.Unlock()
	}()
	if !connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: requestID,
		Body: &waystationv2.ServerToConnectorFrame_HostFileStat{HostFileStat: &waystationv2.HostFileStatRequest{Paths: paths}}}) {
		return nil, errors.New("host is offline")
	}
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-ch:
		if result.err != nil {
			return nil, result.err
		}
		out := make(map[string]*waystationv2.HostFileStatEntry, len(result.entries))
		for _, entry := range result.entries {
			if entry != nil && entry.GetPath() != "" {
				out[entry.GetPath()] = entry
			}
		}
		return out, nil
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}
}

// handlePresentHost answers the stock deliverables card's desktop metadata
// probe. Waystation's remote clients can download and preview files through
// /api/file, but they do not own the Host desktop; reporting an unavailable
// file manager prevents the card from surfacing a misleading "cannot read host
// desktop" error.
func (s *Server) handlePresentHost(w http.ResponseWriter, r *http.Request, user User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":        "Waystation",
		"available":   false,
		"fileManager": nil,
	})
}
