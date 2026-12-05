package internal

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"
)

func TestDebugRealACPProbe(t *testing.T) {
	path := os.Getenv("WAYSTATION_ACP_CONFIG")
	workspace := os.Getenv("WAYSTATION_ACP_WORKSPACE")
	if path == "" || workspace == "" {
		t.Skip("set WAYSTATION_ACP_CONFIG and WAYSTATION_ACP_WORKSPACE to run the real ACP debug probe")
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("real ACP debug config is not available: %v", err)
	}
	cfg := Config{ACPConfig: path, WorkspaceRoots: []string{workspace}}
	manager, err := LoadACPManager(cfg, ACPAdapterOptions{DeviceID: "acp-debug", Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})), Notices: NewNoticeManager()})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, adapter := range manager.Adapters() {
		descriptor := adapter.Probe(ctx)
		t.Logf("descriptor id=%s kind=%s caps=%v enabled=%v version=%s", descriptor.GetHarnessId(), descriptor.GetKind(), descriptor.GetCapabilities(), descriptor.GetEnabled(), descriptor.GetVersion())
		sessions, next, err := adapter.ListSessions(ctx, "")
		t.Logf("sessions=%d next=%q err=%v", len(sessions), next, err)
		for _, session := range sessions {
			t.Logf("session id=%s native=%s title=%q", session.SessionID, session.NativeSessionID, session.Title)
		}
	}
	_ = io.Discard
}
