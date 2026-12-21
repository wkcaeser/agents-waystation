package internal

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const dshSupportedSessionVersion = 4

// dshSessionFilePattern matches DSH session files across format versions:
// session.v4.jsonl.zstd today, and future session.vN.jsonl or .jsonl.zstd.
var dshSessionFilePattern = regexp.MustCompile(`^session\.v(\d+)\.jsonl(\.zstd)?$`)

// classifyDSHSessionFile reports whether a filename is a DSH session file and
// whether this Connector build can parse it. Known-but-unsupported versions are
// reported instead of being silently ignored and treated as a missing session.
func classifyDSHSessionFile(name string) (version int, supported, known bool) {
	match := dshSessionFilePattern.FindStringSubmatch(name)
	if match == nil {
		return 0, false, false
	}
	parsed, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, false, false
	}
	return parsed, parsed == dshSupportedSessionVersion && match[2] == ".zstd", true
}

// DSHScanner owns the in-memory DSH session index. DSH v4 files are
// zstd-compressed JSONL and may be rewritten wholesale, so v1 decompresses the
// whole file and uses the durable seq watermark (stored in file_offsets.offset)
// plus session_items to emit only new/changed items.
//
// Delegated subagent sessions (origin="subagent" or delegationDepth>0) are
// parsed for the local cache but never reported. Ordinary blank drafts are
// reported with dshBlankSourceState so the Server can hide both a new draft and
// a draft imported by an older Connector, without changing its identity.
type DSHScanner struct {
	cfg    Config
	state  State
	index  *Index
	byID   map[string]*ParsedSession
	byPath map[string]*ParsedSession
	// hidden holds delegated subagent sessions. They stay in byID/byPath so
	// incremental parsing and restart cache reuse keep working, but they are
	// never exposed through ScanResult. classified records sessions whose
	// header already came from this build's parser; cached rows written by an
	// older Connector are re-read once so stale subagent rows cannot leak.
	hidden     map[string]struct{}
	classified map[string]struct{}
	probeFn    dshProbeFunc
	probe      dshProbe
	checked    bool
	// bridgeProbe is the optional Desktop Bridge capability hook. It is nil
	// unless the user explicitly configured a bridge, so the default DSH
	// headless scanner behavior is unchanged.
	bridgeProbe func(context.Context) dshBridgeCapabilities
	// webAttachments advertises image prompts when the DSH Web controller is
	// configured; the headless CLI path does not accept inline images.
	webAttachments bool
	// unsupported records known DSH session files this build cannot parse
	// (for example a future session.v5.jsonl.zstd), keyed by version label.
	unsupported     map[string]string
	unsupportedLogs map[string]struct{}
}

func NewDSHScanner(cfg Config, state State, index *Index, probeFn dshProbeFunc, bridgeProbe ...func(context.Context) dshBridgeCapabilities) (*DSHScanner, error) {
	scanner := &DSHScanner{
		cfg: cfg, state: state, index: index, probeFn: probeFn,
		byID: map[string]*ParsedSession{}, byPath: map[string]*ParsedSession{},
		hidden: map[string]struct{}{}, classified: map[string]struct{}{},
		unsupported: map[string]string{}, unsupportedLogs: map[string]struct{}{},
	}
	if len(bridgeProbe) > 0 {
		scanner.bridgeProbe = bridgeProbe[0]
	}
	if index == nil {
		return scanner, nil
	}
	sessions, err := index.LoadSessions()
	if err != nil {
		return nil, err
	}
	root := dshSessionRoot(cfg.DSHHome)
	harnessID := HarnessID(state.DeviceID, "dsh", root)
	for _, session := range sessions {
		if !cachedSessionBelongsTo(session, "dsh", root) {
			continue
		}
		session.HarnessID = harnessID
		session.HarnessKind = "dsh"
		scanner.byID[session.SessionID] = session
		if session.Path != "" {
			scanner.byPath[session.Path] = session
		}
		if session.SourceState == dshSubagentSourceState {
			scanner.hidden[session.SessionID] = struct{}{}
		}
		if session.SourceState == dshSubagentSourceState || session.SourceState == dshBlankSourceState {
			scanner.classified[session.SessionID] = struct{}{}
		}
	}
	return scanner, nil
}

