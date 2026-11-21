package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLoadProjectsReadsSnapshotsAndAppliesState(t *testing.T) {
	s := newTestServer(t, "local")
	insertSnapshot(t, s, "zeta__sideProject", []byte(snapshotText("Zeta", "side-project", t1)))
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	insertSnapshot(t, s, "mid__keyProject", []byte(snapshotText("mid", "key-project", t0)))
	insertSnapshot(t, s, "old__sideProject", []byte(snapshotText("Old", "side-project", t0)))
	insertSnapshot(t, s, "soon__sideProject", []byte(snapshotText("Soon", "side-project", t0)))
	past, future := time.Now().Add(-time.Hour).UTC(), time.Now().Add(time.Hour).UTC()
	insertState(t, s, "alpha__keyProject", stateRow{Priority: "1", PrioritySet: mustTime(t, t0)})
	insertState(t, s, "old__sideProject", stateRow{Priority: "4", PrioritySet: mustTime(t, t0), ArchiveAt: &past})
	insertState(t, s, "soon__sideProject", stateRow{Priority: "5", PrioritySet: mustTime(t, t0), ArchiveAt: &future})
	insertState(t, s, "zeta__sideProject", stateRow{Priority: "2", PrioritySet: mustTime(t, t0), Archived: true})

	before := time.Now().Add(-time.Second)
	projects, err := s.loadProjects()
	if err != nil {
		t.Fatal(err)
	}

	// Sorted by name, case-insensitively, archived included.
	var got []string
	byID := map[string]*Project{}
	for _, p := range projects {
		got = append(got, p.ID)
		byID[p.ID] = p
	}
	sameStrings(t, "ids", got, "alpha__keyProject", "mid__keyProject", "old__sideProject", "soon__sideProject", "zeta__sideProject")

	a := byID["alpha__keyProject"]
	if a.Name != "Alpha" || a.Type != "key-project" || a.Key != "alpha__keyProject" || a.Owner != "" || a.Priority != "1" || a.Archived {
		t.Errorf("alpha = %+v", a)
	}
	if !a.Updated.Equal(mustTime(t, t0)) {
		t.Errorf("alpha updated %v", a.Updated)
	}
	if z := byID["zeta__sideProject"]; z.Priority != "2" || !z.Archived {
		t.Errorf("zeta = %+v", z)
	}
	if p := byID["soon__sideProject"]; p.Priority != "5" || p.Archived {
		t.Errorf("a future archive date archived it: %+v", p)
	}

	// Past archive date: archived now, and the date is cleared in the row.
	if p := byID["old__sideProject"]; p.Priority != "4" || !p.Archived {
		t.Errorf("old = %+v", p)
	}
	sameStrings(t, "old row", queryStrings(t, s.store, "SELECT priority, archived, archive_at FROM file_state WHERE id = 'old__sideProject'"), "4|1|NULL")

	// A snapshot seen for the first time is seeded at priority 3.
	if p := byID["mid__keyProject"]; p.Priority != "3" || p.Archived {
		t.Errorf("mid = %+v", p)
	}
	seeded, err := getFileState(s.store.db, "mid__keyProject")
	if err != nil || seeded == nil || seeded.Priority != "3" || seeded.Archived || seeded.ArchiveAt != nil || seeded.PrioritySet.Before(before) {
		t.Errorf("seeded row = %+v, %v", seeded, err)
	}

	// Loading again changes nothing: the same stamp, no new rows.
	if _, err := s.loadProjects(); err != nil {
		t.Fatal(err)
	}
	again, _ := getFileState(s.store.db, "mid__keyProject")
	if !again.PrioritySet.Equal(seeded.PrioritySet) {
		t.Error("a second load rewrote the seeded stamp")
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM file_state"); n != 5 {
		t.Errorf("file_state has %d rows, want 5", n)
	}
}

