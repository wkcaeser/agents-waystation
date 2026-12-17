package internal

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	nvidiaQueryFull = "--query-gpu=index,name,utilization.gpu,memory.used,memory.total,compute_cap,temperature.gpu,power.draw,power.limit,uuid"
	nvidiaQueryBase = "--query-gpu=index,name,utilization.gpu,memory.used,memory.total"
	nvidiaAppsQuery = "--query-compute-apps=gpu_uuid,pid,process_name,used_memory"
)

func collectAccelerators(ctx context.Context, cli dockerCLI, withProcesses bool) ([]HostAccelerator, []HostAccelProcess) {
	if cli == nil {
		cli = runMetricsCommand
	}
	var cards []HostAccelerator
	var processes []HostAccelProcess

	if out, err := cli(ctx, "nvidia-smi", strings.Fields(nvidiaQueryFull)...); err == nil && len(strings.TrimSpace(string(out))) > 0 {
		cards = append(cards, parseNvidiaCSV(string(out))...)
	} else if out, err := cli(ctx, "nvidia-smi", strings.Fields(nvidiaQueryBase)...); err == nil {
		cards = append(cards, parseNvidiaCSV(string(out))...)
	}
	if withProcesses && hasVendor(cards, "NVIDIA") {
		if out, err := cli(ctx, "nvidia-smi", strings.Fields(nvidiaAppsQuery)...); err == nil {
			processes = append(processes, parseNvidiaApps(string(out), cards)...)
		}
	}

	if out, err := cli(ctx, "npu-smi", "info"); err == nil && len(strings.TrimSpace(string(out))) > 0 {
		npuCards, npuProcs := parseNpuSmi(string(out))
		cards = append(cards, npuCards...)
		if withProcesses {
			processes = append(processes, npuProcs...)
		}
	}

	dcuCmd, dcuType := "hy-smi", "dcu"
	dcuArgs := []string{"--showuse", "--showmeminfo", "vram", "--showtemp", "--showpower", "--showproductname", "--json"}
	out, err := cli(ctx, dcuCmd, dcuArgs...)
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		if fallback, fallbackErr := cli(ctx, "hy-smi"); fallbackErr == nil {
			out = fallback
		}
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		dcuCmd, dcuType = "rocm-smi", "gpu"
		if fallback, fallbackErr := cli(ctx, "rocm-smi", dcuArgs...); fallbackErr == nil {
			out = fallback
		}
		if len(strings.TrimSpace(string(out))) == 0 {
			if fallback, fallbackErr := cli(ctx, "rocm-smi"); fallbackErr == nil {
				out = fallback
			}
		}
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		dcuCards := parseDCUOutput(string(out), dcuType)
		cards = append(cards, dcuCards...)
		if withProcesses && len(dcuCards) > 0 {
			if pidsOut, pidsErr := cli(ctx, dcuCmd, "--showpids"); pidsErr == nil {
				processes = append(processes, parseDCUPids(string(pidsOut), dcuCards)...)
			}
		}
	}

	sort.SliceStable(cards, func(i, j int) bool {
		if cards[i].Vendor != cards[j].Vendor {
			return cards[i].Vendor < cards[j].Vendor
		}
		return cards[i].Index < cards[j].Index
	})
	if len(cards) > 32 {
		cards = cards[:32]
	}
	if len(processes) > 200 {
		processes = processes[:200]
	}
	return cards, processes
}

func hasVendor(cards []HostAccelerator, vendor string) bool {
	for _, card := range cards {
		if strings.EqualFold(card.Vendor, vendor) {
			return true
		}
	}
	return false
}

func parseNvidiaCSV(text string) []HostAccelerator {
	r := csv.NewReader(strings.NewReader(text))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return nil
	}
	cards := make([]HostAccelerator, 0, len(records))
	for _, record := range records {
		if len(record) < 5 {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSpace(record[0]))
		if err != nil {
			continue
		}
		card := HostAccelerator{Vendor: "NVIDIA", Type: "gpu", Index: index, Name: strings.TrimSpace(record[1])}
		card.UtilPct = floatPtr(parseNvidiaNumber(record[2]))
		card.MemoryUsed = megabytesPtr(parseNvidiaNumber(record[3]))
		card.MemoryTotal = megabytesPtr(parseNvidiaNumber(record[4]))
		if card.MemoryUsed != nil && card.MemoryTotal != nil && *card.MemoryTotal > 0 {
			pct := finiteOrZero(round1(float64(*card.MemoryUsed) / float64(*card.MemoryTotal) * 100))
			card.MemoryPct = &pct
		}
		if len(record) >= 10 {
			if value := strings.TrimSpace(record[5]); value != "" && !strings.EqualFold(value, "N/A") {
				card.ComputeCap = value
			}
			card.TemperatureC = floatPtr(parseNvidiaNumber(record[6]))
			card.PowerW = floatPtr(parseNvidiaNumber(record[7]))
			card.PowerLimitW = floatPtr(parseNvidiaNumber(record[8]))
			card.UUID = strings.TrimSpace(record[9])
		} else if len(record) >= 6 {
			card.UUID = strings.TrimSpace(record[5])
		}
		cards = append(cards, card)
	}
	return cards
}

