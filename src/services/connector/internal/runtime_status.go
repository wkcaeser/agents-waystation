package internal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Runtime-owned status.json: the connector process is the only writer. The
// file is replaced atomically with mode 0600, and read by `connector status`
// and `connector doctor`.
func formatStatusTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339)
}

// updateStatus applies one mutation to the cached status and writes it
// atomically only when the serialized content changed.
func (r *Runtime) updateStatus(update func(*statusFile)) {
	if r == nil || update == nil || strings.TrimSpace(r.cfg.StateDir) == "" {
		return
	}
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	if !r.statusLoaded {
		if existing, ok := readStatusFile(r.cfg.StateDir); ok {
			r.statusCache = existing
		}
		r.statusLoaded = true
	}
	status := r.statusCache
	status.Version = ConnectorVersion
	if r.state.DeviceID != "" {
		status.DeviceID = r.state.DeviceID
	}
	if strings.TrimSpace(r.cfg.ServerURL) != "" {
		status.ServerURL = r.cfg.ServerURL
	}
	if strings.TrimSpace(r.cfg.HostKind) != "" {
		status.HostKind = r.cfg.HostKind
	}
	update(&status)
	r.statusCache = status
	encoded, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return
	}
	content := string(encoded)
	if content == r.statusLast {
		return
	}
	if err := writeStatusFileAtomically(r.cfg.StateDir, content); err != nil {
		if r.logger != nil {
			r.logger.Warn("write status.json", "error", err)
		}
		return
	}
	r.statusLast = content
}

func writeStatusFileAtomically(stateDir, content string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, ".status-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(stateDir, "status.json")); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (r *Runtime) statusSetRunning(running bool) {
	value := running
	r.updateStatus(func(status *statusFile) {
		status.Running = &value
	})
}

func (r *Runtime) statusConnected() {
	now := formatStatusTime(time.Now())
	r.updateStatus(func(status *statusFile) {
		status.LastConnectedAt = now
		status.LastError = ""
	})
}

func (r *Runtime) statusConnectionError(err error) {
	if err == nil {
		return
	}
	message := truncateUTF8(strings.TrimSpace(err.Error()), 512)
	r.updateStatus(func(status *statusFile) {
		status.LastError = message
	})
}

func (r *Runtime) statusScanCompleted() {
	r.updateStatus(func(status *statusFile) {
		status.LastScanAt = formatStatusTime(time.Now())
	})
}

func (r *Runtime) statusSetWatchers(watchers map[string]string) {
	if len(watchers) == 0 {
		return
	}
	copied := make(map[string]string, len(watchers))
	for harness, state := range watchers {
		copied[harness] = state
	}
	r.updateStatus(func(status *statusFile) {
		status.Watchers = copied
	})
}

// refreshOutboxStatus records the current durable outbox count and oldest
// pending timestamp so operators can see a stuck queue from status/doctor.
func (r *Runtime) refreshOutboxStatus() {
	if r == nil || r.index == nil {
		return
	}
	count, quarantined, oldest, err := r.index.OutboxCounts()
	if err != nil {
		return
	}
	r.updateStatus(func(status *statusFile) {
		status.OutboxPending = &count
		status.OutboxQuarantined = &quarantined
		if oldest > 0 {
			status.OutboxOldestAt = formatStatusTime(time.UnixMilli(oldest))
		} else {
			status.OutboxOldestAt = ""
		}
	})
}