func TestLoadProjectsHidesInvalidRowsAndLogsOnce(t *testing.T) {
	s := newTestServer(t, "local")
	s.cfg.MaxFileBytes = 1 << 10
	logs := captureLog(t)

	good := []byte(snapshotText("Good", "key-project", t0))
	insertSnapshot(t, s, "good__keyProject", good)
	insertSnapshot(t, s, "brokenX__keyProject", []byte("no front matter here\n"))
	insertSnapshot(t, s, "badtypeX__otherType", []byte(snapshotText("Badtype", "other-type", t0)))
	insertSnapshot(t, s, "badtimeX__keyProject", []byte(strings.Replace(snapshotText("Badtime", "key-project", t0), t0, "yesterday", 1)))
	insertSnapshot(t, s, "hugeX__keyProject", append(good, []byte("\n# Notes\n\n"+strings.Repeat("x", 2<<10))...))

	for i := 0; i < 3; i++ {
		projects, err := s.loadProjects()
		if err != nil {
			t.Fatal(err)
		}
		if len(projects) != 1 || projects[0].ID != "good__keyProject" {
			t.Fatalf("load %d returned %d projects: %+v", i, len(projects), projects)
		}
	}
	out := logs.String()
	for _, want := range []string{
		"skipping brokenX__keyProject: missing front matter",
		`skipping badtypeX__otherType: unsupported project_type "other-type"`,
		"skipping badtimeX__keyProject: last_updated",
		"skipping hugeX__keyProject: larger than 1 KB (SPARK_MAX_FILE_KB)",
	} {
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%q logged %d times, want once:\n%s", want, n, out)
		}
	}
	// The hidden rows are still stored, and get no state.
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM snapshots"); n != 5 {
		t.Errorf("snapshots has %d rows, want 5", n)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM file_state"); n != 1 {
		t.Errorf("file_state has %d rows, want 1", n)
	}
}

func TestLoadProjectsRemoteNamingScheme(t *testing.T) {
	s := newTestServer(t, "remote")
	logs := captureLog(t)
	insertSnapshot(t, s, "sam__demo__sideProject", []byte(snapshotText("Demo", "side-project", t0)))
	insertSnapshot(t, s, "demo__sideProject", []byte(snapshotText("Demo", "side-project", t0))) // no username
	insertSnapshot(t, s, "sam__other__newType", []byte(snapshotText("Other", "new-type", t0)))  // type not listed

	projects, err := s.loadProjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].ID != "sam__demo__sideProject" || projects[0].Owner != "sam" || projects[0].Key != "demo__sideProject" {
		t.Fatalf("projects = %+v", projects)
	}
	if !strings.Contains(logs.String(), "skipping demo__sideProject: id does not match this mode's naming scheme") {
		t.Errorf("log:\n%s", logs)
	}

	// accept_all_types is a meta row the remote reads on every load.
	if err := setMeta(s.store.db, "accept_all_types", "true"); err != nil {
		t.Fatal(err)
	}
	if projects, err = s.loadProjects(); err != nil || len(projects) != 2 {
		t.Fatalf("with accept all: %d projects, %v", len(projects), err)
	}
}

