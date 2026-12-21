package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	codexPrefixHashBytes = 4 * 1024
	codexTailHashBytes   = 512
	// Keep the catalog fresh on the default 30s reconcile without probing on
	// every session file event. Count from the start, not the end, of the probe.
	codexCatalogMaxAge  = 25 * time.Second
	codexCatalogTimeout = 5 * time.Second
)

type ScanResult struct {
	Harnesses []*HarnessDescriptor
	// Harness is kept for single-Harness callers and older tests. New code
	// must use Harnesses.
	Harness  *HarnessDescriptor
	Sessions []*ParsedSession
	ByID     map[string]*ParsedSession
}

func mergeScanResults(results ...ScanResult) ScanResult {
	merged := ScanResult{ByID: map[string]*ParsedSession{}}
	harnessSeen := map[string]struct{}{}
	sessionSeen := map[string]struct{}{}
	for _, result := range results {
		for _, harness := range result.Harnesses {
			if harness == nil || harness.GetHarnessId() == "" {
				continue
			}
			if _, ok := harnessSeen[harness.GetHarnessId()]; ok {
				continue
			}
			harnessSeen[harness.GetHarnessId()] = struct{}{}
			merged.Harnesses = append(merged.Harnesses, harness)
		}
		if result.Harness != nil {
			if _, ok := harnessSeen[result.Harness.GetHarnessId()]; !ok {
				harnessSeen[result.Harness.GetHarnessId()] = struct{}{}
				merged.Harnesses = append(merged.Harnesses, result.Harness)
			}
		}
		for _, session := range result.Sessions {
			if session == nil {
				continue
			}
			if _, ok := sessionSeen[session.SessionID]; ok {
				continue
			}
			sessionSeen[session.SessionID] = struct{}{}
			merged.Sessions = append(merged.Sessions, session)
			merged.ByID[session.SessionID] = session
		}
	}
	if len(merged.Harnesses) > 0 {
		merged.Harness = merged.Harnesses[0]
	}
	sort.Slice(merged.Sessions, func(i, j int) bool { return merged.Sessions[i].UpdatedAtMS > merged.Sessions[j].UpdatedAtMS })
	return merged
}

func harnessByKind(scan ScanResult, kind string) *HarnessDescriptor {
	for _, harness := range scan.Harnesses {
		if harness.GetKind() == kind {
			return harness
		}
	}
	if scan.Harness != nil && scan.Harness.GetKind() == kind {
		return scan.Harness
	}
	return nil
}

func pathWithinRoot(root, candidate string) bool {
	if strings.TrimSpace(candidate) == "" {
		return false
	}
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// catalogFor refreshes the Codex catalog on reconcile. A failed refresh keeps
// the last usable catalog and is subject to the same retry interval.
func (s *CodexScanner) catalogFor(ctx context.Context) (string, string, bool) {
	if (s.catalogRefreshAt.IsZero() || time.Since(s.catalogRefreshAt) >= codexCatalogMaxAge) && ctx.Err() == nil {
		s.catalogRefreshAt = time.Now()
		probeCtx, cancel := context.WithTimeout(ctx, codexCatalogTimeout)
		defer cancel()
		version := s.version
		cmd := exec.CommandContext(probeCtx, "codex", "--version")
		cmd.Env = codexEnv(s.cfg.CodexHome)
		if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			version = strings.TrimSpace(string(out))
		}
		catalogJSON, revision, approve, err := buildCodexCatalog(probeCtx, s.cfg, version)
		if err != nil {
			slog.Warn("codex catalog refresh failed", "error", err, "has_previous_catalog", s.catalogRevision != "")
		} else {
			s.version, s.catalogJSON, s.catalogRevision, s.catalogApprove = version, catalogJSON, revision, approve
		}
	}
	return s.catalogJSON, s.catalogRevision, s.catalogApprove
}

// CodexScanner owns the in-memory session index for a Connector process. It
// loads cached sessions from SQLite once and then tails each file from its
// durable offset. A scan is safe to call repeatedly; callers only need to keep
// one scanner per process.
type CodexScanner struct {
	cfg               Config
	state             State
	index             *Index
	byID              map[string]*ParsedSession
	byPath            map[string]*ParsedSession
	version           string
	catalogRefreshAt  time.Time
	catalogJSON       string
	catalogRevision   string
	catalogApprove    bool
	controlBackfilled map[string]struct{}
}