func parseNvidiaApps(text string, cards []HostAccelerator) []HostAccelProcess {
	byUUID := map[string]HostAccelerator{}
	for _, card := range cards {
		if card.UUID != "" {
			byUUID[card.UUID] = card
		}
	}
	r := csv.NewReader(strings.NewReader(text))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return nil
	}
	out := make([]HostAccelProcess, 0, len(records))
	for _, record := range records {
		if len(record) < 4 {
			continue
		}
		card, ok := byUUID[strings.TrimSpace(record[0])]
		if !ok && len(cards) > 0 {
			card = cards[0]
		}
		pid, err := strconv.ParseInt(strings.TrimSpace(record[1]), 10, 32)
		if err != nil {
			continue
		}
		process := HostAccelProcess{
			Vendor: "NVIDIA", DeviceIndex: card.Index, DeviceName: card.Name,
			PID: int32(pid), Name: strings.TrimSpace(record[2]),
			MemoryUsed: megabytesPtr(parseNvidiaNumber(record[3])),
		}
		if process.MemoryUsed != nil && card.MemoryTotal != nil && *card.MemoryTotal > 0 {
			pct := finiteOrZero(round1(float64(*process.MemoryUsed) / float64(*card.MemoryTotal) * 100))
			process.MemoryPct = &pct
		}
		out = append(out, process)
	}
	return out
}

func parseNvidiaNumber(value string) *float64 {
	value = strings.TrimSpace(strings.Trim(value, "[]"))
	if value == "" || strings.EqualFold(value, "N/A") || strings.EqualFold(value, "Not Supported") {
		return nil
	}
	f, err := strconv.ParseFloat(strings.Fields(value)[0], 64)
	if err != nil || math.IsNaN(f) {
		return nil
	}
	return &f
}

func megabytesPtr(mb *float64) *uint64 {
	if mb == nil || *mb < 0 {
		return nil
	}
	value := uint64(*mb * 1024 * 1024)
	return &value
}

func floatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	value := round1(*v)
	return &value
}

func parseNpuSmi(text string) ([]HostAccelerator, []HostAccelProcess) {
	var cards []HostAccelerator
	var processes []HostAccelProcess
	lines := strings.Split(text, "\n")
	inProcesses := false
	var pending *HostAccelerator
	flush := func() {
		if pending != nil {
			cards = append(cards, *pending)
			pending = nil
		}
	}
	firstLine := regexp.MustCompile(`^(\d+)\s+(\D.*)$`)
	continuation := regexp.MustCompile(`^(\d+)\s+(\d+)$`)
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || regexp.MustCompile(`^[+=\-|]+$`).MatchString(line) {
			continue
		}
		if strings.Contains(line, "Process id") && strings.Contains(line, "Process name") {
			flush()
			inProcesses = true
			continue
		}
		if inProcesses {
			cols := splitPipeColumns(line)
			if len(cols) < 3 {
				continue
			}
			ids := continuation.FindStringSubmatch(cols[0])
			if ids == nil {
				continue
			}
			pid, err := strconv.Atoi(cols[1])
			if err != nil {
				continue
			}
			process := HostAccelProcess{Vendor: "Huawei Ascend", PID: int32(pid), Name: cols[2]}
			if len(cols) > 3 {
				if mb, err := strconv.ParseFloat(strings.TrimSpace(cols[len(cols)-1]), 64); err == nil {
					used := uint64(mb * 1024 * 1024)
					process.MemoryUsed = &used
				}
			}
			processes = append(processes, process)
			continue
		}
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cols := splitPipeColumns(line)
		if len(cols) < 2 {
			continue
		}
		// Continuation row: "| 0 0 | 0000:01:00.0 | 25 2048 / 65536 |".
		if pending != nil {
			if match := continuation.FindStringSubmatch(cols[0]); match != nil &&
				(len(cols) < 2 || regexp.MustCompile(`^[0-9a-fA-F:.]+$`).MatchString(cols[1])) {
				rest := strings.Join(cols[2:], " ")
				utilMatch := regexp.MustCompile(`^\s*(\d+(?:\.\d+)?)`).FindStringSubmatch(rest)
				if utilMatch != nil {
					if v, err := strconv.ParseFloat(utilMatch[1], 64); err == nil {
						pending.UtilPct = floatPtr(&v)
					}
				}
				memMatch := regexp.MustCompile(`(\d+(?:\.\d+)?)\s*/\s*(\d+(?:\.\d+)?)`).FindStringSubmatch(rest)
				if memMatch != nil {
					used, _ := strconv.ParseFloat(memMatch[1], 64)
					total, _ := strconv.ParseFloat(memMatch[2], 64)
					pending.MemoryUsed = megabytesPtr(&used)
					pending.MemoryTotal = megabytesPtr(&total)
					if total > 0 {
						pct := round1(used / total * 100)
						pending.MemoryPct = &pct
					}
				}
				flush()
				continue
			}
		}
		// New card row: "| 0 310P3 | OK | ...".
		if match := firstLine.FindStringSubmatch(cols[0]); match != nil {
			if len(cols) >= 2 && !strings.EqualFold(cols[1], "OK") && !strings.EqualFold(cols[1], "Health") {
				continue
			}
			flush()
			idx, _ := strconv.Atoi(match[1])
			rawName := strings.TrimSpace(match[2])
			name := rawName
			if !strings.HasPrefix(strings.ToLower(rawName), "ascend") {
				name = "Ascend " + rawName
			}
			pending = &HostAccelerator{Vendor: "Huawei Ascend", Type: "npu", Index: idx, Name: name}
			joined := strings.Join(cols[1:], " ")
			// Power and temperature are the first two standalone numbers after
			// the health column; "NA" means the driver did not expose power.
			if match := regexp.MustCompile(`\bNA\s+(\d+(?:\.\d+)?)`).FindStringSubmatch(joined); match != nil {
				if v, err := strconv.ParseFloat(match[1], 64); err == nil {
					pending.TemperatureC = floatPtr(&v)
				}
			} else if match := regexp.MustCompile(`(\d+(?:\.\d+)?)\s+(\d+(?:\.\d+)?)`).FindStringSubmatch(joined); match != nil {
				if v, err := strconv.ParseFloat(match[1], 64); err == nil {
					pending.PowerW = floatPtr(&v)
				}
				if v, err := strconv.ParseFloat(match[2], 64); err == nil {
					pending.TemperatureC = floatPtr(&v)
				}
			}
		}
	}
	flush()
	return cards, processes
}

