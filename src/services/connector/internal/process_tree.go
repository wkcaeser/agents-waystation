package internal

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

// Cross-platform process-tree termination.
//
// A Harness CLI is not a single process: `codex`, `claude` and `dsh` all
// spawn helpers. Killing only the direct child leaves those helpers (and their
// pipes/ports) behind. The Unix implementation signals the process group; the
// Windows implementation uses `taskkill /T`, which walks the child tree.
//
// The Windows command sequence lives here (build-tag free) so it can be tested
// on Linux with an injected runner; only the tiny platform wrappers are
// build-tagged.

const (
	// processTreeMaxGrace bounds the wait between graceful and forced
	// termination. A caller may ask for less, never for more, so a shutdown
	// path can never hang indefinitely.
	processTreeMaxGrace = 10 * time.Second
	// taskkillTimeout bounds each `taskkill` invocation.
	taskkillTimeout = 5 * time.Second
)

type processTreeRunner func(ctx context.Context, args ...string) error

func clampProcessGrace(grace time.Duration) time.Duration {
	if grace < 0 {
		return 0
	}
	if grace > processTreeMaxGrace {
		return processTreeMaxGrace
	}
	return grace
}

func taskkillArgs(pid int, force bool) []string {
	if force {
		return []string{"/T", "/F", "/PID", strconv.Itoa(pid)}
	}
	return []string{"/T", "/PID", strconv.Itoa(pid)}
}

// taskkillExec runs the Windows taskkill command with a hard timeout.
func taskkillExec(ctx context.Context, args ...string) error {
	runCtx, cancel := context.WithTimeout(ctx, taskkillTimeout)
	defer cancel()
	return exec.CommandContext(runCtx, "taskkill", args...).Run()
}

// terminateTreeTaskkill is the Windows termination policy, factored out so the
// ordering and fallback are unit-tested without Windows:
//
//  1. taskkill /T /PID <pid>   (graceful tree close)
//  2. wait at most grace
//  3. taskkill /T /F /PID <pid> (forced tree kill)
//  4. Kill() the direct process as a last resort
//
// Every step is best-effort and bounded: no error blocks the next step.
func terminateTreeTaskkill(pid int, grace time.Duration, run processTreeRunner, sleep func(time.Duration), kill func() error) {
	if pid <= 0 {
		return
	}
	grace = clampProcessGrace(grace)
	if run != nil {
		_ = run(context.Background(), taskkillArgs(pid, false)...)
	}
	if grace > 0 && sleep != nil {
		sleep(grace)
	}
	if run != nil {
		_ = run(context.Background(), taskkillArgs(pid, true)...)
	}
	if kill != nil {
		_ = kill()
	}
}