func TestChangeState(t *testing.T) {
	s := newTestServer(t, "local")
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	if _, err := s.loadProjects(); err != nil { // seeds the row
		t.Fatal(err)
	}
	row := func() string {
		return queryStrings(t, s.store, "SELECT priority, archived, COALESCE(archive_at, '-') FROM file_state WHERE id = 'alpha__keyProject'")[0]
	}
	post := func(form url.Values) *httptest.ResponseRecorder {
		form.Set("file", "alpha__keyProject")
		return postForm(t, s, s.changeState, "/p/alpha__keyProject/state", form, nil)
	}

	before, _ := getFileState(s.store.db, "alpha__keyProject")
	if w := post(url.Values{"action": {"priority"}, "priority": {"1"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/p/alpha__keyProject" {
		t.Errorf("priority: %d %s", w.Code, w.Header().Get("Location"))
	}
	if got := row(); got != "1|0|-" {
		t.Errorf("after priority: %s", got)
	}
	if after, _ := getFileState(s.store.db, "alpha__keyProject"); !after.PrioritySet.After(before.PrioritySet) {
		t.Error("priority_set not stamped")
	}

	if w := post(url.Values{"action": {"priority"}, "priority": {"9"}}); w.Code != http.StatusBadRequest {
		t.Errorf("unknown priority: %d", w.Code)
	}
	if got := row(); got != "1|0|-" {
		t.Errorf("after refused priority: %s", got)
	}

	// Archiving by hand clears a pending archive date; unarchiving too.
	later := time.Now().Add(time.Hour).UTC()
	if _, err := s.store.db.Exec("UPDATE file_state SET archive_at = ?", timeText(later)); err != nil {
		t.Fatal(err)
	}
	if w := post(url.Values{"action": {"archive"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Errorf("archive: %d %s", w.Code, w.Header().Get("Location"))
	}
	if got := row(); got != "1|1|-" {
		t.Errorf("after archive: %s", got)
	}
	if w := post(url.Values{"action": {"unarchive"}}); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/settings" {
		t.Errorf("unarchive: %d %s", w.Code, w.Header().Get("Location"))
	}
	if got := row(); got != "1|0|-" {
		t.Errorf("after unarchive: %s", got)
	}

	if w := post(url.Values{"action": {"burn"}}); w.Code != http.StatusBadRequest {
		t.Errorf("unknown action: %d", w.Code)
	}
	if w := post(url.Values{"csrf": {"forged"}, "action": {"archive"}}); w.Code != http.StatusForbidden {
		t.Errorf("forged token: %d", w.Code)
	}
	if got := row(); got != "1|0|-" {
		t.Errorf("a refused post changed the row: %s", got)
	}
	form := url.Values{"file": {"missing__keyProject"}, "action": {"archive"}}
	if w := postForm(t, s, s.changeState, "/p/missing__keyProject/state", form, nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown file: %d", w.Code)
	}
}

// A row removed before the form is handled is seeded again by the load that
// finds the project, so the change still lands.
func TestChangeStateWithoutRow(t *testing.T) {
	s := newTestServer(t, "local")
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	if _, err := s.loadProjects(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec("DELETE FROM file_state"); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"file": {"alpha__keyProject"}, "action": {"archive"}}
	if w := postForm(t, s, s.changeState, "/p/alpha__keyProject/state", form, nil); w.Code != http.StatusSeeOther {
		t.Fatalf("archive: %d", w.Code)
	}
	sameStrings(t, "row", queryStrings(t, s.store, "SELECT priority, archived FROM file_state"), "3|1")
}

func TestRemoteChangeStateNeedsOwnerOrAdmin(t *testing.T) {
	s := newTestServer(t, "remote")
	insertSnapshot(t, s, "sam__demo__sideProject", []byte(snapshotText("Demo", "side-project", t0)))
	form := func() url.Values {
		return url.Values{"file": {"sam__demo__sideProject"}, "action": {"priority"}, "priority": {"1"}}
	}
	path := "/p/demo__sideProject/state"
	if w := postForm(t, s, s.changeState, path, form(), &account{Username: "lee"}); w.Code != http.StatusForbidden {
		t.Errorf("another user: %d", w.Code)
	}
	if got := queryStrings(t, s.store, "SELECT priority FROM file_state"); len(got) != 1 || got[0] != "3" {
		t.Errorf("state after a refused change: %v", got)
	}
	if w := postForm(t, s, s.changeState, path, form(), &account{Username: "sam"}); w.Code != http.StatusSeeOther {
		t.Errorf("owner: %d", w.Code)
	}
	if got := queryStrings(t, s.store, "SELECT priority FROM file_state"); got[0] != "1" {
		t.Errorf("owner's change not saved: %v", got)
	}
}

func TestIndexAndColorsRenderFromStore(t *testing.T) {
	s := newTestServer(t, "local")
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	if _, err := s.store.db.Exec("UPDATE priority_colors SET color = '#101010' WHERE priority = '1'"); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.index(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Alpha") {
		t.Errorf("index: %d\n%s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	s.colors(w, httptest.NewRequest("GET", "/colors.css", nil))
	css := w.Body.String()
	for _, want := range []string{".p-1 { --pc: #101010; }", ".p-3 { --pc: #16a34a; }", ".t-key-project { --tc: #7c3aed; }", ".t-just-for-fun { --tc: #b8a67e; }"} {
		if !strings.Contains(css, want) {
			t.Errorf("colors.css lacks %q:\n%s", want, css)
		}
	}
}

// deleteFixture is a local with two archived snapshots and one that is not,
// each with a row of every kind a delete must remove.
func deleteFixture(t *testing.T, mode string) *server {
	t.Helper()
	s := newTestServer(t, mode)
	ids := []string{"alpha__keyProject", "beta__keyProject", "live__keyProject"}
	if mode == "remote" {
		ids = []string{"sam__alpha__keyProject", "lee__beta__keyProject", "sam__live__keyProject"}
	}
	for i, id := range ids {
		name := []string{"Alpha", "Beta", "Live"}[i]
		insertSnapshot(t, s, id, []byte(snapshotText(name, "key-project", t0)))
		insertState(t, s, id, stateRow{Priority: "2", PrioritySet: mustTime(t, t0), Archived: i < 2})
		for _, remote := range []string{"work", "home"} {
			if _, err := s.store.db.Exec("INSERT INTO sync_records (id, remote, hash) VALUES (?, ?, 'h')", id, remote); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.store.db.Exec("INSERT INTO paths (path, id, linked_at) VALUES (?, ?, ?)", "/work/"+id, id, t0); err != nil {
			t.Fatal(err)
		}
		// A second folder linked to the same snapshot.
		if _, err := s.store.db.Exec("INSERT INTO paths (path, id, linked_at) VALUES (?, ?, ?)", "/other/"+id, id, t0); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// rowsOf counts the rows of each kind that belong to id.
func rowsOf(t *testing.T, s *server, id string) string {
	t.Helper()
	var out []string
	for _, table := range []string{"snapshots", "file_state", "sync_records", "paths"} {
		out = append(out, table+"="+strings.TrimSpace(queryStrings(t, s.store, "SELECT COUNT(*) FROM "+table+" WHERE id = ?", id)[0]))
	}
	return strings.Join(out, " ")
}

const (
	allRows  = "snapshots=1 file_state=1 sync_records=2 paths=2"
	noRows   = "snapshots=0 file_state=0 sync_records=0 paths=0"
	deleteIn = "/settings"
)

func postDelete(t *testing.T, s *server, id string, extra url.Values, v *account) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"file": {id}, "action": {"delete"}}
	for k, vals := range extra {
		form[k] = vals
	}
	key := id // local: the id is the card key
	if s.cfg.Mode == "remote" {
		key = strings.SplitN(id, "__", 2)[1] // username__project__type
	}
	return postForm(t, s, s.changeState, "/p/"+key+"/state", form, v)
}

func TestDeleteRemovesAnArchivedSnapshotWithEverythingAboutIt(t *testing.T) {
	s := deleteFixture(t, "local")
	logs := captureLog(t)

	w := postDelete(t, s, "alpha__keyProject", url.Values{"confirm": {"yes"}}, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != deleteIn {
		t.Fatalf("delete: %d %s %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	if got := rowsOf(t, s, "alpha__keyProject"); got != noRows {
		t.Errorf("alpha rows after delete: %s", got)
	}
	// Nothing else is touched.
	for _, id := range []string{"beta__keyProject", "live__keyProject"} {
		if got := rowsOf(t, s, id); got != allRows {
			t.Errorf("%s rows: %s", id, got)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "security: snapshot deleted account=\"\" ip=192.0.2.1") || !strings.Contains(out, `id="alpha__keyProject" by=""`) {
		t.Errorf("security line missing:\n%s", out)
	}
	if n := strings.Count(out, "security: snapshot deleted"); n != 1 {
		t.Errorf("%d security lines", n)
	}
}

func TestDeleteRefusals(t *testing.T) {
	s := deleteFixture(t, "local")
	logs := captureLog(t)
	intact := func(what string) {
		t.Helper()
		for _, id := range []string{"alpha__keyProject", "beta__keyProject", "live__keyProject"} {
			if got := rowsOf(t, s, id); got != allRows {
				t.Errorf("%s: %s rows are %s", what, id, got)
			}
		}
	}

	// Not archived: refused, and left alone, like the other actions' errors.
	if w := postDelete(t, s, "live__keyProject", url.Values{"confirm": {"yes"}}, nil); w.Code != http.StatusBadRequest {
		t.Errorf("not archived: %d", w.Code)
	}
	intact("not archived")
	// The confirm box is checked by the server, not only by the browser.
	if w := postDelete(t, s, "alpha__keyProject", nil, nil); w.Code != http.StatusBadRequest {
		t.Errorf("no confirm: %d", w.Code)
	}
	if w := postDelete(t, s, "alpha__keyProject", url.Values{"confirm": {""}}, nil); w.Code != http.StatusBadRequest {
		t.Errorf("empty confirm: %d", w.Code)
	}
	intact("no confirm")
	// CSRF.
	if w := postDelete(t, s, "alpha__keyProject", url.Values{"confirm": {"yes"}, "csrf": {"forged"}}, nil); w.Code != http.StatusForbidden {
		t.Errorf("forged token: %d", w.Code)
	}
	intact("forged token")
	r := httptest.NewRequest("POST", "/p/alpha__keyProject/state", strings.NewReader("file=alpha__keyProject&action=delete&confirm=yes&csrf="+s.csrf))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.SetPathValue("key", "alpha__keyProject")
	cross := httptest.NewRecorder()
	s.changeState(cross, r)
	if cross.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", cross.Code)
	}
	intact("cross-site")
	// An id the key doesn't own, or none at all.
	form := url.Values{"file": {"alpha__keyProject"}, "action": {"delete"}, "confirm": {"yes"}}
	if w := postForm(t, s, s.changeState, "/p/beta__keyProject/state", form, nil); w.Code != http.StatusNotFound {
		t.Errorf("wrong key: %d", w.Code)
	}
	if w := postDelete(t, s, "missing__keyProject", url.Values{"confirm": {"yes"}}, nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown id: %d", w.Code)
	}
	intact("wrong key")
	if strings.Contains(logs.String(), "snapshot deleted") {
		t.Errorf("a refused delete was logged as done:\n%s", logs)
	}

	// The last word is the transaction's: a snapshot unarchived after the
	// page was read is not deleted, and nothing is half-removed.
	if _, err := s.store.db.Exec("UPDATE file_state SET archived = 0 WHERE id = 'alpha__keyProject'"); err != nil {
		t.Fatal(err)
	}
	err := s.store.tx(func(tx *sql.Tx) error { return deleteArchived(tx, "alpha__keyProject") })
	if !errors.Is(err, errNotArchived) {
		t.Errorf("unarchived inside the transaction: %v", err)
	}
	// A file_state row that is gone counts as not archived.
	if _, err := s.store.db.Exec("DELETE FROM file_state WHERE id = 'alpha__keyProject'"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.tx(func(tx *sql.Tx) error { return deleteArchived(tx, "alpha__keyProject") }); !errors.Is(err, errNotArchived) {
		t.Errorf("no state row: %v", err)
	}
	for _, table := range []string{"snapshots", "sync_records", "paths"} {
		if n := scanInt(t, s.store, "SELECT COUNT(*) FROM "+table+" WHERE id = 'alpha__keyProject'"); n == 0 {
			t.Errorf("%s lost alpha's rows", table)
		}
	}
}

// All four kinds of row go in one transaction: a failure part-way leaves
// every one of them, and nothing is logged as deleted.
func TestDeleteIsOneTransaction(t *testing.T) {
	s := deleteFixture(t, "local")
	logs := captureLog(t)
	if _, err := s.store.db.Exec(`CREATE TRIGGER no_path_delete BEFORE DELETE ON paths BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	w := postDelete(t, s, "alpha__keyProject", url.Values{"confirm": {"yes"}}, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete with a failing step: %d", w.Code)
	}
	if got := rowsOf(t, s, "alpha__keyProject"); got != allRows {
		t.Errorf("rows after a failed delete: %s", got)
	}
	if strings.Contains(logs.String(), "snapshot deleted") {
		t.Errorf("a failed delete was logged as done:\n%s", logs)
	}

	if _, err := s.store.db.Exec("DROP TRIGGER no_path_delete"); err != nil {
		t.Fatal(err)
	}
	if w := postDelete(t, s, "alpha__keyProject", url.Values{"confirm": {"yes"}}, nil); w.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", w.Code)
	}
	if got := rowsOf(t, s, "alpha__keyProject"); got != noRows {
		t.Errorf("rows after delete: %s", got)
	}
}

func TestRemoteDeleteNeedsOwnerOrAdmin(t *testing.T) {
	s := deleteFixture(t, "remote")
	logs := captureLog(t)
	sam, lee, admin := &account{Username: "sam"}, &account{Username: "lee"}, &account{Username: "root", Admin: true}
	yes := url.Values{"confirm": {"yes"}}

	// Someone else's file, no viewer, and an unarchived file of the owner's.
	if w := postDelete(t, s, "sam__alpha__keyProject", yes, lee); w.Code != http.StatusForbidden {
		t.Errorf("another user: %d", w.Code)
	}
	if w := postDelete(t, s, "sam__alpha__keyProject", yes, nil); w.Code != http.StatusForbidden {
		t.Errorf("no viewer: %d", w.Code)
	}
	if w := postDelete(t, s, "sam__live__keyProject", yes, sam); w.Code != http.StatusBadRequest {
		t.Errorf("owner, not archived: %d", w.Code)
	}
	for _, id := range []string{"sam__alpha__keyProject", "lee__beta__keyProject", "sam__live__keyProject"} {
		if got := rowsOf(t, s, id); got != allRows {
			t.Errorf("%s rows after refusals: %s", id, got)
		}
	}

	if w := postDelete(t, s, "sam__alpha__keyProject", yes, sam); w.Code != http.StatusSeeOther {
		t.Errorf("owner: %d", w.Code)
	}
	if w := postDelete(t, s, "lee__beta__keyProject", yes, admin); w.Code != http.StatusSeeOther {
		t.Errorf("admin: %d", w.Code)
	}
	for _, id := range []string{"sam__alpha__keyProject", "lee__beta__keyProject"} {
		if got := rowsOf(t, s, id); got != noRows {
			t.Errorf("%s rows after delete: %s", id, got)
		}
	}
	if got := rowsOf(t, s, "sam__live__keyProject"); got != allRows {
		t.Errorf("live rows: %s", got)
	}
	out := logs.String()
	for _, want := range []string{
		`security: snapshot deleted account="sam" ip=192.0.2.1 id="sam__alpha__keyProject" by="sam"`,
		`security: snapshot deleted account="lee" ip=192.0.2.1 id="lee__beta__keyProject" by="root"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
}

// The Archived list on the settings page offers Delete with a required
// confirm box, and Unarchive that skips the box.
func TestSettingsArchivedListHasDelete(t *testing.T) {
	s := deleteFixture(t, "local")
	w := httptest.NewRecorder()
	s.settings(w, httptest.NewRequest("GET", "/settings", nil))
	body := w.Body.String()
	for _, want := range []string{
		`<input type="checkbox" name="confirm" value="yes" required>`,
		`<button name="action" value="delete" class="quiet">Delete</button>`,
		`<button name="action" value="unarchive" formnovalidate>Unarchive</button>`,
	} {
		if n := strings.Count(body, want); n != 2 { // alpha and beta, not live
			t.Errorf("%q appears %d times, want 2", want, n)
		}
	}
}
