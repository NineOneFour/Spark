package main

import (
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// syncFixture is a local with one remote that takes key-project, and a
// stand-in for that remote.
func syncFixture(t *testing.T) (*server, *localMode, *[]pushedFile) {
	t.Helper()
	s := newTestServer(t, "local")
	srv, pushed := fakeRemote(t, typesResponse{Types: []string{"key-project", "side-project"}})
	for _, q := range []string{
		"INSERT INTO remotes (name, url, key, position) VALUES ('work', '" + srv.URL + "', 'spk_key', 0)",
		"INSERT INTO remote_types (remote, type) VALUES ('work', 'key-project')",
	} {
		if _, err := s.store.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return s, s.mode.(*localMode), pushed
}

func recordOf(t *testing.T, s *server, id, remote string) (syncRecord, bool) {
	t.Helper()
	rec, ok := (&localMode{s: s}).records()[id][remote]
	return rec, ok
}

// The hash sync compares is the SHA-256 of the stored bytes, which is what
// the old file hashed to; the wire body is the same JSON as before.
func TestPushHashesStoredBytes(t *testing.T) {
	s, l, pushed := syncFixture(t)
	// CRLF and no final newline: the bytes must not be touched.
	content := []byte("---\r\nproject: Alpha\r\ndescription: d\r\nlast_updated: " + t0 + "\r\nproject_type: key-project\r\n---\r\n\r\n# Overview\r\n\r\nno newline")
	file := t.TempDir() + "/alpha__keyProject.md"
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	insertSnapshot(t, s, "alpha__keyProject", content)
	insertSnapshot(t, s, "side__sideProject", []byte(snapshotText("Side", "side-project", t0))) // not assigned to the remote

	l.push()

	if len(*pushed) != 1 || (*pushed)[0].id != "alpha__keyProject" {
		t.Fatalf("pushed %+v, want only alpha__keyProject", *pushed)
	}
	req := (*pushed)[0].req
	if req.Content != string(content) || req.Priority == nil || *req.Priority != "3" || req.Archived == nil || *req.Archived {
		t.Errorf("push body = %+v", req)
	}
	rec, ok := recordOf(t, s, "alpha__keyProject", "work")
	if !ok {
		t.Fatal("no sync record after the push")
	}
	fileBytes, _ := os.ReadFile(file)
	if rec.Hash != sha(fileBytes) {
		t.Errorf("recorded hash %s, sha256 of the file's bytes %s", rec.Hash, sha(fileBytes))
	}
	if rec.Priority != "3" || rec.Archived || !rec.RemoteSet.Equal(mustTime(t, t1)) {
		t.Errorf("record = %+v", rec)
	}
	if _, ok := recordOf(t, s, "side__sideProject", "work"); ok {
		t.Error("a type the remote does not take got a record")
	}

	// Nothing changed: nothing is sent again.
	l.push()
	if len(*pushed) != 1 {
		t.Errorf("a second push sent %d more files", len(*pushed)-1)
	}
}

// An upgrade must not push everything again: a record imported from
// state.json, with the hash of the file, matches the stored bytes.
func TestPushAfterImportSendsNothing(t *testing.T) {
	root := t.TempDir()
	srv, pushed := fakeRemote(t, typesResponse{Types: []string{"key-project"}})
	content := []byte(snapshotText("Alpha", "key-project", t0) + "\r\nlast line, no newline")
	writeLegacyFile(t, root, "Projects/alpha__keyProject.md", content)
	writeLegacyFile(t, root, "Projects/beta__keyProject.md", []byte(snapshotText("Beta", "key-project", t0)))
	writeLegacyJSON(t, root, stateFile, map[string]*fileState{
		"alpha__keyProject": {Priority: "2", PrioritySet: mustTime(t, t0), Sync: map[string]*syncRecord{
			"work": {Hash: sha(content), Priority: "2", RemoteSet: mustTime(t, t1)},
		}},
	})
	writeLegacyJSON(t, root, remotesFile, []remoteConfig{{Name: "work", URL: srv.URL, Key: "spk_key", Types: []string{"key-project"}}})

	s := &server{cfg: config{Root: root, Mode: "local", MaxFileBytes: 128 << 10}, tmpl: parseTemplates(), csrf: newCSRFToken()}
	s.store = openTestStore(t, root)
	if err := importOnce(s.store, root, "local"); err != nil {
		t.Fatal(err)
	}
	l := &localMode{s: s, kick: make(chan struct{}, 1), limits: map[string]remoteLimits{}, nextCall: map[string]time.Time{}}
	s.mode = l

	l.push()

	// Only beta, which has no record, goes out; alpha's imported record
	// still matches its bytes, priority and archive flag.
	if len(*pushed) != 1 || (*pushed)[0].id != "beta__keyProject" {
		t.Fatalf("pushed %+v, want only beta__keyProject", *pushed)
	}
	rec, _ := recordOf(t, s, "alpha__keyProject", "work")
	if rec.Hash != sha(content) || rec.Priority != "2" {
		t.Errorf("alpha's record changed: %+v", rec)
	}
}

func TestPushSendsOnlyWhatChanged(t *testing.T) {
	s, l, pushed := syncFixture(t)
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	l.push()
	*pushed = nil

	// A new priority sends the priority, not the archive flag.
	postForm(t, s, s.changeState, "/p/alpha__keyProject/state", url.Values{"file": {"alpha__keyProject"}, "action": {"priority"}, "priority": {"1"}}, nil)
	l.push()
	if len(*pushed) != 1 || (*pushed)[0].req.Priority == nil || *(*pushed)[0].req.Priority != "1" || (*pushed)[0].req.Archived != nil {
		t.Fatalf("after a priority change: %+v", *pushed)
	}
	*pushed = nil

	// New content sends content only.
	if _, err := s.store.db.Exec("UPDATE snapshots SET content = ? WHERE id = 'alpha__keyProject'", []byte(snapshotText("Alpha", "key-project", t1))); err != nil {
		t.Fatal(err)
	}
	l.push()
	if len(*pushed) != 1 || (*pushed)[0].req.Priority != nil || (*pushed)[0].req.Archived != nil {
		t.Fatalf("after a content change: %+v", *pushed)
	}
	*pushed = nil

	// Archiving sends the flag.
	postForm(t, s, s.changeState, "/p/alpha__keyProject/state", url.Values{"file": {"alpha__keyProject"}, "action": {"archive"}}, nil)
	l.push()
	if len(*pushed) != 1 || (*pushed)[0].req.Archived == nil || !*(*pushed)[0].req.Archived || (*pushed)[0].req.Priority != nil {
		t.Fatalf("after archiving: %+v", *pushed)
	}

	// A file archived before it was ever pushed stays here.
	*pushed = nil
	insertSnapshot(t, s, "gamma__keyProject", []byte(snapshotText("Gamma", "key-project", t0)))
	insertState(t, s, "gamma__keyProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0), Archived: true})
	l.push()
	if len(*pushed) != 0 {
		t.Errorf("pushed an archived, never-pushed file: %+v", *pushed)
	}
}

func TestResetPushesAndForgetPushes(t *testing.T) {
	s := newTestServer(t, "local")
	insertState(t, s, "a__keyProject", stateRow{Priority: "1", PrioritySet: mustTime(t, t0)})
	insertState(t, s, "b__keyProject", stateRow{Priority: "2", PrioritySet: mustTime(t, t0), Archived: true})
	insertState(t, s, "c__keyProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0)}) // never pushed to work
	for _, q := range []string{
		"INSERT INTO sync_records VALUES ('a__keyProject', 'work', 'h1', '1', 0, '" + t1 + "')",
		"INSERT INTO sync_records VALUES ('b__keyProject', 'work', 'h2', '2', 1, '" + t1 + "')",
		"INSERT INTO sync_records VALUES ('a__keyProject', 'home', 'h3', '1', 0, '" + t1 + "')",
	} {
		if _, err := s.store.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	dump := func() []string {
		return queryStrings(t, s.store, "SELECT id, remote, hash, priority, archived, remote_set FROM sync_records ORDER BY id, remote")
	}

	// Every record for the remote differs in content, priority and archive
	// flag from what is pushed; other remotes and unpushed files are alone.
	if err := resetPushes(s.store.db, "work"); err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "after resetPushes", dump(),
		"a__keyProject|home|h3|1|0|"+t1,
		"a__keyProject|work|||1|",
		"b__keyProject|work|||0|")

	if err := forgetPushes(s.store.db, "work"); err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "after forgetPushes", dump(), "a__keyProject|home|h3|1|0|"+t1)
	if err := forgetPushes(s.store.db, "nobody"); err != nil {
		t.Fatal(err)
	}
	if len(dump()) != 1 {
		t.Error("forgetting an unknown remote removed records")
	}
}

// After "Push everything again", the next push sends content, priority and
// archive flag.
func TestResyncPushesEverythingAgain(t *testing.T) {
	s, l, pushed := syncFixture(t)
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	l.push()
	*pushed = nil

	w := postSettings(t, s, l.changeRemotes, url.Values{"action": {"resync"}, "name": {"work"}}, nil)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("resync: %d %s", w.Code, w.Body)
	}
	l.push()
	if len(*pushed) != 1 || (*pushed)[0].req.Priority == nil || (*pushed)[0].req.Archived == nil {
		t.Fatalf("after resync: %+v", *pushed)
	}
	if w := postSettings(t, s, l.changeRemotes, url.Values{"action": {"resync"}, "name": {"nope"}}, nil); w.Code != http.StatusBadRequest {
		t.Errorf("resync of an unknown remote: %d", w.Code)
	}
}

func TestPullTakesNewerRemotePriorities(t *testing.T) {
	s, l, _ := syncFixture(t)
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	insertSnapshot(t, s, "beta__keyProject", []byte(snapshotText("Beta", "key-project", t0)))
	insertSnapshot(t, s, "gamma__keyProject", []byte(snapshotText("Gamma", "key-project", t0)))
	for id, prio := range map[string]string{"alpha__keyProject": "3", "beta__keyProject": "3", "gamma__keyProject": "3"} {
		insertState(t, s, id, stateRow{Priority: prio, PrioritySet: mustTime(t, t0)})
		if _, err := s.store.db.Exec("INSERT INTO sync_records VALUES (?, 'work', 'h', '3', 0, ?)", id, t0); err != nil {
			t.Fatal(err)
		}
	}
	// beta was changed here since the last push.
	if _, err := s.store.db.Exec("UPDATE file_state SET priority = '4' WHERE id = 'beta__keyProject'"); err != nil {
		t.Fatal(err)
	}

	err := l.takePriorities("work", map[string]priorityEntry{
		"alpha__keyProject": {Priority: "1", PrioritySet: mustTime(t, t1)},
		"beta__keyProject":  {Priority: "1", PrioritySet: mustTime(t, t1)},
		"gamma__keyProject": {Priority: "9", PrioritySet: mustTime(t, t1)}, // not a priority
		"other__keyProject": {Priority: "1", PrioritySet: mustTime(t, t1)}, // not ours
	})
	if err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "file_state", queryStrings(t, s.store, "SELECT id, priority, priority_set FROM file_state ORDER BY id"),
		"alpha__keyProject|1|"+t1, "beta__keyProject|4|"+t0, "gamma__keyProject|3|"+t0)
	sameStrings(t, "sync_records", queryStrings(t, s.store, "SELECT id, priority, remote_set FROM sync_records ORDER BY id"),
		"alpha__keyProject|1|"+t1, "beta__keyProject|3|"+t0, "gamma__keyProject|3|"+t0)

	// The same answer again is not newer than the stamp now held.
	if err := l.takePriorities("work", map[string]priorityEntry{"alpha__keyProject": {Priority: "5", PrioritySet: mustTime(t, t1)}}); err != nil {
		t.Fatal(err)
	}
	if st, _ := getFileState(s.store.db, "alpha__keyProject"); st.Priority != "1" {
		t.Errorf("an unchanged stamp was applied: %s", st.Priority)
	}
}
