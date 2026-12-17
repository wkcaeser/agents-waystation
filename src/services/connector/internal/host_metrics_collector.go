package internal

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	gnet "github.com/shirou/gopsutil/v4/net"
)

// HostMetricsCollector samples cheap, read-only host resource metrics. The
// summary is sampled periodically; the expensive process/accelerator/Docker
// details are collected only when a client opens the host panel.
type HostMetricsCollector struct {
	interval time.Duration
	hostRoot string
	now      func() time.Time
	runCLI   func(ctx context.Context, name string, args ...string) ([]byte, error)

	mu          sync.Mutex
	lastNetAt   time.Time
	lastNetRx   uint64
	lastNetTx   uint64
	lastNetIf   map[string]netSample
	cpuMu       sync.Mutex
	lastCPUTime *cpu.TimesStat
	diskCacheAt time.Time
	diskCache   []HostDiskInfo
	accelAt     time.Time
	accelCache  []HostAccelerator
	accelProcs  []HostAccelProcess
	accelProbed bool
	dockerAt    time.Time
	dockerAvail bool
	containerN  int
	runningN    int
}

type netSample struct{ rx, tx uint64 }

func NewHostMetricsCollector(interval time.Duration, hostRoot ...string) *HostMetricsCollector {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	root := ""
	if len(hostRoot) > 0 {
		root = strings.TrimSpace(hostRoot[0])
	}
	return &HostMetricsCollector{interval: interval, hostRoot: root, now: time.Now, runCLI: runMetricsCommand}
}

func (c *HostMetricsCollector) Interval() time.Duration { return c.interval }

// Summary returns the current lightweight snapshot. Individual collectors are
// best-effort: a platform/API failure yields a zero field instead of failing the
// whole frame.
func (c *HostMetricsCollector) Summary(ctx context.Context) HostMetricsSummary {
	now := c.now().UTC()
	out := HostMetricsSummary{
		SchemaVersion: hostMetricsSchemaVersion,
		SampledAtMS:   now.UnixMilli(),
		IntervalMS:    c.interval.Milliseconds(),
		Disks:         []HostDiskInfo{},
	}
	out.System = collectHostSystem(ctx)
	out.CPU = c.collectCPU(ctx)
	out.Memory = collectHostMemory(ctx)
	out.Disks = c.collectDisks(ctx)
	out.Network = c.collectNetwork(ctx)
	c.mu.Lock()
	out.Accelerators = append([]HostAccelerator(nil), c.accelCache...)
	c.mu.Unlock()
	c.maybeRefreshAccelerators(ctx, false)
	c.mu.Lock()
	if len(c.accelCache) > 0 {
		out.Accelerators = append([]HostAccelerator(nil), c.accelCache...)
	}
	out.DockerAvailable = c.dockerAvail
	out.ContainerCount = c.containerN
	out.RunningContainers = c.runningN
	c.mu.Unlock()
	return out
}

func collectHostSystem(ctx context.Context) HostSystemInfo {
	info := HostSystemInfo{OS: platformName()}
	if hi, err := host.InfoWithContext(ctx); err == nil && hi != nil {
		info.Hostname = hi.Hostname
		info.OS = strings.TrimSpace(hi.Platform + " " + hi.PlatformVersion)
		info.Platform = hi.Platform
		info.Kernel = hi.KernelVersion
		info.Arch = hi.KernelArch
		info.UptimeSec = int64(hi.Uptime)
		if hi.BootTime > 0 {
			info.BootTimeMS = int64(hi.BootTime) * 1000
		}
	}
	return info
}

func (c *HostMetricsCollector) collectCPU(ctx context.Context) HostCPUInfo {
	out := HostCPUInfo{}
	times, err := cpu.TimesWithContext(ctx, false)
	if err == nil && len(times) > 0 {
		current := times[0]
		c.cpuMu.Lock()
		previous := c.lastCPUTime
		c.lastCPUTime = &current
		c.cpuMu.Unlock()
		if previous != nil {
			usage, user, system, iowait := cpuUsageFromTimes(*previous, current)
			if usage >= 0 {
				out.UsagePct = finiteOrZero(usage)
				out.UserPct = finiteOrZero(user)
				out.SystemPct = finiteOrZero(system)
				out.IowaitPct = finiteOrZero(iowait)
			}
		}
	}
	if out.UsagePct == 0 {
		// First sample (or a platform that does not expose CPU times): ask
		// gopsutil for its interval-based sample as a secondary source.
		if values, percentErr := cpu.PercentWithContext(ctx, 250*time.Millisecond, false); percentErr == nil && len(values) > 0 {
			out.UsagePct = round1(values[0])
		}
	}
	if counts, err := cpu.CountsWithContext(ctx, true); err == nil {
		out.Cores = counts
	}
	if infos, err := cpu.InfoWithContext(ctx); err == nil && len(infos) > 0 {
		out.Model = strings.TrimSpace(infos[0].ModelName)
		if out.Cores == 0 {
			out.Cores = len(infos)
		}
	}
	if avg, err := load.AvgWithContext(ctx); err == nil && avg != nil {
		l1 := finiteOrZero(round2(avg.Load1))
		l5 := finiteOrZero(round2(avg.Load5))
		l15 := finiteOrZero(round2(avg.Load15))
		out.Load1, out.Load5, out.Load15 = &l1, &l5, &l15
	}
	return out
}

