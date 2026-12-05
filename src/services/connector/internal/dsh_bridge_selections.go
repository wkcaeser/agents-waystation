package internal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// A DSH session cannot be created without a model and a permission preset: the
// plugin rejects createAndStartSession with INVALID_PARAMS rather than guessing,
// because both choices spend the user's quota and widen what an agent may touch.
//
// Waystation's DSH Bridge path has no model picker (the catalog belongs to DSH
// and the bridge publishes no "remembered" selection), so it resolves defaults
// from the plugin's own catalogs: the first enabled model, and for permission
// the narrowest preset that still runs a normal turn. An explicitly requested
// permission wins when the catalog offers it. Everything is cached briefly and
// nothing is invented when the catalogs cannot be read.

const (
	dshBridgeSelectionMaxAge = 30 * time.Second

	// Selection IDs are the plugin's canonical encoding:
	// `dsh:model:` + base64url(JSON [provider, model, effort|null]) and
	// `dsh:permission:` + base64url(preset). Re-implementing them is deliberate:
	// the encoding is part of the published bridge contract, and anything else is
	// rejected before the session exists.
	dshBridgeModelPrefix      = "dsh:model:"
	dshBridgePermissionPrefix = "dsh:permission:"
)

type dshBridgeCatalogEntry struct {
	ID          string `json:"id"`
	SelectionID string `json:"selectionId"`
	Enabled     bool   `json:"enabled"`
	Metadata    struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Preset   string `json:"preset"`
	} `json:"metadata"`
}

// dshBridgeSelections is the create-time default resolved from the plugin.
// presets maps a permission preset name to its canonical selection ID.
type dshBridgeSelections struct {
	model     string
	presets   map[string]string
	preferred string
	readAt    time.Time
}

// defaultFor returns the selections createAndStartSession needs. An unknown
// explicit permission falls back to the narrow default rather than failing the
// create with a protocol error the user cannot act on.
func (t *dshBridgeTransport) dshBridgeDefaultSelections(ctx context.Context, permission string) map[string]string {
	resolved := t.dshBridgeSelectionCatalog(ctx)
	selections := map[string]string{}
	if resolved.model != "" {
		selections["model"] = resolved.model
	}
	if permission = strings.TrimSpace(permission); permission != "" {
		if selection, ok := resolved.presets[permission]; ok {
			selections["permission"] = selection
			return selections
		}
		// The catalog could not be read at all; send the canonical encoding and
		// let the plugin answer. A readable catalog that lacks the preset means
		// the caller asked for something DSH does not offer: use the default.
		if len(resolved.presets) == 0 {
			selections["permission"] = dshBridgePermissionSelection(permission)
			return selections
		}
	}
	if resolved.preferred != "" {
		selections["permission"] = resolved.preferred
	}
	return selections
}

// dshBridgeSelectionCatalog caches the two catalog reads. A failed read is
// cached too: a plugin that cannot list models will not manage it a second
// later, and the create error is the honest signal.
func (t *dshBridgeTransport) dshBridgeSelectionCatalog(ctx context.Context) dshBridgeSelections {
	t.selectionMu.Lock()
	defer t.selectionMu.Unlock()
	if !t.selection.readAt.IsZero() && time.Since(t.selection.readAt) < dshBridgeSelectionMaxAge {
		return t.selection
	}
	resolved := dshBridgeSelections{readAt: time.Now(), presets: map[string]string{}}
	models, permissions, ok := t.readDSHBridgeCatalog(ctx)
	if ok {
		resolved.model = firstEnabledModelSelection(models)
		resolved.presets, resolved.preferred = permissionPresets(permissions)
	}
	t.selection = resolved
	return resolved
}

// readDSHBridgeCatalog reads both catalogs. A missing model catalog is fatal to
// the answer; a missing permission catalog only removes the permission default.
func (t *dshBridgeTransport) readDSHBridgeCatalog(ctx context.Context) (models, permissions []dshBridgeCatalogEntry, ok bool) {
	timeout := t.options.requestTimeout
	if timeout <= 0 || timeout > dshBridgeProbeTimeout {
		timeout = dshBridgeProbeTimeout
	}
	rawModels, err := t.callUnary(ctx, "listModels", map[string]any{}, timeout)
	if err != nil {
		return nil, nil, false
	}
	var modelCatalog struct {
		Models []dshBridgeCatalogEntry `json:"models"`
	}
	if err := json.Unmarshal(rawModels, &modelCatalog); err != nil {
		return nil, nil, false
	}
	models, ok = modelCatalog.Models, true
	rawPermissions, err := t.callUnary(ctx, "listPermissions", map[string]any{}, timeout)
	if err != nil {
		return models, nil, ok
	}
	var permissionCatalog struct {
		Permissions []dshBridgeCatalogEntry `json:"permissions"`
	}
	if err := json.Unmarshal(rawPermissions, &permissionCatalog); err == nil {
		permissions = permissionCatalog.Permissions
	}
	return models, permissions, ok
}

// firstEnabledModelSelection is deterministic on purpose: the same DSH
// configuration must produce the same default session model, so a user can
// predict what a new session will use.
func firstEnabledModelSelection(models []dshBridgeCatalogEntry) string {
	for _, entry := range models {
		if entry.Enabled && strings.HasPrefix(entry.SelectionID, dshBridgeModelPrefix) {
			return entry.SelectionID
		}
	}
	return ""
}

// permissionPresets maps the presets DSH offers and picks a default that never
// widens access on its own: danger-full-access is only used when the caller
// named it.
func permissionPresets(permissions []dshBridgeCatalogEntry) (map[string]string, string) {
	available := map[string]string{}
	var order []string
	for _, entry := range permissions {
		preset := strings.TrimSpace(entry.Metadata.Preset)
		if !entry.Enabled || preset == "" || preset == "custom" {
			continue
		}
		if !strings.HasPrefix(entry.SelectionID, dshBridgePermissionPrefix) {
			continue
		}
		if _, seen := available[preset]; seen {
			continue
		}
		available[preset] = entry.SelectionID
		order = append(order, preset)
	}
	for _, wanted := range []string{"workspace-write", "read-only"} {
		if selection, ok := available[wanted]; ok {
			return available, selection
		}
	}
	for _, preset := range order {
		if preset == "danger-full-access" {
			continue
		}
		return available, available[preset]
	}
	return available, ""
}

func dshBridgePermissionSelection(preset string) string {
	return dshBridgePermissionPrefix + base64.RawURLEncoding.EncodeToString([]byte(preset))
}
