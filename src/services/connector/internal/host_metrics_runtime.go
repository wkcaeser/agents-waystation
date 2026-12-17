package internal

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const (
	capabilityHostMetrics        = "host.metrics.v1"
	capabilityHostMetricsDetails = "host.metrics.details.v1"
	capabilityHostMetricsDocker  = "host.metrics.docker"
	capabilityHostMetricsNvidia  = "host.metrics.gpu.nvidia"
	capabilityHostMetricsAscend  = "host.metrics.gpu.ascend"
	capabilityHostMetricsDCU     = "host.metrics.gpu.dcu"
)

func newRuntimeHostMetricsCollector(cfg Config) *HostMetricsCollector {
	if cfg.MetricsDisabled {
		return nil
	}
	return NewHostMetricsCollector(cfg.MetricsInterval, cfg.HostRoot)
}

func (r *Runtime) hostMetricsCapabilities() []string {
	if r == nil || r.hostMetrics == nil {
		return nil
	}
	caps := []string{capabilityHostMetrics, capabilityHostMetricsDetails}
	// These capabilities describe optional detail sections. They are declared
	// optimistically because tool availability can change at runtime; collectors
	// degrade to an empty section when the tool/daemon is absent.
	caps = append(caps, capabilityHostMetricsDocker, capabilityHostMetricsNvidia,
		capabilityHostMetricsAscend, capabilityHostMetricsDCU)
	return caps
}

// runHostMetrics publishes one summary immediately and then at the configured
// cadence until the peer connection closes. Frames are best-effort: if the
// outbound queue is saturated, enqueue closes the slow peer and the normal
// reconnect path takes over.
func (r *Runtime) runHostMetrics(ctx context.Context, peer *wsPeer) {
	if r == nil || r.hostMetrics == nil || peer == nil {
		return
	}
	interval := r.hostMetrics.Interval()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-peer.done:
			return
		case <-timer.C:
			summary := r.hostMetrics.Summary(ctx)
			payload, err := json.Marshal(summary)
			if err != nil {
				r.logger.Warn("marshal host metrics", "error", err)
				timer.Reset(interval)
				continue
			}
			peer.enqueue(&waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_HostMetrics{HostMetrics: &waystationv2.HostMetricsFrame{
				HostId: r.state.DeviceID, SampledAtUnixMs: summary.SampledAtMS,
				SchemaVersion: "1", SummaryJson: string(payload), Capabilities: r.hostMetricsCapabilities(),
			}}})
			timer.Reset(interval)
		}
	}
}

// handleHostDetails collects the full view on demand and returns it over the
// same authenticated connection. The request id is echoed by the frame.
func (r *Runtime) handleHostDetails(ctx context.Context, peer *wsPeer, requestID string, request *waystationv2.HostDetailsRequest) {
	if r == nil || r.hostMetrics == nil || peer == nil || request == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-peer.done:
		return
	default:
	}
	maxItems := int(request.GetMaxItems())
	if maxItems <= 0 || maxItems > 500 {
		maxItems = 200
	}
	details := r.hostMetrics.Details(ctx, maxItems)
	payload, err := json.Marshal(details)
	result := &waystationv2.HostDetailsResult{SampledAtUnixMs: details.SampledAtMS}
	if err != nil {
		result.ErrorCode = "marshal_failed"
		result.ErrorMessage = strings.TrimSpace(err.Error())
	} else {
		result.DetailsJson = string(payload)
	}
	peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID, Body: &waystationv2.ConnectorFrame_HostDetails{HostDetails: result}})
}