func cpuUsageFromTimes(prev, cur cpu.TimesStat) (usage, user, system, iowait float64) {
	total := func(t cpu.TimesStat) float64 {
		return t.User + t.System + t.Nice + t.Iowait + t.Irq + t.Softirq + t.Steal + t.Idle
	}
	totalDelta := total(cur) - total(prev)
	if totalDelta <= 0 {
		return -1, 0, 0, 0
	}
	idleDelta := cur.Idle - prev.Idle
	usage = round1((1 - idleDelta/totalDelta) * 100)
	user = round1((cur.User - prev.User) / totalDelta * 100)
	system = round1((cur.System - prev.System) / totalDelta * 100)
	iowait = round1((cur.Iowait - prev.Iowait) / totalDelta * 100)
	if usage < 0 {
		usage = 0
	}
	return
}

func collectHostMemory(ctx context.Context) HostMemoryInfo {
	out := HostMemoryInfo{}
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil && vm != nil {
		out.TotalBytes, out.UsedBytes, out.AvailableBytes = vm.Total, vm.Used, vm.Available
		out.CachedBytes, out.BuffersBytes = vm.Cached, vm.Buffers
		out.UsedPct = finiteOrZero(round1(vm.UsedPercent))
	}
	if sw, err := mem.SwapMemoryWithContext(ctx); err == nil && sw != nil {
		out.SwapTotalBytes, out.SwapUsedBytes = sw.Total, sw.Used
		out.SwapUsedPct = finiteOrZero(round1(sw.UsedPercent))
	}
	return out
}

func (c *HostMetricsCollector) collectDisks(ctx context.Context) []HostDiskInfo {
	c.mu.Lock()
	if c.now().Sub(c.diskCacheAt) < 10*time.Second && c.diskCache != nil {
		out := append([]HostDiskInfo(nil), c.diskCache...)
		c.mu.Unlock()
		return out
	}
	c.mu.Unlock()

	if c.hostRoot != "" {
		out := collectDisksFromHostRoot(c.hostRoot)
		c.mu.Lock()
		c.diskCacheAt = c.now()
		c.diskCache = out
		c.mu.Unlock()
		return out
	}
	parts, err := disk.PartitionsWithContext(ctx, false)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]HostDiskInfo, 0, len(parts))
	for _, p := range parts {
		mount := strings.TrimSpace(p.Mountpoint)
		if mount == "" || seen[mount] || skipMount(mount, p.Fstype) {
			continue
		}
		seen[mount] = true
		usage, err := disk.UsageWithContext(ctx, mount)
		if err != nil || usage == nil || usage.Total == 0 {
			continue
		}
		out = append(out, HostDiskInfo{
			Mount: mount, Device: p.Device, FSType: p.Fstype,
			TotalBytes: usage.Total, UsedBytes: usage.Used, FreeBytes: usage.Free,
			UsedPct: finiteOrZero(round1(usage.UsedPercent)),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UsedPct != out[j].UsedPct {
			return out[i].UsedPct > out[j].UsedPct
		}
		return out[i].Mount < out[j].Mount
	})
	if len(out) > 20 {
		out = out[:20]
	}
	c.mu.Lock()
	c.diskCacheAt = c.now()
	c.diskCache = out
	c.mu.Unlock()
	return out
}

func collectDisksFromHostRoot(hostRoot string) []HostDiskInfo {
	// Inside a container the host's /proc is mounted at /host/proc, but
	// /host/proc/mounts reflects the container's mount namespace when /proc is
	// not recursively bound. PID 1 on a pid:host connector is the host init, so
	// its mount table is the authoritative host view.
	table, err := osReadFile(hostRoot + "/proc/1/mounts")
	if err != nil {
		table, err = osReadFile(hostRoot + "/proc/mounts")
	}
	if err != nil {
		if usage, statErr := statfsPath(hostRoot); statErr == nil {
			usage.Mount = "/"
			return []HostDiskInfo{usage}
		}
		return nil
	}
	seen := map[string]bool{}
	out := make([]HostDiskInfo, 0, 8)
	for _, line := range strings.Split(string(table), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		deviceName, mountPoint, fsType := fields[0], fields[1], fields[2]
		if mountPoint == "" || seen[mountPoint] || skipMount(mountPoint, fsType) {
			continue
		}
		seen[mountPoint] = true
		candidate := hostRoot
		if mountPoint != "/" {
			candidate = hostRoot + strings.TrimSuffix(mountPoint, "/")
		}
		usage, statErr := statfsPath(candidate)
		if statErr != nil || usage.TotalBytes == 0 {
			continue
		}
		usage.Mount = mountPoint
		usage.Device = deviceName
		usage.FSType = fsType
		out = append(out, usage)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UsedPct != out[j].UsedPct {
			return out[i].UsedPct > out[j].UsedPct
		}
		return out[i].Mount < out[j].Mount
	})
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}