func NewCodexScanner(cfg Config, state State, index *Index) (*CodexScanner, error) {
	scanner := &CodexScanner{
		cfg: cfg, state: state, index: index,
		byID: map[string]*ParsedSession{}, byPath: map[string]*ParsedSession{},
		version: "unknown", catalogJSON: "{}",
		controlBackfilled: map[string]struct{}{},
	}
	if index == nil {
		return scanner, nil
	}
	sessions, err := index.LoadSessions()
	if err != nil {
		return nil, err
	}
	root, err := filepath.Abs(cfg.CodexHome)
	if err != nil {
		return nil, err
	}
	harnessID := HarnessID(state.DeviceID, "codex", root)
	for _, session := range sessions {
		if !cachedSessionBelongsTo(session, "codex", root) {
			continue
		}
		session.HarnessID = harnessID
		session.HarnessKind = "codex"
		scanner.byID[session.SessionID] = session
		if session.Path != "" {
			scanner.byPath[session.Path] = session
		}
	}
	return scanner, nil
}

func (s *CodexScanner) Scan(ctx context.Context) (ScanResult, error) {
	root, err := filepath.Abs(s.cfg.CodexHome)
	if err != nil {
		return ScanResult{}, err
	}
	harnessID := HarnessID(s.state.DeviceID, "codex", root)
	catalogJSON, catalogRevision, approve := s.catalogFor(ctx)
	capabilities := capabilitySet{
		catalog:     catalogRevision != "",
		control:     true,
		approve:     approve,
		attachments: true,
		// desktop_host comes from the Host context, never from the Harness
		// name; a Linux server Connector must not claim it.
		desktopHost: strings.TrimSpace(s.cfg.HostKind) == "desktop",
		// Resume shares the app-server control path; do not advertise it when
		// that probe failed, so a read-only Codex is not mislabeled.
		resume: approve,
		// Steering is the app-server turn/steer path.
		steer: approve,
		// Model/reasoning/permission are passed to turn/start (app-server) or
		// the exec invocation, so selection.update is implemented.
		selection: true,
	}
	harness := &HarnessDescriptor{
		HarnessId: harnessID, Kind: "codex", Entry: "codex-cli", DisplayName: "Codex CLI", Version: s.version,
		Enabled: true, SyncPolicy: "on_open", RootHint: root,
		Capabilities: capabilities.list(),
		CatalogJson:  catalogJSON, ConfigRevision: catalogRevision,
	}
	seen := map[string]struct{}{}
	observedByPath := map[string]string{}
	failedPaths := map[string]struct{}{}
	roots := []string{filepath.Join(root, "sessions"), filepath.Join(root, "archived_sessions")}
	for _, sessionRoot := range roots {
		walkErr := filepath.WalkDir(sessionRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if !errors.Is(walkErr, fs.ErrNotExist) {
					failedPaths[filepath.Clean(path)] = struct{}{}
					slog.Warn("Codex session directory walk failed; keeping previous session states", "path", path, "error", walkErr)
				}
				return nil
			}
			if entry == nil {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
				return nil
			}
			if s.index != nil {
				if record, ok, err := s.index.FileOffset(path); err == nil && ok {
					if _, alreadySeen := seen[record.SessionID]; alreadySeen {
						return nil
					}
					observedByPath[path] = record.SessionID
				}
			}
			session, changed, err := s.scanFile(ctx, root, path)
			if err != nil || session == nil {
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					failedPaths[filepath.Clean(path)] = struct{}{}
					slog.Warn("Codex session file could not be read; keeping previous session states", "path", path, "error", err)
				}
				return nil
			}
			delete(observedByPath, path)
			if _, ok := seen[session.SessionID]; ok {
				return nil
			}
			seen[session.SessionID] = struct{}{}
			if changed {
				s.byID[session.SessionID] = session
				s.byPath[session.Path] = session
			}
			return nil
		})
		if errors.Is(walkErr, context.Canceled) || errors.Is(walkErr, context.DeadlineExceeded) {
			return ScanResult{}, walkErr
		}
	}
	s.discoverCodexDBThreads(ctx, root, harnessID, seen)
	if metas := loadAllCodexDBMeta(root); len(metas) > 0 {
		for sessionID, session := range s.byID {
			if session == nil {
				continue
			}
			meta, ok := metas[session.NativeSessionID]
			if !ok {
				continue
			}
			title := applyCodexMetadataTitle(session.Title, meta)
			if title == session.Title {
				continue
			}
			updated := *session
			updated.Title = title
			s.byID[sessionID] = &updated
			if updated.Path != "" {
				s.byPath[updated.Path] = &updated
			}
		}
	}
	observed := map[string]struct{}{}
	for _, id := range observedByPath {
		observed[id] = struct{}{}
	}
	for id, session := range s.byID {
		if _, ok := seen[id]; ok {
			continue
		}
		if _, ok := observed[id]; ok {
			continue
		}
		if failedPathCovers(failedPaths, session.Path) {
			continue
		}
		if session.SourceState != "missing" {
			// Publish a copy so an in-flight metadata or timeline send that
			// still references the previous ScanResult never observes mutation.
			missing := *session
			missing.SourceState = "missing"
			s.byID[id] = &missing
			if s.index != nil {
				_ = s.index.MarkSessionMissing(id)
			}
		}
	}
	result := ScanResult{Harness: harness, Harnesses: []*HarnessDescriptor{harness}, ByID: make(map[string]*ParsedSession, len(s.byID))}
	for id, session := range s.byID {
		result.ByID[id] = session
		result.Sessions = append(result.Sessions, session)
	}
	sort.Slice(result.Sessions, func(i, j int) bool { return result.Sessions[i].UpdatedAtMS > result.Sessions[j].UpdatedAtMS })
	return result, nil
}

