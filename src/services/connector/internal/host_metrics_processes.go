package internal

import (
	"context"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

func platformName() string {
	switch runtime.GOOS {
	case "linux":
		return "linux"
	case "darwin":
		return "darwin"
	case "windows":
		return "windows"
	default:
		return runtime.GOOS
	}
}

// collectHostProcesses returns the top-N processes by CPU, then memory. It never
// reads environment variables and clamps command lines so the payload stays
// bounded.
func collectHostProcesses(ctx context.Context, maxItems int, totalMemory uint64) []HostProcessInfo {
	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return []HostProcessInfo{}
	}
	out := make([]HostProcessInfo, 0, minInt(len(procs), maxItems*2))
	for _, p := range procs {
		if p == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return out
		default:
		}
		info := HostProcessInfo{PID: p.Pid}
		if name, err := p.NameWithContext(ctx); err == nil {
			info.Name = truncateString(name, 120)
		}
		if user, err := p.UsernameWithContext(ctx); err == nil {
			info.User = truncateString(user, 80)
		}
		if cmdline, err := p.CmdlineWithContext(ctx); err == nil {
			info.Cmdline = truncateString(cmdline, 500)
		}
		if statuses, err := p.StatusWithContext(ctx); err == nil && len(statuses) > 0 {
			info.Status = statuses[0]
		}
		if cpuPct, err := p.CPUPercentWithContext(ctx); err == nil {
			info.CPUPercent = finiteOrZero(round1(cpuPct))
		}
		if rss, err := p.MemoryInfoWithContext(ctx); err == nil && rss != nil {
			info.MemoryRSS = rss.RSS
			if totalMemory > 0 && rss.RSS > 0 {
				info.MemoryPct = round1(float64(rss.RSS) / float64(totalMemory) * 100)
			}
		}
		if ppid, err := p.PpidWithContext(ctx); err == nil {
			info.PPID = ppid
		}
		if created, err := p.CreateTimeWithContext(ctx); err == nil && created > 0 {
			info.StartedAtMS = created
		}
		if info.Name == "" && info.Cmdline == "" {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CPUPercent != out[j].CPUPercent {
			return out[i].CPUPercent > out[j].CPUPercent
		}
		return out[i].MemoryRSS > out[j].MemoryRSS
	})
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out
}

func totalMemoryBytes() uint64 {
	// Avoid another gopsutil call in the hot process loop; the caller's summary
	// already carries the authoritative total. This helper intentionally uses a
	// cheap /proc read on Linux and 0 elsewhere (memory percent is optional).
	if runtime.GOOS != "linux" {
		return 0
	}
	data, err := osReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	return parseMemTotal(string(data))
}

func parseMemTotal(text string) uint64 {
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		var kb uint64
		for _, ch := range fields[1] {
			if ch < '0' || ch > '9' {
				break
			}
			kb = kb*10 + uint64(ch-'0')
		}
		return kb * 1024
	}
	return 0
}

func runCommandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd.CombinedOutput()
}

func truncateString(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
