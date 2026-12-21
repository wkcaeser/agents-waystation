package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func pairTestHost(t *testing.T, store *Store, userID, name, hostname string) Device {
	t.Helper()
	ctx := context.Background()
	code, err := store.CreatePairingCode(ctx, userID, time.Minute)
	if err != nil {
		t.Fatalf("create pairing code: %v", err)
	}
	device, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), name, hostname, "linux", "test", "desktop")
	if err != nil {
		t.Fatalf("pair host: %v", err)
	}
	return device
}

func upsertTestHarness(t *testing.T, store *Store, userID, hostID, kind, displayName string, enabled bool) string {
	t.Helper()
	key := uuid.NewString()
	stored, err := store.UpsertHarnesses(context.Background(), userID, hostID, []*waystationv2.HarnessDescriptor{{
		HarnessId: key, Kind: kind, DisplayName: displayName, Enabled: enabled, SyncPolicy: "on_open",
	}})
	if err != nil {
		t.Fatalf("upsert harness: %v", err)
	}
	id := stored[key]
	if id == "" {
		t.Fatalf("harness %s was not stored", kind)
	}
	return id
}

type seededSessionRow struct {
	ID              string
	UserID          string
	HostID          string
	HarnessID       string
	NativeSessionID string
	Title           string
	Cwd             string
	NativeUpdatedAt *time.Time
	UpdatedAt       time.Time
	ArchivedAt      *time.Time
}

func insertSeededSession(t *testing.T, pool *pgxpool.Pool, row seededSessionRow) {
	t.Helper()
	if row.ID == "" {
		row.ID = uuid.NewString()
	}
	if row.UpdatedAt.IsZero() {
		row.UpdatedAt = time.Now().UTC()
	}
	_, err := pool.Exec(context.Background(), `INSERT INTO agent_sessions
		(id,user_id,host_id,harness_id,native_session_id,title,cwd,native_updated_at,updated_at,archived_at,source_state)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'available')`,
		row.ID, row.UserID, row.HostID, row.HarnessID, row.NativeSessionID, row.Title, row.Cwd, row.NativeUpdatedAt, row.UpdatedAt, row.ArchivedAt)
	if err != nil {
		t.Fatalf("insert seeded session %s: %v", row.ID, err)
	}
}

type sessionSearchFixture struct {
	store     *Store
	pool      *pgxpool.Pool
	user      User
	other     User
	host      Device
	host2     Device
	otherHost Device
}

