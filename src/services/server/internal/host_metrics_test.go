package internal

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHostMetricsServiceResolve(t *testing.T) {
	service := newHostMetricsService(nil)
	ch := make(chan hostDetailsResult, 1)
	service.pending["req-1"] = ch
	service.resolve("req-1", hostDetailsResult{payload: json.RawMessage(`{"ok":true}`)})
	select {
	case result := <-ch:
		if string(result.payload) != `{"ok":true}` {
			t.Fatalf("payload = %s", result.payload)
		}
	case <-time.After(time.Second):
		t.Fatal("pending details request was not resolved")
	}
	if _, ok := service.pending["req-1"]; ok {
		t.Fatal("resolved request stayed pending")
	}
	// An unknown id is a no-op (late connector reply after timeout).
	service.resolve("missing", hostDetailsResult{})
}

func TestHostMetricsStoreLatest(t *testing.T) {
	pool := testStorePool(t)
	ctx := context.Background()
	store := NewStore(pool)
	user, err := store.CreateUser(ctx, "metrics-"+uuid.NewString()+"@example.com", "hash", "Metrics")
	if err != nil {
		t.Fatal(err)
	}
	code, err := store.CreatePairingCode(ctx, user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	host, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Metrics Host", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"schemaVersion":1,"sampledAtUnixMs":123,"cpu":{"usagePct":12.5}}`)
	sampledAt := time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond)
	if err := store.UpsertHostMetrics(ctx, host.ID, sampledAt, 1, payload); err != nil {
		t.Fatal(err)
	}
	rows, err := store.HostMetricsLatest(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := rows[host.ID]
	if !ok {
		t.Fatalf("missing host metrics row: %+v", rows)
	}
	var gotPayload, wantPayload any
	if err := json.Unmarshal(row.Payload, &gotPayload); err != nil {
		t.Fatalf("decode stored payload: %v", err)
	}
	if err := json.Unmarshal(payload, &wantPayload); err != nil {
		t.Fatalf("decode input payload: %v", err)
	}
	if !row.SampledAt.Equal(sampledAt) || !reflect.DeepEqual(gotPayload, wantPayload) {
		t.Fatalf("row = %+v", row)
	}
	// Upsert replaces the single latest row.
	next := []byte(`{"schemaVersion":1,"sampledAtUnixMs":456,"cpu":{"usagePct":50}}`)
	if err := store.UpsertHostMetrics(ctx, host.ID, sampledAt.Add(5*time.Second), 1, next); err != nil {
		t.Fatal(err)
	}
	rows, err = store.HostMetricsLatest(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	var gotNext, wantNext any
	if err := json.Unmarshal(rows[host.ID].Payload, &gotNext); err != nil {
		t.Fatalf("decode replaced payload: %v", err)
	}
	if err := json.Unmarshal(next, &wantNext); err != nil {
		t.Fatalf("decode expected payload: %v", err)
	}
	if !reflect.DeepEqual(gotNext, wantNext) {
		t.Fatalf("upsert did not replace payload: %+v", rows[host.ID])
	}
}