// failedPathCovers reports whether one cached session path is under a path
// whose walk/read failed. Missing-session detection can still proceed for every
// other session instead of being frozen by one unreadable entry.
func failedPathCovers(failedPaths map[string]struct{}, sessionPath string) bool {
	if len(failedPaths) == 0 || strings.TrimSpace(sessionPath) == "" {
		return false
	}
	clean := filepath.Clean(sessionPath)
	for failed := range failedPaths {
		failed = filepath.Clean(failed)
		if clean == failed || strings.HasPrefix(clean, failed+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// scanFile returns the current session and whether this pass changed it. A
// false changed value still means the cached session is valid (for example an
// unchanged file with a persisted offset).
func (s *CodexScanner) scanFile(ctx context.Context, codexHome, path string) (*ParsedSession, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	var record FileOffsetRecord
	var hasRecord bool
	if s.index != nil {
		record, hasRecord, err = s.index.FileOffset(path)
		if err != nil {
			return nil, false, err
		}
	}
	var existing *ParsedSession
	if hasRecord {
		existing = s.byID[record.SessionID]
	}
	if existing == nil {
		existing = s.byPath[path]
	}
	if hasRecord && existing != nil && fileOffsetValid(path, info, record) {
		if info.Size() == record.Offset && info.ModTime().UnixNano() == record.MTimeNS {
			if existing.PermissionMode == "" {
				if _, attempted := s.controlBackfilled[existing.SessionID]; !attempted {
					s.controlBackfilled[existing.SessionID] = struct{}{}
					return s.rebuild(ctx, codexHome, path, info)
				}
			}
			return existing, false, nil
		}
		updated, newItems, nextOffset, stats, parseErr := parseCodexSessionAppend(existing, s.state.DeviceID, codexHome, path, record.Offset, info.ModTime())
		if errors.Is(parseErr, errCodexSessionIdentityChanged) {
			return s.rebuild(ctx, codexHome, path, info)
		}
		if parseErr != nil {
			return nil, false, parseErr
		}
		if nextOffset == record.Offset {
			return existing, false, nil
		}
		prefixHash, tailHash, hashErr := fingerprintFile(path, nextOffset)
		if hashErr != nil {
			return nil, false, hashErr
		}
		record.SessionID = updated.SessionID
		record.FileIdentity = fileIdentity(info)
		record.Size = info.Size()
		record.MTimeNS = info.ModTime().UnixNano()
		record.Offset = nextOffset
		record.LineCount += stats.Lines
		record.PrefixHash = prefixHash
		record.TailHash = tailHash
		record.UpdatedAtMS = nowMS()
		if s.index != nil {
			if err := s.index.SaveSessionIncrement(updated, newItems, record); err != nil {
				return nil, false, err
			}
		}
		return updated, true, nil
	}
	return s.rebuild(ctx, codexHome, path, info)
}

func (s *CodexScanner) rebuild(ctx context.Context, codexHome, path string, info os.FileInfo) (*ParsedSession, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	session, nextOffset, stats, err := parseCodexSessionFile(s.state.DeviceID, codexHome, path)
	if err != nil {
		return nil, false, err
	}
	prefixHash, tailHash, err := fingerprintFile(path, nextOffset)
	if err != nil {
		return nil, false, err
	}
	record := FileOffsetRecord{
		Path: path, SessionID: session.SessionID, FileIdentity: fileIdentity(info),
		Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), Offset: nextOffset, LineCount: stats.Lines,
		PrefixHash: prefixHash, TailHash: tailHash, UpdatedAtMS: nowMS(),
	}
	if s.index != nil {
		if err := s.index.SaveSessionSnapshot(session, record); err != nil {
			return nil, false, err
		}
	}
	if old := s.byPath[path]; old != nil && old.SessionID != session.SessionID {
		delete(s.byPath, path)
	}
	for oldPath, oldSession := range s.byPath {
		if oldSession.SessionID == session.SessionID && oldPath != path {
			delete(s.byPath, oldPath)
		}
	}
	s.byID[session.SessionID] = session
	s.byPath[path] = session
	return session, true, nil
}

func cachedSessionBelongsTo(session *ParsedSession, kind, root string) bool {
	if session == nil {
		return false
	}
	if session.HarnessKind == kind {
		return session.Path == "" || pathWithinRoot(root, session.Path)
	}
	// Indexes written before multi-Harness support have an empty kind. Only
	// claim those when their path is under this Harness root.
	return session.HarnessKind == "" && kind == "codex" && pathWithinRoot(root, session.Path)
}

func fileOffsetValid(path string, info os.FileInfo, record FileOffsetRecord) bool {
	if record.SessionID == "" || record.Offset < 0 || info.Size() < record.Offset {
		return false
	}
	if identity := fileIdentity(info); identity != "" && record.FileIdentity != "" && identity != record.FileIdentity {
		return false
	}
	if info.Size() == record.Size && info.ModTime().UnixNano() == record.MTimeNS && record.PrefixHash != "" {
		return true
	}
	prefixHash, tailHash, err := fingerprintFile(path, record.Offset)
	if err != nil {
		return false
	}
	if record.PrefixHash == "" || prefixHash != record.PrefixHash {
		return false
	}
	return record.TailHash == tailHash
}

func fingerprintFile(path string, offset int64) (prefixHash, tailHash string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	prefixEnd := offset
	if prefixEnd > codexPrefixHashBytes {
		prefixEnd = codexPrefixHashBytes
	}
	prefixHash, err = hashRange(file, 0, prefixEnd)
	if err != nil {
		return "", "", err
	}
	tailStart := offset - codexTailHashBytes
	if tailStart < 0 {
		tailStart = 0
	}
	tailHash, err = hashRange(file, tailStart, offset)
	if err != nil {
		return "", "", err
	}
	return prefixHash, tailHash, nil
}

func hashRange(file *os.File, start, end int64) (string, error) {
	if end < start {
		return "", errors.New("invalid hash range")
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.CopyN(hash, file, end-start); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// ScanCodex is the stateless entry point used by small callers and tests. The
// runtime keeps a CodexScanner so offsets and in-memory sessions survive
// repeated scans.
func ScanCodex(ctx context.Context, cfg Config, state State, index *Index) (ScanResult, error) {
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		return ScanResult{}, err
	}
	return scanner.Scan(ctx)
}

func codexHomeExists(root string) bool {
	_, err := os.Stat(root)
	return err == nil
}