// newSessionSearchFixture builds two accounts with hosts, enabled/disabled
// harnesses and sessions whose title/cwd/native id/harness/host metadata cover
// the search fields, including LIKE metacharacters and archived/disabled rows.
func newSessionSearchFixture(t *testing.T) sessionSearchFixture {
	t.Helper()
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "search-"+uuid.NewString()+"@example.com", "hash", "Search User")
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.CreateUser(ctx, "search-other-"+uuid.NewString()+"@example.com", "hash", "Other User")
	if err != nil {
		t.Fatal(err)
	}
	fx := sessionSearchFixture{
		store: store, pool: pool, user: user, other: other,
		host:      pairTestHost(t, store, user.ID, "Build Mac", "build-mac.local"),
		host2:     pairTestHost(t, store, user.ID, "Second Host", "second-host.local"),
		otherHost: pairTestHost(t, store, other.ID, "Other Host", "other-host.local"),
	}
	claudeID := upsertTestHarness(t, store, user.ID, fx.host.ID, "claude", "Claude Code", true)
	codexID := upsertTestHarness(t, store, user.ID, fx.host.ID, "codex", "Codex CLI", true)
	disabledID := upsertTestHarness(t, store, user.ID, fx.host.ID, "opencode", "Disabled Harness", false)
	codex2ID := upsertTestHarness(t, store, user.ID, fx.host2.ID, "codex", "Codex CLI", true)
	otherHarnessID := upsertTestHarness(t, store, other.ID, fx.otherHost.ID, "claude", "Claude Code", true)

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.AddDate(0, 0, 1)
	t3 := t1.AddDate(0, 0, 2)
	t4 := t1.AddDate(0, 0, 3)
	t5 := t1.AddDate(0, 0, 4)
	t6 := t1.AddDate(0, 0, 5)
	t7 := t1.AddDate(0, 0, 6)
	t8 := t1.AddDate(0, 0, 7)
	t9 := t1.AddDate(0, 0, 8)
	t12 := t1.AddDate(0, 1, 0)

	rows := []seededSessionRow{
		{ID: "s1", UserID: user.ID, HostID: fx.host.ID, HarnessID: claudeID, NativeSessionID: "native-alpha-1", Title: "Fix Postgres Search Bugs", Cwd: "/srv/projects/waystation", NativeUpdatedAt: &t3, UpdatedAt: t12},
		{ID: "s2", UserID: user.ID, HostID: fx.host.ID, HarnessID: codexID, NativeSessionID: "native-beta-2", Title: "Quarterly Report", Cwd: "/home/user/Reports", NativeUpdatedAt: &t2, UpdatedAt: t9},
		{ID: "s3", UserID: user.ID, HostID: fx.host.ID, HarnessID: claudeID, NativeSessionID: "native-archived-3", Title: "Fix Postgres Archived", Cwd: "/tmp/archive", NativeUpdatedAt: &t5, UpdatedAt: t8, ArchivedAt: &t1},
		{ID: "s4", UserID: user.ID, HostID: fx.host.ID, HarnessID: disabledID, NativeSessionID: "native-disabled-4", Title: "Fix Postgres Disabled", Cwd: "/tmp/disabled", NativeUpdatedAt: &t6, UpdatedAt: t7},
		{ID: "s5", UserID: other.ID, HostID: fx.otherHost.ID, HarnessID: otherHarnessID, NativeSessionID: "native-other-5", Title: "Fix Postgres Other", Cwd: "/tmp/other", NativeUpdatedAt: &t7, UpdatedAt: t6},
		{ID: "s6", UserID: user.ID, HostID: fx.host.ID, HarnessID: claudeID, NativeSessionID: "native-gamma-6", Title: "literal 100% under_score", Cwd: "/tmp/literal", NativeUpdatedAt: &t1, UpdatedAt: t5},
		{ID: "s7", UserID: user.ID, HostID: fx.host.ID, HarnessID: claudeID, NativeSessionID: "native-delta-7", Title: `back\slash path`, Cwd: `/tmp/back\slash`, NativeUpdatedAt: &t1, UpdatedAt: t4},
		{ID: "s8", UserID: user.ID, HostID: fx.host2.ID, HarnessID: codex2ID, NativeSessionID: "native-epsilon-8", Title: "Fix Postgres Second Host", Cwd: "/srv/second", NativeUpdatedAt: &t2, UpdatedAt: t3},
	}
	for _, row := range rows {
		insertSeededSession(t, pool, row)
	}
	return fx
}