func splitPipeColumns(line string) []string {
	raw := strings.Split(line, "|")
	out := make([]string, 0, len(raw))
	for _, col := range raw {
		col = strings.TrimSpace(col)
		if col != "" {
			out = append(out, col)
		}
	}
	return out
}

// parseDCUOutput handles hy-smi/rocm-smi JSON output and falls back to the
// common table format. The JSON shape differs between driver versions, so the
// extractor matches keys by substring.
func parseDCUOutput(text string, kind string) []HostAccelerator {
	vendor := "Hygon DCU"
	if kind == "gpu" {
		vendor = "AMD GPU"
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &raw) == nil {
		cards := make([]HostAccelerator, 0)
		index := 0
		for key, value := range raw {
			card := parseDCUJSONCard(key, value, vendor, kind, index)
			if card == nil {
				continue
			}
			cards = append(cards, *card)
			index++
		}
		if len(cards) > 0 {
			sort.SliceStable(cards, func(i, j int) bool { return cards[i].Index < cards[j].Index })
			for i := range cards {
				cards[i].Index = i
			}
			return cards
		}
	}
	// Table fallback: one card per "GPU[n]" / "Card series" section.
	vendorPattern := regexp.MustCompile(`(?i)(GPU\s*\[?(\d+)\]?|Card\s*series|Device\s*(\d+))`)
	utilPattern := regexp.MustCompile(`(?i)(?:use|util(?:ization)?)[^0-9]*(\d+(?:\.\d+)?)\s*%`)
	memPattern := regexp.MustCompile(`(?i)(?:vram|memory)[^0-9]*(\d+(?:\.\d+)?)\s*/\s*(\d+(?:\.\d+)?)`)
	tempPattern := regexp.MustCompile(`(?i)(?:temp(?:erature)?)[^0-9]*(\d+(?:\.\d+)?)`)
	powerPattern := regexp.MustCompile(`(?i)power[^0-9]*(\d+(?:\.\d+)?)`)
	var cards []HostAccelerator
	var current *HostAccelerator
	flush := func() {
		if current != nil {
			cards = append(cards, *current)
			current = nil
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if match := vendorPattern.FindStringSubmatch(line); match != nil {
			flush()
			idx := len(cards)
			if match[2] != "" {
				idx, _ = strconv.Atoi(match[2])
			} else if match[3] != "" {
				idx, _ = strconv.Atoi(match[3])
			}
			current = &HostAccelerator{Vendor: vendor, Type: kind, Index: idx, Name: vendor}
		}
		if current == nil {
			continue
		}
		if m := utilPattern.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				current.UtilPct = floatPtr(&v)
			}
		}
		if m := memPattern.FindStringSubmatch(line); m != nil {
			if used, err := strconv.ParseFloat(m[1], 64); err == nil {
				if total, err := strconv.ParseFloat(m[2], 64); err == nil {
					current.MemoryUsed = megabytesPtr(&used)
					current.MemoryTotal = megabytesPtr(&total)
					if total > 0 {
						pct := round1(used / total * 100)
						current.MemoryPct = &pct
					}
				}
			}
		}
		if m := tempPattern.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				current.TemperatureC = floatPtr(&v)
			}
		}
		if m := powerPattern.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				current.PowerW = floatPtr(&v)
			}
		}
	}
	flush()
	return cards
}

