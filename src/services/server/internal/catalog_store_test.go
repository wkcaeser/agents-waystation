package internal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestHarnessCatalogRoundTrip(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "catalog-"+strings.ReplaceAll(uuid.NewString(), "-", "")+"@example.com", "hash", "Catalog Test")
	if err != nil {
		t.Fatal(err)
	}
	code, err := store.CreatePairingCode(ctx, user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	host, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Host", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	harnessID := uuid.NewString()
	catalog := `{"revision":"codex-test-1","defaults":{"model":"deepseek-v4.1-flash","permissionMode":"workspace-write"},"fields":{"model":{"type":"select","options":[{"value":"deepseek-v4.1-flash","label":"DeepSeek V4.1 Flash"}]}},"capabilities":{"create":true}}`
	if _, err := store.UpsertHarnesses(ctx, user.ID, host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: harnessID, Kind: "codex", Entry: "codex-cli", DisplayName: "Codex CLI", Version: "codex-cli 0.167.0",
		Enabled: true, SyncPolicy: "on_open", CatalogJson: catalog, ConfigRevision: "codex-test-1",
	}}); err != nil {
		t.Fatal(err)
	}
	hosts, err := store.ListHosts(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || len(hosts[0].Harnesses) != 1 {
		t.Fatalf("hosts = %#v", hosts)
	}
	got := hosts[0].Harnesses[0]
	if got.ConfigRevision != "codex-test-1" {
		t.Fatalf("config revision = %q", got.ConfigRevision)
	}
	if got.Entry != "codex-cli" {
		t.Fatalf("entry = %q", got.Entry)
	}
	var left, right any
	if err := json.Unmarshal(got.Catalog, &left); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(catalog), &right); err != nil {
		t.Fatal(err)
	}
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	if string(leftJSON) != string(rightJSON) {
		t.Fatalf("catalog mismatch: %s != %s", leftJSON, rightJSON)
	}

	if _, err := store.UpsertHarnesses(ctx, user.ID, host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: harnessID, Kind: "codex", DisplayName: "Codex CLI", Enabled: true, CatalogJson: "not-json",
	}}); err != nil {
		t.Fatal(err)
	}
	hosts, err = store.ListHosts(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(hosts[0].Harnesses[0].Catalog) != "{}" {
		t.Fatalf("invalid catalog was not normalized: %s", hosts[0].Harnesses[0].Catalog)
	}
	// Legacy connectors omit entry; the stored value must stay an empty string
	// rather than being derived from kind.
	if hosts[0].Harnesses[0].Entry != "" {
		t.Fatalf("legacy entry = %q, want empty", hosts[0].Harnesses[0].Entry)
	}
}