func sessionIDs(t *testing.T, store *Store, userID, hostID, query string) []string {
	t.Helper()
	views, _, err := store.ListSessions(context.Background(), userID, hostID, query, 100, "")
	if err != nil {
		t.Fatalf("ListSessions(%q): %v", query, err)
	}
	ids := make([]string, len(views))
	for i, view := range views {
		ids[i] = view.ID
	}
	return ids
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

func TestSessionSearchMatchesMetadataAndExcludesArchivedDisabledAndOtherUsers(t *testing.T) {
	fx := newSessionSearchFixture(t)
	ctx := context.Background()
	tests := []struct {
		name   string
		query  string
		hostID string
		want   []string
	}{
		{name: "title case-insensitive", query: "POSTGRES", want: []string{"s1", "s8"}},
		{name: "cwd", query: "waystation", want: []string{"s1"}},
		{name: "native session id", query: "beta-2", want: []string{"s2"}},
		{name: "harness kind", query: "codex", want: []string{"s2", "s8"}},
		{name: "harness display name", query: "claude code", want: []string{"s1", "s6", "s7"}},
		{name: "host name", query: "build mac", want: []string{"s1", "s2", "s6", "s7"}},
		{name: "host hostname", query: "build-mac.local", want: []string{"s1", "s2", "s6", "s7"}},
		{name: "host filter plus query", query: "postgres", hostID: fx.host.ID, want: []string{"s1"}},
		{name: "host filter alone", hostID: fx.host2.ID, want: []string{"s8"}},
		{name: "foreign host filter leaks nothing", hostID: fx.otherHost.ID, want: []string{}},
		{name: "percent escaped", query: "100%", want: []string{"s6"}},
		{name: "bare percent is literal", query: "%", want: []string{"s6"}},
		{name: "bare underscore is literal", query: "_", want: []string{"s6"}},
		{name: "backslash escaped", query: `\`, want: []string{"s7"}},
		{name: "archived excluded", query: "Archived", want: []string{}},
		{name: "disabled harness excluded", query: "Disabled", want: []string{}},
		{name: "other account invisible", query: "Other", want: []string{}},
		{name: "no match", query: "no-such-session-xyzzy", want: []string{}},
		{name: "empty query lists active enabled sessions", query: "", want: []string{"s1", "s2", "s6", "s7", "s8"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := sessionIDs(t, fx.store, fx.user.ID, test.hostID, test.query)
			if !reflect.DeepEqual(sortedStrings(got), sortedStrings(test.want)) {
				t.Fatalf("search %q host %q = %v, want %v", test.query, test.hostID, got, test.want)
			}
		})
	}

	// The other account sees its own matching session and never the first
	// account's sessions.
	otherIDs := sessionIDs(t, fx.store, fx.other.ID, "", "postgres")
	if !reflect.DeepEqual(sortedStrings(otherIDs), []string{"s5"}) {
		t.Fatalf("other account search = %v, want [s5]", otherIDs)
	}
	if got := sessionIDs(t, fx.store, fx.other.ID, fx.host.ID, ""); len(got) != 0 {
		t.Fatalf("other account on foreign host = %v, want none", got)
	}

	// Malformed cursors are rejected, never treated as a fresh page.
	if _, _, err := fx.store.ListSessions(ctx, fx.user.ID, "", "", 10, "not-a-cursor"); err != ErrInvalidCursor {
		t.Fatalf("invalid cursor error = %v, want ErrInvalidCursor", err)
	}
}

func expectedSessionOrder(rows []seededSessionRow) []string {
	ordered := append([]seededSessionRow(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		switch {
		case a.NativeUpdatedAt != nil && b.NativeUpdatedAt != nil:
			if !a.NativeUpdatedAt.Equal(*b.NativeUpdatedAt) {
				return a.NativeUpdatedAt.After(*b.NativeUpdatedAt)
			}
		case a.NativeUpdatedAt != nil:
			return true
		case b.NativeUpdatedAt != nil:
			return false
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return a.ID > b.ID
	})
	ids := make([]string, len(ordered))
	for i, row := range ordered {
		ids[i] = row.ID
	}
	return ids
}

func TestSessionKeysetPaginationIsStableAcrossNullNativeUpdatedAtAndTies(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "pages-"+uuid.NewString()+"@example.com", "hash", "Pages")
	if err != nil {
		t.Fatal(err)
	}
	host := pairTestHost(t, store, user.ID, "Host", "host.local")
	harnessID := upsertTestHarness(t, store, user.ID, host.ID, "codex", "Codex", true)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	native := func(day int) *time.Time {
		value := base.AddDate(0, 0, day)
		return &value
	}
	rows := []seededSessionRow{
		{ID: "s-a", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "na", Title: "A", NativeUpdatedAt: native(5), UpdatedAt: base.AddDate(0, 1, 2)},
		{ID: "s-b", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "nb", Title: "B", NativeUpdatedAt: native(5), UpdatedAt: base.AddDate(0, 1, 2)},
		{ID: "s-c", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "nc", Title: "C", NativeUpdatedAt: native(5), UpdatedAt: base.AddDate(0, 1, 3)},
		{ID: "s-d", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "nd", Title: "D", NativeUpdatedAt: native(4), UpdatedAt: base.AddDate(0, 1, 5)},
		{ID: "s-e", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "ne", Title: "E", NativeUpdatedAt: native(4), UpdatedAt: base.AddDate(0, 1, 4)},
		{ID: "s-f", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "nf", Title: "F", NativeUpdatedAt: nil, UpdatedAt: base.AddDate(0, 1, 6)},
		{ID: "s-g", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "ng", Title: "G", NativeUpdatedAt: nil, UpdatedAt: base.AddDate(0, 1, 6)},
		{ID: "s-h", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "nh", Title: "H", NativeUpdatedAt: nil, UpdatedAt: base.AddDate(0, 1, 5)},
		{ID: "s-i", UserID: user.ID, HostID: host.ID, HarnessID: harnessID, NativeSessionID: "ni", Title: "I", NativeUpdatedAt: native(6), UpdatedAt: base},
	}
	for _, row := range rows {
		insertSeededSession(t, pool, row)
	}
	want := expectedSessionOrder(rows)
	if len(want) != len(rows) {
		t.Fatalf("expected order length = %d", len(want))
	}

	for _, limit := range []int{1, 2, 3, 4, 5, 9, 20} {
		var got []string
		cursor := ""
		for page := 0; page < 50; page++ {
			views, next, err := store.ListSessions(ctx, user.ID, "", "", limit, cursor)
			if err != nil {
				t.Fatalf("limit %d page %d: %v", limit, page, err)
			}
			for _, view := range views {
				got = append(got, view.ID)
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d pagination order = %v, want %v", limit, got, want)
		}
	}
}

func TestSessionKeysetPaginationSurvivesIdenticalCatalogRescan(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "rescan-"+uuid.NewString()+"@example.com", "hash", "Rescan")
	if err != nil {
		t.Fatal(err)
	}
	host := pairTestHost(t, store, user.ID, "Host", "host.local")
	harnessID := upsertTestHarness(t, store, user.ID, host.ID, "codex", "Codex", true)
	nativeMS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	sessions := []*waystationv2.SessionSummary{
		{SessionId: "a", HarnessId: "key", NativeSessionId: "native-a", Title: "First", UpdatedAtUnixMs: nativeMS, SourceState: "available", Model: "model-a"},
		{SessionId: "b", HarnessId: "key", NativeSessionId: "native-b", Title: "Second", UpdatedAtUnixMs: nativeMS, SourceState: "available"},
	}
	upsert := func() {
		t.Helper()
		if err := store.UpsertSessions(ctx, user.ID, host.ID, map[string]string{"key": harnessID}, sessions); err != nil {
			t.Fatal(err)
		}
	}
	upsert()
	// Use deterministic old ingestion times rather than sleep for the rescan
	// to receive a strictly later database timestamp.
	if _, err := pool.Exec(ctx, `UPDATE agent_sessions SET updated_at='2026-01-01T00:00:00Z' WHERE host_id=$1`, host.ID); err != nil {
		t.Fatal(err)
	}
	first, cursor, err := store.ListSessions(ctx, user.ID, host.ID, "", 1, "")
	if err != nil || cursor == "" || len(first) != 1 || first[0].ID != "b" {
		t.Fatalf("first page = %v, cursor %q, error %v; want b and a cursor", first, cursor, err)
	}
	// The next complete scan may omit selection fields; omitted values leave
	// the stored model unchanged and must not move the pagination boundary.
	sessions[0].Model = ""
	upsert()
	second, next, err := store.ListSessions(ctx, user.ID, host.ID, "", 1, cursor)
	if err != nil || next != "" || len(second) != 1 || second[0].ID != "a" || second[0].Model != "model-a" {
		t.Fatalf("second page after rescan = %v, cursor %q, error %v; want a with its stored model", second, next, err)
	}

	// An actual metadata change must still update the row.
	sessions[0].Title = "Renamed"
	upsert()
	changed, _, err := store.ListSessions(ctx, user.ID, host.ID, "renamed", 1, "")
	if err != nil || len(changed) != 1 || changed[0].ID != "a" {
		t.Fatalf("renamed search = %v, err %v; want a", changed, err)
	}
}

func TestSessionsHandlerUsesQueryAliasCursorAndLimitContract(t *testing.T) {
	fx := newSessionSearchFixture(t)
	server := newCommandTestServer(t, fx.store)
	t.Cleanup(func() { _ = server.Close() })

	decodeList := func(t *testing.T, response *http.Response) ([]SessionView, *string) {
		t.Helper()
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", response.StatusCode)
		}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		var sessions []SessionView
		if err := json.Unmarshal(raw["sessions"], &sessions); err != nil {
			t.Fatal(err)
		}
		cursor := new(string)
		cursorValue, present := raw["nextCursor"]
		if !present {
			return sessions, nil
		}
		if err := json.Unmarshal(cursorValue, cursor); err != nil {
			t.Fatal(err)
		}
		if *cursor == "" {
			t.Fatal("nextCursor was present but empty; it must be omitted when done")
		}
		return sessions, cursor
	}

	// Direct handler invocation exercises the same writer path as the route.
	doRequest := func(t *testing.T, target string) *http.Response {
		t.Helper()
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, target, nil)
		server.handleSessions(recorder, request, fx.user)
		return recorder.Result()
	}

	// query is the canonical parameter and q is its alias.
	for _, param := range []string{"query", "q"} {
		response := doRequest(t, "/api/v1/sessions?limit=1&"+param+"=POSTGRES")
		first, cursor := decodeList(t, response)
		if len(first) != 1 || first[0].ID != "s1" || cursor == nil {
			t.Fatalf("%s first page = %+v cursor=%v", param, first, cursor)
		}
		response = doRequest(t, "/api/v1/sessions?limit=1&"+param+"=POSTGRES&cursor="+*cursor)
		second, next := decodeList(t, response)
		if len(second) != 1 || second[0].ID != "s8" || next != nil {
			t.Fatalf("%s second page = %+v next=%v", param, second, next)
		}
	}

	// A full page with no additional rows must omit nextCursor.
	response := doRequest(t, "/api/v1/sessions?limit=2&query=postgres")
	all, next := decodeList(t, response)
	if len(all) != 2 || next != nil {
		t.Fatalf("exact-fit page = %+v next=%v", all, next)
	}

	// hostId stays supported.
	response = doRequest(t, "/api/v1/sessions?hostId="+fx.host.ID+"&query=postgres")
	filtered, next := decodeList(t, response)
	if len(filtered) != 1 || filtered[0].ID != "s1" || next != nil {
		t.Fatalf("host filter = %+v next=%v", filtered, next)
	}

	// Unknown/malformed limits fall back to the default (100) instead of 500.
	response = doRequest(t, "/api/v1/sessions?limit=nope&query=postgres")
	fallback, _ := decodeList(t, response)
	if len(fallback) != 2 {
		t.Fatalf("malformed limit returned %d sessions, want 2", len(fallback))
	}

	// Invalid cursor is a 400, not a silent fresh page.
	recorder := httptest.NewRecorder()
	server.handleSessions(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/sessions?cursor=not-valid-base64!!", nil), fx.user)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status = %d, want 400", recorder.Code)
	}
	var apiErr struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &apiErr); err != nil || apiErr.Error.Code != "invalid_request" {
		t.Fatalf("invalid cursor body = %s (err=%v)", recorder.Body.String(), err)
	}
}

func TestSessionListLimitDefaultsAndClamping(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "limits-"+uuid.NewString()+"@example.com", "hash", "Limits")
	if err != nil {
		t.Fatal(err)
	}
	host := pairTestHost(t, store, user.ID, "Host", "host.local")
	harnessID := upsertTestHarness(t, store, user.ID, host.ID, "codex", "Codex", true)
	if _, err := pool.Exec(ctx, `INSERT INTO agent_sessions
		(id,user_id,host_id,harness_id,native_session_id,title,cwd,native_updated_at,updated_at,source_state)
		SELECT 'bulk-' || g, $1, $2, $3, 'native-bulk-' || g, 'Bulk ' || g, '/bulk', NULL,
		       now() - make_interval(secs => g), 'available'
		FROM generate_series(1, 205) g`, user.ID, host.ID, harnessID); err != nil {
		t.Fatal(err)
	}

	views, next, err := store.ListSessions(ctx, user.ID, "", "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 100 || next == "" {
		t.Fatalf("default limit returned %d rows, next=%q; want 100 and a cursor", len(views), next)
	}
	views, next, err = store.ListSessions(ctx, user.ID, "", "", 500, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 200 || next == "" {
		t.Fatalf("clamped limit returned %d rows, next=%q; want 200 and a cursor", len(views), next)
	}
	views, _, err = store.ListSessions(ctx, user.ID, "", "", -3, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 100 {
		t.Fatalf("negative limit returned %d rows, want default 100", len(views))
	}

	server := newCommandTestServer(t, store)
	t.Cleanup(func() { _ = server.Close() })
	for _, test := range []struct {
		target string
		want   int
	}{
		{target: "/api/v1/sessions", want: 100},
		{target: "/api/v1/sessions?limit=500", want: 200},
		{target: "/api/v1/sessions?limit=5", want: 5},
		{target: "/api/v1/sessions?limit=abc", want: 100},
	} {
		recorder := httptest.NewRecorder()
		server.handleSessions(recorder, httptest.NewRequest(http.MethodGet, test.target, nil), user)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d", test.target, recorder.Code)
		}
		var body struct {
			Sessions []SessionView `json:"sessions"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Sessions) != test.want {
			t.Fatalf("%s returned %d sessions, want %d", test.target, len(body.Sessions), test.want)
		}
		if !strings.Contains(recorder.Body.String(), `"nextCursor"`) {
			t.Fatalf("%s missing nextCursor while more rows exist", test.target)
		}
	}
}
