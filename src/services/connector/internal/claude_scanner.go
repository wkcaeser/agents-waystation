package internal

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ClaudeScanner owns the in-memory Claude session index. It mirrors the Codex
// scanner: cached sessions and offsets come from SQLite, files are tailed from
// durable offsets, and parse failures are isolated per file.
type ClaudeScanner struct {
	cfg     Config
	state   State
	index   *Index
	byID    map[string]*ParsedSession
	byPath  map[string]*ParsedSession
	probeFn claudeProbeFunc
	probe   claudeProbe
	checked bool
}

func NewClaudeScanner(cfg Config, state State, index *Index, probeFn claudeProbeFunc) (*ClaudeScanner, error) {
	scanner := &ClaudeScanner{
		cfg: cfg, state: state, index: index, probeFn: probeFn,
		byID: map[string]*ParsedSession{}, byPath: map[string]*ParsedSession{},
	}
	if index == nil {
		return scanner, nil
	}
	sessions, err := index.LoadSessions()
	if err != nil {
		return nil, err
	}
	root := claudeSessionRoot(cfg.ClaudeHome)
	harnessID := HarnessID(state.DeviceID, "claude", root)
	for _, session := range sessions {
		if !cachedSessionBelongsTo(session, "claude", root) {
			continue
		}
		session.HarnessID = harnessID
		session.HarnessKind = "claude"
		if stable := claudeTranscriptCwd(session.Path); stable != "" && stable != session.Cwd {
			session.Cwd = stable
			if err := index.UpdateSessionCwd(session.SessionID, stable); err != nil {
				return nil, err
			}
		}
		scanner.byID[session.SessionID] = session
		if session.Path != "" {
			scanner.byPath[session.Path] = session
		}
	}
	return scanner, nil
}

func (s *ClaudeScanner) Scan(ctx context.Context) (ScanResult, error) {
	root := claudeSessionRoot(s.cfg.ClaudeHome)
	probe := s.probeFor(ctx)
	catalogJSON, catalogRevision := buildClaudeCatalog(s.cfg, probe)
	capabilities := capabilitySet{
		catalog: catalogRevision != "", control: probe.Control,
		resume: probe.Control, attachments: probe.Control && probe.SupportsAttachments,
		approve: probe.Control && probe.SupportsApproval,
		// Claude passes --model/--effort/--permission-mode per invocation.
		selection: probe.Control,
	}
	harness := &HarnessDescriptor{
		HarnessId: HarnessID(s.state.DeviceID, "claude", root), Kind: "claude", Entry: "claude-cli",
		DisplayName: "Claude Code", Version: probe.Version, Enabled: true,
		SyncPolicy: "on_open", RootHint: root, Capabilities: capabilities.list(),
		CatalogJson: catalogJSON, ConfigRevision: catalogRevision,
	}

	rootExists := false
	keepAllMissing := false
	failedPaths := map[string]struct{}{}
	if info, err := os.Stat(root); err == nil && info.IsDir() {
		rootExists = true
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		keepAllMissing = true
		slog.Warn("Claude sessions root could not be inspected; keeping previous session states", "root", root, "error", err)
	}
	seen := map[string]struct{}{}
	observedByPath := map[string]string{}
	if rootExists {
		projects := filepath.Join(root, "projects")
		walkErr := filepath.WalkDir(projects, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if !errors.Is(walkErr, fs.ErrNotExist) {
					failedPaths[filepath.Clean(path)] = struct{}{}
					slog.Warn("Claude session directory walk failed; keeping previous session states", "path", path, "error", walkErr)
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
			session, changed, err := s.scanFile(ctx, path)
			if err != nil || session == nil {
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					failedPaths[filepath.Clean(path)] = struct{}{}
					slog.Warn("Claude session file could not be read; keeping previous session states", "path", path, "error", err)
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

	if !rootExists && !probe.Available && len(s.byID) == 0 {
		return ScanResult{}, nil
	}

	observed := map[string]struct{}{}
	for _, id := range observedByPath {
		observed[id] = struct{}{}
	}
	if !keepAllMissing {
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
				missing := *session
				missing.SourceState = "missing"
				s.byID[id] = &missing
				if s.index != nil {
					_ = s.index.MarkSessionMissing(id)
				}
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

func (s *ClaudeScanner) probeFor(ctx context.Context) claudeProbe {
	if s.checked {
		return s.probe
	}
	probeFn := s.probeFn
	if probeFn == nil {
		probeFn = probeClaudeCLI
	}
	s.probe = probeFn(ctx, s.cfg)
	s.checked = true
	if s.probe.Error != "" {
		slog.Warn("claude CLI control probe failed; sessions remain read-only", "error", s.probe.Error)
	}
	return s.probe
}

// Probe returns the cached CLI probe. It is used by Runtime to gate create/send.
func (s *ClaudeScanner) Probe() claudeProbe {
	if s == nil {
		return claudeProbe{}
	}
	return s.probe
}

func (s *ClaudeScanner) scanFile(ctx context.Context, path string) (*ParsedSession, bool, error) {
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
	root := claudeSessionRoot(s.cfg.ClaudeHome)
	if hasRecord && existing != nil && fileOffsetValid(path, info, record) {
		if info.Size() == record.Offset && info.ModTime().UnixNano() == record.MTimeNS {
			return existing, false, nil
		}
		updated, changedItems, nextOffset, stats, parseErr := parseClaudeSessionAppend(existing, s.state.DeviceID, root, path, record.Offset, info.ModTime())
		if errors.Is(parseErr, errClaudeSessionIdentityChanged) {
			return s.rebuild(ctx, path, info)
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
			if err := s.index.SaveSessionIncrement(updated, changedItems, record); err != nil {
				return nil, false, err
			}
		}
		return updated, true, nil
	}
	return s.rebuild(ctx, path, info)
}

func (s *ClaudeScanner) rebuild(ctx context.Context, path string, info os.FileInfo) (*ParsedSession, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	root := claudeSessionRoot(s.cfg.ClaudeHome)
	session, nextOffset, stats, err := parseClaudeSessionFile(s.state.DeviceID, root, path)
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

// ScanClaude is the stateless entry point used by tests and small callers.
func ScanClaude(ctx context.Context, cfg Config, state State, index *Index) (ScanResult, error) {
	scanner, err := NewClaudeScanner(cfg, state, index, nil)
	if err != nil {
		return ScanResult{}, err
	}
	return scanner.Scan(ctx)
}
