package internal

import "testing"

// TestIndexPersistsNativeTurnOpen guards connector restarts: a session with an
// open DSH native turn must remain "running" after the in-memory scan is rebuilt
// from the SQLite index, otherwise the next publish closes the turn early and
// later steps land after turn/end.
func TestIndexPersistsNativeTurnOpen(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	session := &ParsedSession{
		SessionID: "s-turn-open", NativeSessionID: "native-open", HarnessKind: "dsh",
		Path: "/tmp/session.jsonl", Title: "open", UpdatedAtMS: 1, NativeTurnOpen: true,
	}
	record := FileOffsetRecord{Path: session.Path, SessionID: session.SessionID, Offset: 42}
	if err := index.SaveSessionSnapshot(session, record); err != nil {
		t.Fatal(err)
	}
	loaded, err := index.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || !loaded[0].NativeTurnOpen {
		t.Fatalf("loaded sessions = %+v, want nativeTurnOpen persisted", loaded)
	}

	session.NativeTurnOpen = false
	if err := index.SaveSessionSnapshot(session, record); err != nil {
		t.Fatal(err)
	}
	loaded, err = index.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].NativeTurnOpen {
		t.Fatalf("loaded sessions = %+v, want nativeTurnOpen cleared", loaded)
	}
}