func parseDCUJSONCard(key string, value json.RawMessage, vendor, kind string, fallbackIndex int) *HostAccelerator {
	var fields map[string]any
	if json.Unmarshal(value, &fields) != nil {
		return nil
	}
	card := HostAccelerator{Vendor: vendor, Type: kind, Index: fallbackIndex, Name: vendor}
	indexRegex := regexp.MustCompile(`(\d+)`)
	if match := indexRegex.FindStringSubmatch(key); match != nil {
		if parsed, err := strconv.Atoi(match[1]); err == nil {
			card.Index = parsed
		}
	}
	flattenJSON(fields, func(name string, number float64, text string) {
		lower := strings.ToLower(name)
		switch {
		case strings.Contains(lower, "vram") || strings.Contains(lower, "memory") || strings.Contains(lower, "mem"):
			if strings.Contains(lower, "total") && !strings.Contains(lower, "used") {
				card.MemoryTotal = megabytesPtr(&number)
			} else if strings.Contains(lower, "used") {
				card.MemoryUsed = megabytesPtr(&number)
			} else if card.MemoryUsed == nil {
				card.MemoryUsed = megabytesPtr(&number)
			}
		case (strings.Contains(lower, "util") || strings.Contains(lower, "use")) && !strings.Contains(lower, "used"):
			card.UtilPct = floatPtr(&number)
		case strings.Contains(lower, "temp"):
			card.TemperatureC = floatPtr(&number)
		case strings.Contains(lower, "power") && !strings.Contains(lower, "limit"):
			card.PowerW = floatPtr(&number)
		case strings.Contains(lower, "product") || strings.Contains(lower, "name"):
			if text != "" && card.Name == vendor {
				card.Name = text
			}
		}
	})
	if card.MemoryUsed != nil && card.MemoryTotal != nil && *card.MemoryTotal > 0 {
		pct := finiteOrZero(round1(float64(*card.MemoryUsed) / float64(*card.MemoryTotal) * 100))
		card.MemoryPct = &pct
	}
	return &card
}

func flattenJSON(value any, visit func(name string, number float64, text string)) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			flattenJSONNamed(child, key, visit)
		}
	case []any:
		for _, child := range typed {
			flattenJSON(child, visit)
		}
	}
}

func flattenJSONNamed(value any, name string, visit func(name string, number float64, text string)) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			flattenJSONNamed(child, name+"."+key, visit)
		}
	case []any:
		for _, child := range typed {
			flattenJSONNamed(child, name, visit)
		}
	case float64:
		visit(name, typed, "")
	case string:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(typed, "%")), 64); err == nil {
			visit(name, parsed, typed)
		} else {
			visit(name, 0, typed)
		}
	}
}

func parseDCUPids(text string, cards []HostAccelerator) []HostAccelProcess {
	var out []HostAccelProcess
	cardPattern := regexp.MustCompile(`(?i)(?:GPU|Card|Device)\s*\[?(\d+)\]?`)
	pidPattern := regexp.MustCompile(`(?i)\b(?:pid|process)[^0-9]*(\d+)`)
	namePattern := regexp.MustCompile(`(?i)(?:name|process)[^A-Za-z0-9]*([A-Za-z0-9_.+/-]+)`)
	currentCard := 0
	for _, line := range strings.Split(text, "\n") {
		if match := cardPattern.FindStringSubmatch(line); match != nil {
			if idx, err := strconv.Atoi(match[1]); err == nil {
				currentCard = idx
			}
		}
		pidMatch := pidPattern.FindStringSubmatch(line)
		if pidMatch == nil {
			continue
		}
		pid, err := strconv.Atoi(pidMatch[1])
		if err != nil {
			continue
		}
		process := HostAccelProcess{Vendor: "Hygon/AMD", DeviceIndex: currentCard, PID: int32(pid)}
		if len(cards) > 0 {
			name := cards[0].Name
			for _, card := range cards {
				if card.Index == currentCard {
					name = card.Name
				}
			}
			process.DeviceName = name
		}
		if match := namePattern.FindStringSubmatch(line); match != nil && match[1] != "" && !strings.EqualFold(match[1], "pid") {
			process.Name = match[1]
		}
		out = append(out, process)
	}
	return out
}