func statfsPath(path string) (HostDiskInfo, error) {
	usage, err := disk.Usage(path)
	if err != nil || usage == nil {
		return HostDiskInfo{}, err
	}
	return HostDiskInfo{
		TotalBytes: usage.Total, UsedBytes: usage.Used, FreeBytes: usage.Free,
		UsedPct: round1(usage.UsedPercent),
	}, nil
}

func skipMount(mount, fsType string) bool {
	if strings.HasPrefix(mount, "/proc") || strings.HasPrefix(mount, "/sys") || strings.HasPrefix(mount, "/dev") ||
		strings.HasPrefix(mount, "/run") || strings.HasPrefix(mount, "/snap") {
		return true
	}
	switch strings.ToLower(fsType) {
	case "proc", "sysfs", "devtmpfs", "devpts", "tmpfs", "cgroup", "cgroup2", "overlay", "squashfs",
		"ramfs", "debugfs", "tracefs", "securityfs", "pstore", "bpf", "autofs", "mqueue",
		"hugetlbfs", "fusectl", "configfs", "efivarfs", "nsfs", "rpc_pipefs":
		return true
	}
	return false
}

func (c *HostMetricsCollector) collectNetwork(ctx context.Context) HostNetworkInfo {
	out := HostNetworkInfo{Interfaces: []HostNetIface{}}
	counters, err := gnet.IOCountersWithContext(ctx, true)
	if err != nil {
		return out
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	elapsed := now.Sub(c.lastNetAt).Seconds()
	if c.lastNetIf == nil {
		c.lastNetIf = map[string]netSample{}
	}
	var totalRx, totalTx uint64
	ifaces := make([]HostNetIface, 0, len(counters))
	for _, counter := range counters {
		if counter.Name == "lo" || strings.HasPrefix(counter.Name, "veth") || strings.HasPrefix(counter.Name, "docker") ||
			strings.HasPrefix(counter.Name, "br-") {
			continue
		}
		totalRx += counter.BytesRecv
		totalTx += counter.BytesSent
		if elapsed > 0.1 {
			prev, ok := c.lastNetIf[counter.Name]
			if ok {
				ifaces = append(ifaces, HostNetIface{
					Name:  counter.Name,
					RxBps: finiteOrZero(round0(math.Max(0, float64(counter.BytesRecv-prev.rx)/elapsed))),
					TxBps: finiteOrZero(round0(math.Max(0, float64(counter.BytesSent-prev.tx)/elapsed))),
				})
			}
			c.lastNetIf[counter.Name] = netSample{rx: counter.BytesRecv, tx: counter.BytesSent}
		}
	}
	if elapsed > 0.1 && c.lastNetAt.Unix() > 0 {
		out.RxBps = finiteOrZero(round0(math.Max(0, float64(totalRx-c.lastNetRx)/elapsed)))
		out.TxBps = finiteOrZero(round0(math.Max(0, float64(totalTx-c.lastNetTx)/elapsed)))
	}
	c.lastNetAt, c.lastNetRx, c.lastNetTx = now, totalRx, totalTx
	sort.Slice(ifaces, func(i, j int) bool { return ifaces[i].Name < ifaces[j].Name })
	out.Interfaces = ifaces
	return out
}

// maybeRefreshAccelerators refreshes the accelerator cache without making the
// periodic summary expensive. Vendor CLI calls have a short timeout and are
// skipped when no tool is present.
func (c *HostMetricsCollector) maybeRefreshAccelerators(ctx context.Context, withProcesses bool) {
	c.mu.Lock()
	age := c.now().Sub(c.accelAt)
	if age < 8*time.Second && !withProcesses {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	cards, procs := collectAccelerators(ctx, c.runCLI, withProcesses)
	c.mu.Lock()
	c.accelAt = c.now()
	c.accelCache = cards
	if withProcesses {
		c.accelProcs = procs
	}
	c.accelProbed = true
	c.mu.Unlock()
}

func (c *HostMetricsCollector) Details(ctx context.Context, maxItems int) HostDetails {
	if maxItems <= 0 || maxItems > 500 {
		maxItems = 200
	}
	c.maybeRefreshAccelerators(ctx, true)
	c.mu.Lock()
	accel := append([]HostAccelerator(nil), c.accelCache...)
	procs := append([]HostAccelProcess(nil), c.accelProcs...)
	c.mu.Unlock()
	summary := c.Summary(ctx)
	return HostDetails{
		SchemaVersion:  hostMetricsSchemaVersion,
		SampledAtMS:    c.now().UTC().UnixMilli(),
		Summary:        summary,
		Processes:      collectHostProcesses(ctx, maxItems, summary.Memory.TotalBytes),
		Accelerators:   accel,
		AccelProcesses: procs,
		Docker:         collectHostDocker(ctx, maxItems),
	}
}

func runMetricsCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return runCommandOutput(ctx, name, args...)
}

// finiteOrZero keeps NaN/Inf out of JSON payloads (encoding/json rejects
// them), which otherwise breaks host detail frames on platforms where a
// platform counter is missing or an interval is zero.
func finiteOrZero(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round0(v float64) float64 { return math.Round(v) }