// SetWebAttachments enables DSH Web inline-image prompts for this scanner.
func (s *DSHScanner) SetWebAttachments(enabled bool) { s.webAttachments = enabled }

func (s *DSHScanner) Scan(ctx context.Context) (ScanResult, error) {
	root := dshSessionRoot(s.cfg.DSHHome)
	probe := s.probeFor(ctx)
	probe.WebAttachments = s.webAttachments
	bridge := dshBridgeCapabilities{}
	if s.bridgeProbe != nil {
		bridge = s.bridgeProbe(ctx)
	}
	catalogJSON, catalogRevision := buildDSHCatalog(s.cfg, probe, bridge)
	control := probe.Control || bridge.Send
	resume := probe.Control && probe.SupportsSessionID
	if bridge.Configured {
		// The explicit bridge owns DSH prompts. Do not advertise headless
		// control that the connector would refuse to use.
		control = bridge.Send
		resume = bridge.Send
	}
	capabilities := capabilitySet{
		catalog: catalogRevision != "", control: control, resume: resume,
		steer: control && !bridge.Configured,
		// A 2.0 Desktop Bridge can stop a turn through interruptSession; do not
		// advertise interrupt only when the configured Bridge cannot.
		interruptDisabled: bridge.Configured && !bridge.Interrupt,
		// Only a probed Bridge attachment capability may advertise this. A
		// text-only bridge must never make the UI offer an image send.
		attachments: (bridge.Configured && bridge.Send && bridge.Attachments) || s.webAttachments,
	}
	harness := &HarnessDescriptor{
		HarnessId: HarnessID(s.state.DeviceID, "dsh", root), Kind: "dsh", Entry: "dsh-cli",
		DisplayName: "DeepSeek Harness", Version: probe.Version, Enabled: true,
		SyncPolicy: "on_open", RootHint: root, Capabilities: capabilities.list(),
		CatalogJson: catalogJSON, ConfigRevision: catalogRevision,
	}
	rootExists := false
	keepAllMissing := false
	failedPaths := map[string]struct{}{}
	uncertainDirs := map[string]struct{}{}
	if info, err := os.Stat(root); err == nil && info.IsDir() {
		rootExists = true
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		keepAllMissing = true
		slog.Warn("DSH sessions root could not be inspected; keeping previous session states", "root", root, "error", err)
	}
	seen := map[string]struct{}{}
	observedByPath := map[string]string{}
	if rootExists {
		sessionsRoot := filepath.Join(root, "sessions")
		walkErr := filepath.WalkDir(sessionsRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if !errors.Is(walkErr, fs.ErrNotExist) {
					failedPaths[filepath.Clean(path)] = struct{}{}
					slog.Warn("DSH session directory walk failed; keeping previous session states", "path", path, "error", walkErr)
				}
				return nil
			}
			if entry == nil {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			version, supported, known := classifyDSHSessionFile(entry.Name())
			if !known {
				return nil
			}
			if !supported {
				// A future-format file in this session directory may be the
				// upgraded form of a cached v4 session; keep only sessions in
				// this directory from being marked missing.
				uncertainDirs[filepath.Dir(filepath.Clean(path))] = struct{}{}
				s.noteUnsupportedDSHFile(path, version)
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
					slog.Warn("DSH session file could not be read; keeping previous session states", "path", path, "error", err)
				}
				return nil
			}
			delete(observedByPath, path)
			if s.isHidden(session.SessionID) {
				// Subagent sessions stay in the local index (and keep their
				// incremental seq watermark) but are never part of the
				// Connector's reported session list.
				seen[session.SessionID] = struct{}{}
				return nil
			}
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
	// Only mark unseen sessions missing when the scan actually completed. A
	// transient permission/I/O failure or an unsupported future DSH file
	// version must keep the previous state instead of fabricating missing rows.
	if !keepAllMissing {
		for id, session := range s.byID {
			if _, ok := seen[id]; ok {
				continue
			}
			if s.isHidden(id) {
				// Keep the subagent marker instead of exposing a "missing" row.
				continue
			}
			if session.SourceState == dshBlankSourceState {
				// A deleted draft must not reappear as a missing conversation.
				continue
			}
			if _, ok := observed[id]; ok {
				continue
			}
			if failedPathCovers(failedPaths, session.Path) {
				continue
			}
			if _, uncertain := uncertainDirs[filepath.Dir(filepath.Clean(session.Path))]; uncertain {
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
		if s.isHidden(id) {
			continue
		}
		result.ByID[id] = session
		result.Sessions = append(result.Sessions, session)
	}
	sort.Slice(result.Sessions, func(i, j int) bool { return result.Sessions[i].UpdatedAtMS > result.Sessions[j].UpdatedAtMS })
	return result, nil
}

// noteUnsupportedDSHFile records one known-but-unsupported DSH session file
// (for example a future v5 format) and logs it once per version so operators
// see why sessions are not appearing.
func (s *DSHScanner) noteUnsupportedDSHFile(path string, version int) {
	if s.unsupported == nil {
		s.unsupported = map[string]string{}
	}
	if s.unsupportedLogs == nil {
		s.unsupportedLogs = map[string]struct{}{}
	}
	label := "v" + strconv.Itoa(version)
	if _, exists := s.unsupported[label]; !exists {
		s.unsupported[label] = path
	}
	if _, logged := s.unsupportedLogs[label]; logged {
		return
	}
	s.unsupportedLogs[label] = struct{}{}
	slog.Warn("unsupported DSH session format; upgrade the Connector to read it",
		"version", label, "path", path, "supportedVersion", dshSupportedSessionVersion)
}

// UnsupportedFiles returns the known-but-unparseable DSH session files seen by
// the last scan, keyed by detected version label.
func (s *DSHScanner) UnsupportedFiles() map[string]string {
	out := make(map[string]string, len(s.unsupported))
	for key, value := range s.unsupported {
		out[key] = value
	}
	return out
}

func (s *DSHScanner) probeFor(ctx context.Context) dshProbe {
	if s.checked {
		return s.probe
	}
	probeFn := s.probeFn
	if probeFn == nil {
		probeFn = probeDSHCLI
	}
	s.probe = probeFn(ctx, s.cfg)
	s.checked = true
	if s.probe.Error != "" {
		slog.Warn("dsh CLI control probe failed; sessions remain read-only", "error", s.probe.Error)
	}
	return s.probe
}

func (s *DSHScanner) Probe() dshProbe {
	if s == nil {
		return dshProbe{}
	}
	return s.probe
}

func (s *DSHScanner) scanFile(ctx context.Context, path string) (*ParsedSession, bool, error) {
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
	if hasRecord && existing != nil && info.Size() == record.Size && info.ModTime().UnixNano() == record.MTimeNS &&
		s.isClassified(existing.SessionID) {
		return existing, false, nil
	}
	parsed, err := parseDSHFile(path)
	if err != nil {
		return nil, false, err
	}
	subagent := dshHeaderIsSubagent(parsed.header)
	blank := parsed.isBlank()
	root := dshSessionRoot(s.cfg.DSHHome)
	lastSeq := int64(-1)
	if hasRecord {
		lastSeq = record.Offset - 1
	}
	full := existing == nil || !s.isClassified(existing.SessionID) ||
		parsed.header.ID != existing.NativeSessionID || parsed.maxSeq < lastSeq
	if full {
		state := newDSHParseState(s.state.DeviceID, root, path, parsed.header, info.ModTime())
		for _, event := range parsed.events {
			state.consumeEvent(event, true)
		}
		state.malformed = parsed.malformed
		state.subagent = subagent
		state.blank = blank
		updated, buildErr := state.build()
		if buildErr != nil {
			return nil, false, buildErr
		}
		updated.UpdatedAtMS = info.ModTime().UnixMilli()
		adjustDSHRevisions(updated, existing)
		newRecord := dshFileOffsetRecord(path, updated, info, parsed)
		if s.index != nil {
			if err := s.index.SaveSessionSnapshot(updated, newRecord); err != nil {
				return nil, false, err
			}
		}
		s.updatePathMaps(updated)
		s.setClassification(updated, subagent)
		return updated, true, nil
	}

	state := dshParseStateFromSession(existing, info.ModTime())
	state.deviceID = s.state.DeviceID
	state.dshHome = root
	state.path = path
	state.nativeID = existing.NativeSessionID
	state.lastSeq = lastSeq
	for _, event := range parsed.events {
		includeItems := true
		if event.hasSeq && event.seq <= lastSeq {
			includeItems = false
		}
		state.consumeEvent(event, includeItems)
	}
	state.malformed = parsed.malformed
	// The header in the file is authoritative even if an older cached item was
	// produced before delegated sessions were classified.
	state.subagent = subagent
	state.blank = blank
	updated, err := state.build()
	if err != nil {
		return nil, false, err
	}
	updated.UpdatedAtMS = info.ModTime().UnixMilli()
	changedItems := state.changedItems()
	newRecord := dshFileOffsetRecord(path, updated, info, parsed)
	if s.index != nil {
		if err := s.index.SaveSessionIncrement(updated, changedItems, newRecord); err != nil {
			return nil, false, err
		}
	}
	s.updatePathMaps(updated)
	s.setClassification(updated, subagent)
	return updated, true, nil
}

// RefreshSession re-reads one cached DSH session file and returns its latest
// snapshot. Callers serialize with scanner scans (the Runtime holds scanMu).
func (s *DSHScanner) RefreshSession(ctx context.Context, session *ParsedSession) *ParsedSession {
	if s == nil || session == nil || strings.TrimSpace(session.Path) == "" {
		return nil
	}
	updated, _, err := s.scanFile(ctx, session.Path)
	if err != nil || updated == nil {
		return nil
	}
	return updated
}

func (s *DSHScanner) updatePathMaps(session *ParsedSession) {
	if old := s.byPath[session.Path]; old != nil && old.SessionID != session.SessionID {
		delete(s.byPath, session.Path)
	}
	for oldPath, oldSession := range s.byPath {
		if oldSession.SessionID == session.SessionID && oldPath != session.Path {
			delete(s.byPath, oldPath)
		}
	}
	s.byID[session.SessionID] = session
	s.byPath[session.Path] = session
}

func (s *DSHScanner) isHidden(sessionID string) bool {
	_, hidden := s.hidden[sessionID]
	return hidden
}

func (s *DSHScanner) isClassified(sessionID string) bool {
	_, classified := s.classified[sessionID]
	return classified
}

func (s *DSHScanner) setClassification(session *ParsedSession, subagent bool) {
	if subagent {
		s.hidden[session.SessionID] = struct{}{}
	} else {
		delete(s.hidden, session.SessionID)
	}
	s.classified[session.SessionID] = struct{}{}
}

func dshFileOffsetRecord(path string, session *ParsedSession, info os.FileInfo, parsed dshFile) FileOffsetRecord {
	return FileOffsetRecord{
		Path: path, SessionID: session.SessionID, FileIdentity: fileIdentity(info),
		Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), Offset: parsed.maxSeq + 1,
		LineCount: parsed.lines, UpdatedAtMS: nowMS(),
	}
}

func adjustDSHRevisions(updated, existing *ParsedSession) {
	if existing == nil {
		return
	}
	byID := make(map[string]ParsedItem, len(existing.Items))
	for _, item := range existing.Items {
		byID[item.ItemID] = item
	}
	for index := range updated.Items {
		old, ok := byID[updated.Items[index].ItemID]
		if !ok {
			continue
		}
		if old.ContentHash == updated.Items[index].ContentHash {
			// Keep the old revision, but never the old ordinal: a full rebuild
			// can insert new items (turn boundaries, generated messages) ahead
			// of unchanged ones, and reverting their ordinal would sort those
			// boundaries after the events they delimit.
			updated.Items[index].Revision = old.Revision
			continue
		}
		if updated.Items[index].Revision <= old.Revision {
			updated.Items[index].Revision = old.Revision + 1
		}
	}
}

// ScanDSH is the stateless entry point used by tests and small callers.
func ScanDSH(ctx context.Context, cfg Config, state State, index *Index) (ScanResult, error) {
	scanner, err := NewDSHScanner(cfg, state, index, nil)
	if err != nil {
		return ScanResult{}, err
	}
	return scanner.Scan(ctx)
}
