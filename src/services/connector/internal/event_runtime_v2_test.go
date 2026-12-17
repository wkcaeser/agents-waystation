package internal

import (
	"io"
	"log/slog"
	"testing"
)

// TestBuildRuntimeStatusFrameForce guards the long-turn heartbeat: a repeated
// busy state is normally deduplicated, but a forced refresh must still produce
// a new frame so the Server's 30-minute busy-state TTL keeps counting from now.
func TestBuildRuntimeStatusFrameForce(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.running["ses-1"] = &activeRun{}

	if frame := runtime.buildRuntimeStatusFrame("ses-1", "running", "session_active", false); frame == nil {
		t.Fatal("first runtime frame must be published")
	}
	if frame := runtime.buildRuntimeStatusFrame("ses-1", "running", "session_active", false); frame != nil {
		t.Fatal("an unchanged runtime state must be deduplicated")
	}
	frame := runtime.buildRuntimeStatusFrame("ses-1", "running", "session_active", true)
	if frame == nil || frame.GetRuntime().GetState() != "running" {
		t.Fatalf("forced runtime refresh = %+v", frame)
	}
}
