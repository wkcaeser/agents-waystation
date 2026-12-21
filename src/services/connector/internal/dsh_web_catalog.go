package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

const dshWebCatalogMaxAge = 30 * time.Second

// dshWebCatalog returns the live DSH Web model catalog, caching both success
// and failure briefly so a down DSH Web never adds a probe to every scan.
func (r *Runtime) dshWebCatalog(ctx context.Context, force bool) (*dshWebModelCatalog, error) {
	if r.dshWeb == nil {
		return nil, errors.New("DSH Web is not configured")
	}
	r.dshWebMu.Lock()
	if !force && !r.dshWebCatalogAt.IsZero() && time.Since(r.dshWebCatalogAt) < dshWebCatalogMaxAge {
		catalog, err := r.dshWebCatalogCache, r.dshWebCatalogErr
		r.dshWebMu.Unlock()
		return catalog, err
	}
	r.dshWebMu.Unlock()
	callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	catalog, err := r.dshWeb.modelCatalog(callCtx)
	cancel()
	r.dshWebMu.Lock()
	r.dshWebCatalogCache, r.dshWebCatalogErr, r.dshWebCatalogAt = catalog, err, time.Now()
	r.dshWebMu.Unlock()
	if err != nil {
		return nil, err
	}
	return catalog, nil
}

func (r *Runtime) dshWebAvailable(ctx context.Context) bool {
	catalog, err := r.dshWebCatalog(ctx, false)
	return err == nil && catalog != nil && len(catalog.Groups) > 0
}

// enrichDSHWebCatalog folds the live DSH Web model catalog into the DSH
// Harness descriptor. Headless alone can only select a permission preset; DSH
// Web owns the session controller and can select model/effort, so it also
// makes create/send/interrupt/resume available when headless credentials are
// missing.
func (r *Runtime) enrichDSHWebCatalog(ctx context.Context, scan *ScanResult) {
	if scan == nil || r.dshWeb == nil {
		return
	}
	catalog, err := r.dshWebCatalog(ctx, false)
	if err != nil || catalog == nil || len(catalog.Groups) == 0 {
		return
	}
	harness := harnessByKind(*scan, "dsh")
	if harness == nil {
		return
	}
	var parsed harnessCatalog
	if err := json.Unmarshal([]byte(harness.GetCatalogJson()), &parsed); err != nil {
		return
	}
	if parsed.Fields == nil {
		parsed.Fields = map[string]catalogField{}
	}
	if parsed.Defaults == nil {
		parsed.Defaults = map[string]string{}
	}
	if parsed.Capabilities == nil {
		parsed.Capabilities = map[string]bool{}
	}
	models := make([]catalogOption, 0)
	efforts := map[string]catalogOption{}
	for _, group := range catalog.Groups {
		for _, model := range group.Models {
			option := catalogOption{
				Value: model.ID, Label: group.Name + " · " + model.Name,
				Description: model.Description,
			}
			if model.Reasoning != nil {
				option.DefaultReasoningEffort = model.Reasoning.DefaultEffort
				for _, effort := range model.Reasoning.Efforts {
					option.ReasoningEfforts = append(option.ReasoningEfforts, effort.ID)
					if _, seen := efforts[effort.ID]; !seen {
						efforts[effort.ID] = catalogOption{Value: effort.ID, Label: effort.Name, Description: effort.Description}
					}
				}
			}
			models = append(models, option)
		}
	}
	if len(models) == 0 {
		return
	}
	effortOptions := make([]catalogOption, 0, len(efforts))
	for _, option := range efforts {
		effortOptions = append(effortOptions, option)
	}
	sort.SliceStable(effortOptions, func(i, j int) bool {
		left, lok := reasoningOrder[effortOptions[i].Value]
		right, rok := reasoningOrder[effortOptions[j].Value]
		if lok && rok {
			return left < right
		}
		if lok != rok {
			return lok
		}
		return effortOptions[i].Value < effortOptions[j].Value
	})
	parsed.Fields["model"] = catalogField{Type: "select", Label: "Model", Options: models}
	parsed.Fields["reasoningEffort"] = catalogField{Type: "select", Label: "Reasoning effort", Options: effortOptions}
	defaultModel := strings.TrimSpace(catalog.Default.Model)
	if defaultModel == "" {
		defaultModel = models[0].Value
	}
	parsed.Defaults["model"] = defaultModel
	if strings.TrimSpace(catalog.Default.ReasoningEffort) != "" {
		parsed.Defaults["reasoningEffort"] = catalog.Default.ReasoningEffort
	}
	webCapabilities := []string{"create", "send", "interrupt", "resume", "selection", "steer"}
	if r.dshBridge != nil {
		// The configured Desktop Bridge owns DSH prompts. Stop is available
		// through its interruptSession RPC, but there is still no steer RPC, so
		// do not re-advertise steer that the scanner withheld.
		webCapabilities = []string{"create", "send", "interrupt", "resume", "selection"}
	}
	for _, capability := range webCapabilities {
		parsed.Capabilities[capability] = true
	}
	encodedCatalog, _ := json.Marshal(catalog)
	sum := sha256.Sum256(append(encodedCatalog, []byte(r.dshWeb.baseURL)...))
	revision := "dsh-web-" + hex.EncodeToString(sum[:6])
	if base := strings.TrimSpace(parsed.Revision); base != "" {
		revision = base + "-web-" + hex.EncodeToString(sum[:6])
	}
	parsed.Revision = revision
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return
	}
	harness.CatalogJson = string(encoded)
	harness.ConfigRevision = revision
	for _, capability := range webCapabilities {
		if !containsString(harness.GetCapabilities(), capability) {
			harness.Capabilities = append(harness.Capabilities, capability)
		}
	}
}
