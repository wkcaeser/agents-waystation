package internal

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"regexp"

	"github.com/fsnotify/fsnotify"
)

// CodexWatcher turns fsnotify events into coalesced "please reconcile"
// signals. It is deliberately not the source of truth: the scanner's stat,
// offset and content fingerprints decide what actually changed.
type CodexWatcher struct {
	home    string
	roots   []string
	label   string
	logger  *slog.Logger
	watcher *fsnotify.Watcher
	mu      sync.Mutex
	watched map[string]struct{}
}

func NewCodexWatcher(codexHome string, logger *slog.Logger) (*CodexWatcher, error) {
	return newHarnessWatcher(codexHome, []string{"sessions", "archived_sessions"}, "codex", logger)
}

func NewClaudeWatcher(claudeHome string, logger *slog.Logger) (*CodexWatcher, error) {
	return newHarnessWatcher(claudeHome, []string{"projects"}, "claude", logger)
}

func NewDSHWatcher(dshHome string, logger *slog.Logger) (*CodexWatcher, error) {
	return newHarnessWatcher(dshHome, []string{"sessions"}, "dsh", logger)
}

func newHarnessWatcher(home string, roots []string, label string, logger *slog.Logger) (*CodexWatcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &CodexWatcher{home: home, roots: roots, label: label, logger: logger, watcher: watcher, watched: map[string]struct{}{}}
	w.refreshRoots()
	return w, nil
}

func (w *CodexWatcher) Run(ctx context.Context, notify chan<- struct{}) {
	defer w.watcher.Close()
	refresh := time.NewTicker(30 * time.Second)
	defer refresh.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			if event.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
					w.addTree(event.Name)
				}
			}
			if w.isWatchEvent(event.Name, event.Op) {
				signalReconcile(notify)
			}
		case err, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			w.logger.Warn(w.label+" file watcher error; periodic reconcile remains active", "error", err)
			signalReconcile(notify)
		case <-refresh.C:
			w.refreshRoots()
		}
	}
}

func (w *CodexWatcher) refreshRoots() {
	home := filepath.Clean(w.home)
	if info, err := os.Stat(home); err == nil && info.IsDir() {
		w.add(home)
	}
	for _, root := range w.roots {
		w.addTree(filepath.Join(home, root))
	}
}

func (w *CodexWatcher) addTree(root string) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return
	}
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry == nil || !entry.IsDir() {
			return nil
		}
		w.add(path)
		return nil
	})
}

func (w *CodexWatcher) add(path string) {
	path = filepath.Clean(path)
	w.mu.Lock()
	_, already := w.watched[path]
	w.mu.Unlock()
	if already {
		return
	}
	if err := w.watcher.Add(path); err != nil {
		w.logger.Warn("could not watch harness directory", "harness", w.label, "path", path, "error", err)
		return
	}
	w.mu.Lock()
	w.watched[path] = struct{}{}
	w.mu.Unlock()
}

// dshSessionWatchPattern recognizes current and future DSH session file names
// (session.v4.jsonl.zstd today, session.vN.jsonl(.zstd) in newer releases).
var dshSessionWatchPattern = regexp.MustCompile(`^session(?:\.v\d+)?\.jsonl(?:\.zstd)?$`)

func isCodexWatchEvent(path string, op fsnotify.Op) bool {
	return isHarnessWatchEvent("codex", path, op)
}

// isHarnessWatchEvent applies harness-aware file filtering. Codex/Claude
// transcripts are JSONL; DSH stores zstd-compressed versioned JSONL
// (session.v4.jsonl.zstd), which must still trigger prompt reconciliation.
func isHarnessWatchEvent(label, path string, op fsnotify.Op) bool {
	if op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename|fsnotify.Chmod) == 0 {
		return false
	}
	name := filepath.Base(path)
	if label == "dsh" {
		if dshSessionWatchPattern.MatchString(strings.ToLower(name)) {
			return true
		}
	} else if strings.EqualFold(filepath.Ext(path), ".jsonl") {
		return true
	}
	// Directory create/remove/rename events are needed so newly created
	// sessions/YYYY/MM/DD trees are watched before their files appear.
	return op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0
}

// isWatchEvent applies this watcher's harness-aware filter.
func (w *CodexWatcher) isWatchEvent(path string, op fsnotify.Op) bool {
	return isHarnessWatchEvent(w.label, path, op)
}

func signalReconcile(notify chan<- struct{}) {
	select {
	case notify <- struct{}{}:
	default:
	}
}
