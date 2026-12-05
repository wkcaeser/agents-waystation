package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

type dockerCLI func(ctx context.Context, name string, args ...string) ([]byte, error)

func collectHostDocker(ctx context.Context, maxItems int) HostDockerInfo {
	return collectHostDockerWith(ctx, runMetricsCommand, maxItems)
}

// collectHostDockerWith reads containers, live stats and images through the
// Docker CLI. All calls are read-only and time-bound; a missing daemon yields
// Available=false instead of failing the whole detail response.
func collectHostDockerWith(ctx context.Context, cli dockerCLI, maxItems int) HostDockerInfo {
	out := HostDockerInfo{Containers: []HostDockerContainer{}, Images: []HostDockerImage{}}
	if cli == nil {
		cli = runMetricsCommand
	}
	psOut, err := cli(ctx, "docker", "ps", "-a", "--no-trunc", "--format", "{{json .}}")
	if err != nil {
		out.Error = dockerError(err)
		return out
	}
	out.Available = true
	stats := map[string]map[string]any{}
	if statsOut, err := cli(ctx, "docker", "stats", "--no-stream", "--format", "{{json .}}"); err == nil {
		for _, line := range splitJSONLines(statsOut) {
			var item map[string]any
			if json.Unmarshal(line, &item) == nil {
				stats[stringValue(item["ID"])] = item
				stats[stringValue(item["Name"])] = item
			}
		}
	}
	for _, line := range splitJSONLines(psOut) {
		var item map[string]any
		if json.Unmarshal(line, &item) != nil {
			continue
		}
		container := HostDockerContainer{
			ID:        stringValue(item["ID"]),
			Name:      stringValue(item["Names"]),
			Image:     stringValue(item["Image"]),
			State:     stringValue(item["State"]),
			Status:    stringValue(item["Status"]),
			Ports:     stringValue(item["Ports"]),
			CreatedAt: stringValue(item["CreatedAt"]),
		}
		stat := stats[container.ID]
		if stat == nil {
			stat = stats[container.Name]
		}
		if stat != nil {
			container.CPUPct = parsePercent(stringValue(stat["CPUPerc"]))
			container.MemoryUsed = stringValue(stat["MemUsage"])
			container.MemoryPct = parsePercent(stringValue(stat["MemPerc"]))
			container.PIDs = stringValue(stat["PIDs"])
		}
		out.Containers = append(out.Containers, container)
		if len(out.Containers) >= maxItems {
			break
		}
	}
	if imagesOut, err := cli(ctx, "docker", "images", "--format", "{{json .}}"); err == nil {
		for _, line := range splitJSONLines(imagesOut) {
			var item map[string]any
			if json.Unmarshal(line, &item) != nil {
				continue
			}
			out.Images = append(out.Images, HostDockerImage{
				ID: stringValue(item["ID"]), Repository: stringValue(item["Repository"]),
				Tag: stringValue(item["Tag"]), Size: stringValue(item["Size"]),
				CreatedAt: stringValue(item["CreatedAt"]),
			})
			if len(out.Images) >= maxItems {
				break
			}
		}
	}
	return out
}

func splitJSONLines(data []byte) [][]byte {
	var out [][]byte
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, []byte(line))
	}
	return out
}

func dockerError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if strings.Contains(msg, "executable file not found") || strings.Contains(msg, "not found") {
		return "docker CLI is not installed"
	}
	if strings.Contains(msg, "Cannot connect to the Docker daemon") || strings.Contains(msg, "permission denied") {
		return "docker daemon is not reachable"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "docker command timed out"
	}
	return truncateString(msg, 200)
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

func parsePercent(value string) float64 {
	value = strings.TrimSpace(strings.TrimSuffix(value, "%"))
	f, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0
	}
	return finiteOrZero(round1(f))
}
