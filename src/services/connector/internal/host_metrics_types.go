package internal

// Host resource metric wire types. These are serialized as JSON inside the
// WTP host metrics frames; they are intentionally independent from the
// conversation event protocol. Only the current snapshot is kept, never a
// history.
const hostMetricsSchemaVersion = 1

type HostMetricsSummary struct {
	SchemaVersion     int               `json:"schemaVersion"`
	SampledAtMS       int64             `json:"sampledAtUnixMs"`
	IntervalMS        int64             `json:"intervalMs"`
	System            HostSystemInfo    `json:"system"`
	CPU               HostCPUInfo       `json:"cpu"`
	Memory            HostMemoryInfo    `json:"memory"`
	Disks             []HostDiskInfo    `json:"disks"`
	Network           HostNetworkInfo   `json:"network"`
	Accelerators      []HostAccelerator `json:"accelerators,omitempty"`
	DockerAvailable   bool              `json:"dockerAvailable"`
	ContainerCount    int               `json:"containerCount,omitempty"`
	RunningContainers int               `json:"runningContainers,omitempty"`
}

type HostSystemInfo struct {
	Hostname   string `json:"hostname"`
	OS         string `json:"os"`
	Platform   string `json:"platform"`
	Kernel     string `json:"kernel,omitempty"`
	Arch       string `json:"arch,omitempty"`
	UptimeSec  int64  `json:"uptimeSec"`
	BootTimeMS int64  `json:"bootTimeUnixMs,omitempty"`
}

type HostCPUInfo struct {
	UsagePct  float64  `json:"usagePct"`
	UserPct   float64  `json:"userPct,omitempty"`
	SystemPct float64  `json:"systemPct,omitempty"`
	IowaitPct float64  `json:"iowaitPct,omitempty"`
	Cores     int      `json:"cores"`
	Model     string   `json:"model,omitempty"`
	Load1     *float64 `json:"load1,omitempty"`
	Load5     *float64 `json:"load5,omitempty"`
	Load15    *float64 `json:"load15,omitempty"`
}

type HostMemoryInfo struct {
	TotalBytes     uint64  `json:"totalBytes"`
	UsedBytes      uint64  `json:"usedBytes"`
	AvailableBytes uint64  `json:"availableBytes"`
	CachedBytes    uint64  `json:"cachedBytes,omitempty"`
	BuffersBytes   uint64  `json:"buffersBytes,omitempty"`
	UsedPct        float64 `json:"usedPct"`
	SwapTotalBytes uint64  `json:"swapTotalBytes,omitempty"`
	SwapUsedBytes  uint64  `json:"swapUsedBytes,omitempty"`
	SwapUsedPct    float64 `json:"swapUsedPct,omitempty"`
}

type HostDiskInfo struct {
	Mount      string  `json:"mount"`
	Device     string  `json:"device,omitempty"`
	FSType     string  `json:"fstype,omitempty"`
	TotalBytes uint64  `json:"totalBytes"`
	UsedBytes  uint64  `json:"usedBytes"`
	FreeBytes  uint64  `json:"freeBytes"`
	UsedPct    float64 `json:"usedPct"`
	ReadBps    float64 `json:"readBps,omitempty"`
	WriteBps   float64 `json:"writeBps,omitempty"`
}

type HostNetworkInfo struct {
	RxBps      float64        `json:"rxBps"`
	TxBps      float64        `json:"txBps"`
	Interfaces []HostNetIface `json:"interfaces,omitempty"`
}

type HostNetIface struct {
	Name  string  `json:"name"`
	RxBps float64 `json:"rxBps"`
	TxBps float64 `json:"txBps"`
}

// HostAccelerator is one NVIDIA GPU, Huawei Ascend NPU, or Hygon DCU/AMD GPU.
type HostAccelerator struct {
	Vendor       string   `json:"vendor"`
	Type         string   `json:"type"` // gpu | npu | dcu
	Index        int      `json:"index"`
	UUID         string   `json:"uuid,omitempty"`
	Name         string   `json:"name,omitempty"`
	UtilPct      *float64 `json:"utilPct,omitempty"`
	MemoryUsed   *uint64  `json:"memoryUsedBytes,omitempty"`
	MemoryTotal  *uint64  `json:"memoryTotalBytes,omitempty"`
	MemoryPct    *float64 `json:"memoryPct,omitempty"`
	TemperatureC *float64 `json:"temperatureC,omitempty"`
	PowerW       *float64 `json:"powerW,omitempty"`
	PowerLimitW  *float64 `json:"powerLimitW,omitempty"`
	ComputeCap   string   `json:"computeCapability,omitempty"`
	ProcessCount int      `json:"processCount,omitempty"`
}

type HostDetails struct {
	SchemaVersion  int                `json:"schemaVersion"`
	SampledAtMS    int64              `json:"sampledAtUnixMs"`
	Summary        HostMetricsSummary `json:"summary"`
	Processes      []HostProcessInfo  `json:"processes"`
	Accelerators   []HostAccelerator  `json:"accelerators"`
	AccelProcesses []HostAccelProcess `json:"acceleratorProcesses"`
	Docker         HostDockerInfo     `json:"docker"`
}

type HostProcessInfo struct {
	PID         int32   `json:"pid"`
	PPID        int32   `json:"ppid"`
	User        string  `json:"user,omitempty"`
	Name        string  `json:"name,omitempty"`
	Cmdline     string  `json:"cmdline,omitempty"`
	CPUPercent  float64 `json:"cpuPct"`
	MemoryRSS   uint64  `json:"memoryRssBytes"`
	MemoryPct   float64 `json:"memoryPct,omitempty"`
	Status      string  `json:"status,omitempty"`
	StartedAtMS int64   `json:"startedAtUnixMs,omitempty"`
}

type HostAccelProcess struct {
	Vendor      string   `json:"vendor"`
	DeviceIndex int      `json:"deviceIndex"`
	DeviceName  string   `json:"deviceName,omitempty"`
	PID         int32    `json:"pid"`
	Name        string   `json:"name,omitempty"`
	MemoryUsed  *uint64  `json:"memoryUsedBytes,omitempty"`
	MemoryPct   *float64 `json:"memoryPct,omitempty"`
}

type HostDockerInfo struct {
	Available  bool                  `json:"available"`
	Error      string                `json:"error,omitempty"`
	Containers []HostDockerContainer `json:"containers"`
	Images     []HostDockerImage     `json:"images"`
}

type HostDockerContainer struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Image      string  `json:"image"`
	State      string  `json:"state"`
	Status     string  `json:"status,omitempty"`
	Ports      string  `json:"ports,omitempty"`
	CreatedAt  string  `json:"createdAt,omitempty"`
	CPUPct     float64 `json:"cpuPct,omitempty"`
	MemoryUsed string  `json:"memoryUsed,omitempty"`
	MemoryPct  float64 `json:"memoryPct,omitempty"`
	PIDs       string  `json:"pids,omitempty"`
}

type HostDockerImage struct {
	ID         string `json:"id"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Size       string `json:"size"`
	CreatedAt  string `json:"createdAt,omitempty"`
}
