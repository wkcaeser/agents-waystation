package internal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

func TestParseNvidiaCSV(t *testing.T) {
	text := "0, NVIDIA H100 80GB HBM3, 42, 1234, 81920, 9.0, 51, 210.5, 350.0, GPU-aaa\n" +
		"1, NVIDIA H100 80GB HBM3, 7, 0, 81920, 9.0, 34, 70.2, 350.0, GPU-bbb\n"
	cards := parseNvidiaCSV(text)
	if len(cards) != 2 {
		t.Fatalf("cards = %d, want 2", len(cards))
	}
	first := cards[0]
	if first.Vendor != "NVIDIA" || first.Index != 0 || first.UUID != "GPU-aaa" {
		t.Fatalf("unexpected card: %+v", first)
	}
	if first.UtilPct == nil || *first.UtilPct != 42 {
		t.Fatalf("util = %v", first.UtilPct)
	}
	if first.MemoryUsed == nil || *first.MemoryUsed != 1234*1024*1024 {
		t.Fatalf("memory used = %v", first.MemoryUsed)
	}
	if first.MemoryPct == nil || *first.MemoryPct <= 0 {
		t.Fatalf("memory pct = %v", first.MemoryPct)
	}
	if first.TemperatureC == nil || *first.TemperatureC != 51 || first.PowerW == nil || *first.PowerW != 210.5 {
		t.Fatalf("temp/power = %+v", first)
	}
}

func TestParseNvidiaApps(t *testing.T) {
	text := "GPU-aaa, 1234, python, 4096\nGPU-bbb, 5678, train.py, 1024\n"
	cards := []HostAccelerator{
		{Vendor: "NVIDIA", Type: "gpu", Index: 0, UUID: "GPU-aaa", Name: "H100"},
		{Vendor: "NVIDIA", Type: "gpu", Index: 1, UUID: "GPU-bbb", Name: "H100"},
	}
	procs := parseNvidiaApps(text, cards)
	if len(procs) != 2 {
		t.Fatalf("procs = %d, want 2", len(procs))
	}
	if procs[1].PID != 5678 || procs[1].DeviceIndex != 1 || procs[1].Name != "train.py" {
		t.Fatalf("proc = %+v", procs[1])
	}
}

func TestParseNpuSmi(t *testing.T) {
	text := `
+------------------------------------------------------------------------------------------------+
| npu-smi 23.0.0                   Version: 23.0.0                                              |
+-------------------+-----------------+---------------------------------------------------------+
| NPU     Name      | Health          | Power(W)     Temp(C)           Hugepages-Usage(page)    |
| Chip    Device    | Bus-Id          | AICore(%)    Memory-Usage(MB)   HBM-Usage(MB)            |
+===================+=================+=========================================================+
| 0       310P3     | OK              | 12.3         45                  0 / 0                   |
| 0       0         | 0000:01:00.0    | 0            1024 / 32768         0 / 0                   |
+===================+=================+=========================================================+
| 1       910B2     | OK              | 90.1         50                  0 / 0                   |
| 1       0         | 0000:02:00.0    | 25           2048 / 65536         0 / 0                   |
+===================+=================+=========================================================+
| NPU     Chip      | Process id      | Process name             | Process memory(MB)             |
+===================+=================+=========================================================+
| 0       0         | 2233            | python                   | 512                            |
+===================+=================+=========================================================+
`
	cards, procs := parseNpuSmi(text)
	if len(cards) != 2 {
		t.Fatalf("cards = %d, want 2: %+v", len(cards), cards)
	}
	if cards[0].Vendor != "Huawei Ascend" || cards[0].Index != 0 || cards[0].Name != "Ascend 310P3" {
		t.Fatalf("card0 = %+v", cards[0])
	}
	if cards[0].MemoryTotal == nil || *cards[0].MemoryTotal != 32768*1024*1024 {
		t.Fatalf("memory = %+v", cards[0])
	}
	if len(procs) != 1 || procs[0].PID != 2233 || procs[0].Name != "python" {
		t.Fatalf("procs = %+v", procs)
	}
}

func TestParseDCUJSON(t *testing.T) {
	text := `{"card0":{"GPU use (%)":"37","VRAM Total Memory (MB)":"16384","VRAM Total Used Memory (MB)":"2048","Temperature (Sensor edge) (C)":"55","Current Socket Graphics Package Power (W)":"120","Card series":"Hygon DCU Z100"}}`
	cards := parseDCUOutput(text, "dcu")
	if len(cards) != 1 {
		t.Fatalf("cards = %+v", cards)
	}
	card := cards[0]
	if card.Vendor != "Hygon DCU" || card.Type != "dcu" {
		t.Fatalf("vendor/type = %+v", card)
	}
	if card.UtilPct == nil || *card.UtilPct != 37 {
		t.Fatalf("util = %+v card=%+v", card.UtilPct, card)
	}
	if card.MemoryUsed == nil || *card.MemoryUsed != 2048*1024*1024 {
		t.Fatalf("memory = %v", card.MemoryUsed)
	}
	if card.TemperatureC == nil || *card.TemperatureC != 55 || card.PowerW == nil || *card.PowerW != 120 {
		t.Fatalf("temp/power = %+v", card)
	}
}

