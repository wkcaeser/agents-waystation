package internal

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
)

// ACPManager owns all configured ACP agents for one Connector process. It is a
// thin fan-out layer: each ACPAdapter owns one process, one window of WTP
// items, and one capability set so failures cannot leak across agents.
type ACPManager struct {
	adapters  []*ACPAdapter
	byName    map[string]*ACPAdapter
	byHarness map[string]*ACPAdapter
}

func NewACPManager(agents []ACPAgentConfig, opts ACPAdapterOptions) (*ACPManager, error) {
	manager := &ACPManager{byName: map[string]*ACPAdapter{}, byHarness: map[string]*ACPAdapter{}}
	seenRoots := map[string]struct{}{}
	for _, agent := range agents {
		if !agent.IsEnabled() {
			continue
		}
		adapter, err := NewACPAdapter(agent, opts)
		if err != nil {
			_ = manager.Close()
			return nil, err
		}
		rootHint := adapter.RootHint()
		if _, duplicate := seenRoots[rootHint]; duplicate {
			_ = manager.Close()
			return nil, errors.New("two ACP agents resolve to the same (kind, root_hint): " + rootHint)
		}
		seenRoots[rootHint] = struct{}{}
		manager.adapters = append(manager.adapters, adapter)
		manager.byName[agent.Name] = adapter
		manager.byHarness[adapter.harnessID()] = adapter
	}
	return manager, nil
}

// LoadACPManager is the config-file entry point used by the runtime.
func LoadACPManager(cfg Config, opts ACPAdapterOptions) (*ACPManager, error) {
	agents, err := LoadConfiguredACPAgents(cfg)
	if err != nil {
		return nil, err
	}
	if opts.DeviceID == "" {
		opts.DeviceID = cfg.DeviceID
	}
	if len(opts.WorkspaceRoots) == 0 {
		opts.WorkspaceRoots = cfg.WorkspaceRoots
	}
	return NewACPManager(agents, opts)
}

func (m *ACPManager) Adapters() []*ACPAdapter {
	if m == nil {
		return nil
	}
	return append([]*ACPAdapter(nil), m.adapters...)
}

func (m *ACPManager) AdapterByName(name string) *ACPAdapter {
	if m == nil {
		return nil
	}
	return m.byName[name]
}

func (m *ACPManager) AdapterForHarness(harnessID string) *ACPAdapter {
	if m == nil {
		return nil
	}
	return m.byHarness[strings.TrimSpace(harnessID)]
}

func (m *ACPManager) AdapterForSession(sessionID string) *ACPAdapter {
	if m == nil {
		return nil
	}
	for _, adapter := range m.adapters {
		if adapter.SessionByWTP(sessionID) != nil {
			return adapter
		}
	}
	return nil
}

// Scan probes every agent and returns one descriptor per agent plus the
// sessions currently known locally. The first session/list page is fetched for
// agents that advertise it; pagination state is intentionally left to the
// adapter/runtime follow-up rather than pretending the registry is complete.
func (m *ACPManager) Scan(ctx context.Context) (ScanResult, error) {
	result := ScanResult{ByID: map[string]*ParsedSession{}}
	if m == nil {
		return result, nil
	}
	for _, adapter := range m.adapters {
		descriptor := adapter.Probe(ctx)
		result.Harnesses = append(result.Harnesses, descriptor)
		listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		sessions, _, err := adapter.ListSessions(listCtx, "")
		cancel()
		if err != nil {
			adapter.logger.Warn("ACP session discovery failed; keeping local registry", "agent", adapter.cfg.Name, "error", err)
			sessions = adapter.Sessions()
		}
		for _, session := range sessions {
			if session == nil {
				continue
			}
			if _, duplicate := result.ByID[session.SessionID]; duplicate {
				continue
			}
			result.ByID[session.SessionID] = session
			result.Sessions = append(result.Sessions, session)
		}
	}
	if len(result.Harnesses) > 0 {
		result.Harness = result.Harnesses[0]
	}
	sort.SliceStable(result.Sessions, func(i, j int) bool { return result.Sessions[i].UpdatedAtMS > result.Sessions[j].UpdatedAtMS })
	return result, nil
}

func (m *ACPManager) Descriptors(ctx context.Context) []*HarnessDescriptor {
	if m == nil {
		return nil
	}
	out := make([]*HarnessDescriptor, 0, len(m.adapters))
	for _, adapter := range m.adapters {
		out = append(out, adapter.Probe(ctx))
	}
	return out
}

func (m *ACPManager) Close() error {
	if m == nil {
		return nil
	}
	var firstErr error
	for _, adapter := range m.adapters {
		if err := adapter.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