func TestCollectHostDockerWith(t *testing.T) {
	ctx := context.Background()
	cli := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != "docker" {
			t.Fatalf("unexpected command %s", name)
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "ps -a"):
			return []byte(`{"ID":"abc","Names":"web","Image":"nginx:latest","State":"running","Status":"Up 2 hours","Ports":"0.0.0.0:80->80/tcp","CreatedAt":"2026-12-01 10:00:00 +0800 CST"}` + "\n"), nil
		case strings.Contains(joined, "stats"):
			return []byte(`{"ID":"abc","Name":"web","CPUPerc":"1.5%","MemUsage":"10MiB / 1GiB","MemPerc":"1.0%","PIDs":"2"}` + "\n"), nil
		case strings.Contains(joined, "images"):
			return []byte(`{"ID":"sha256:1","Repository":"nginx","Tag":"latest","Size":"100MB","CreatedAt":"2026-01-01"}` + "\n"), nil
		default:
			return nil, errors.New("unexpected")
		}
	}
	info := collectHostDockerWith(ctx, cli, 10)
	if !info.Available || len(info.Containers) != 1 || len(info.Images) != 1 {
		t.Fatalf("docker info = %+v", info)
	}
	container := info.Containers[0]
	if container.Name != "web" || container.CPUPct != 1.5 || container.MemoryPct != 1.0 || container.PIDs != "2" {
		t.Fatalf("container = %+v", container)
	}
}

func TestCollectHostDockerUnavailable(t *testing.T) {
	info := collectHostDockerWith(context.Background(), func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("exec: \"docker\": executable file not found in $PATH")
	}, 10)
	if info.Available || info.Error == "" {
		t.Fatalf("unavailable docker = %+v", info)
	}
}

func TestHostMetricsCollectorSummaryAndDetails(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("summary assertion uses Linux host metrics")
	}
	collector := NewHostMetricsCollector(5 * time.Second)
	summary := collector.Summary(context.Background())
	if summary.SchemaVersion != hostMetricsSchemaVersion || summary.SampledAtMS == 0 {
		t.Fatalf("summary metadata = %+v", summary)
	}
	if summary.Memory.TotalBytes == 0 || summary.Memory.UsedBytes == 0 {
		t.Fatalf("memory = %+v", summary.Memory)
	}
	if summary.CPU.Cores == 0 {
		t.Fatalf("cpu = %+v", summary.CPU)
	}
	if len(summary.Disks) == 0 {
		t.Fatalf("disks empty")
	}
	// A second sample establishes network rates.
	time.Sleep(100 * time.Millisecond)
	summary = collector.Summary(context.Background())
	if summary.Network.RxBps < 0 || summary.Network.TxBps < 0 {
		t.Fatalf("network = %+v", summary.Network)
	}
	details := collector.Details(context.Background(), 20)
	if details.Summary.Memory.TotalBytes == 0 {
		t.Fatalf("details summary missing memory")
	}
	if len(details.Processes) == 0 {
		t.Fatalf("process list empty")
	}
	if len(details.Processes) > 20 {
		t.Fatalf("process limit not applied: %d", len(details.Processes))
	}
}

func TestCPUUsageFromTimes(t *testing.T) {
	prev := cpu.TimesStat{User: 100, System: 50, Idle: 850}
	cur := cpu.TimesStat{User: 150, System: 70, Idle: 1780}
	usage, user, system, iowait := cpuUsageFromTimes(prev, cur)
	if usage != 7 || user != 5 || system != 2 || iowait != 0 {
		t.Fatalf("usage/user/system/iowait = %v/%v/%v/%v", usage, user, system, iowait)
	}
	if usage, _, _, _ := cpuUsageFromTimes(cur, cur); usage != -1 {
		t.Fatalf("zero delta usage = %v, want -1", usage)
	}
}

func TestParseMemTotal(t *testing.T) {
	if got := parseMemTotal("MemTotal:       16384000 kB\nMemFree: 1 kB\n"); got != 16384000*1024 {
		t.Fatalf("mem total = %d", got)
	}
	if got := parseMemTotal("no memory"); got != 0 {
		t.Fatalf("invalid mem total = %d", got)
	}
}

func TestCollectDisksFromHostRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc", "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "hosthome"), 0o755); err != nil {
		t.Fatal(err)
	}
	table := "overlay / overlay rw 0 0\n" +
		"/dev/vda2 / ext4 rw 0 0\n" +
		"tmpfs /tmp tmpfs rw 0 0\n" +
		"/dev/vdb1 /hosthome ext4 rw 0 0\n"
	if err := os.WriteFile(filepath.Join(root, "proc", "1", "mounts"), []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	disks := collectDisksFromHostRoot(root)
	if len(disks) != 2 {
		t.Fatalf("disks = %+v, want root + hosthome", disks)
	}
	for _, disk := range disks {
		if disk.Mount != "/" && disk.Mount != "/hosthome" {
			t.Fatalf("unexpected mount %q", disk.Mount)
		}
		if disk.TotalBytes == 0 {
			t.Fatalf("zero total for %q", disk.Mount)
		}
	}
}
