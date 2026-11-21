package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// post runs a settings form through updateSettings, as the route does.
func postSettings(t *testing.T, s *server, change func(*http.Request) error, form url.Values, v *account) *httptest.ResponseRecorder {
	t.Helper()
	return postForm(t, s, s.updateSettings(change), "/settings/x", form, v)
}

func typeRows(t *testing.T, s *server) []string {
	t.Helper()
	return queryStrings(t, s.store, "SELECT name, color, position FROM project_types ORDER BY position")
}

func TestSettingsDefaultsFromStore(t *testing.T) {
	s := newTestServer(t, "local")
	types, err := s.loadProjectTypes()
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != len(defaultProjectTypes) {
		t.Fatalf("types = %v", types)
	}
	for i, d := range defaultProjectTypes {
		if types[i] != d {
			t.Errorf("type %d = %v, want %v", i, types[i], d)
		}
	}
	colors, err := s.loadPriorityColors()
	if err != nil {
		t.Fatal(err)
	}
	for p, c := range defaultPriorityColors {
		if colors[p] != c {
			t.Errorf("priority %s = %s, want %s", p, colors[p], c)
		}
	}
}

func TestChangeProjectTypes(t *testing.T) {
	s := newTestServer(t, "local")
	change := func(form url.Values) *httptest.ResponseRecorder {
		return postSettings(t, s, s.changeProjectTypes, form, nil)
	}

	if w := change(url.Values{"action": {"add"}, "name": {" client-work "}, "color": {"#ABCDEF"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	got := typeRows(t, s)
	if got[len(got)-1] != "client-work|#abcdef|4" {
		t.Errorf("added row: %v", got)
	}

	for name, form := range map[string]url.Values{
		"bad name":  {"action": {"add"}, "name": {"Client Work"}, "color": {"#abcdef"}},
		"duplicate": {"action": {"add"}, "name": {"client-work"}, "color": {"#abcdef"}},
		"bad color": {"action": {"add"}, "name": {"other"}, "color": {"red"}},
		"save gone": {"action": {"save"}, "name": {"nope"}, "color": {"#abcdef"}},
		"bad save":  {"action": {"save"}, "name": {"client-work"}, "color": {"nope"}},
		"unknown":   {"action": {"burn"}, "name": {"client-work"}},
	} {
		if w := change(form); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(typeRows(t, s)) != 5 {
		t.Errorf("a refused change altered the types: %v", typeRows(t, s))
	}

	if w := change(url.Values{"action": {"save"}, "name": {"client-work"}, "color": {"#000000"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", w.Code)
	}
	if got := typeRows(t, s); got[4] != "client-work|#000000|4" {
		t.Errorf("saved row: %v", got)
	}
	if w := change(url.Values{"action": {"remove"}, "name": {"side-project"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", w.Code)
	}
	sameStrings(t, "types after remove", typeRows(t, s),
		"key-project|#7c3aed|0", "experiment|#db2777|2", "just-for-fun|#b8a67e|3", "client-work|#000000|4")

	// Another add lands after the last position, even with a gap before it.
	change(url.Values{"action": {"add"}, "name": {"zed"}, "color": {"#111111"}})
	if got := typeRows(t, s); got[len(got)-1] != "zed|#111111|5" {
		t.Errorf("position after a gap: %v", got)
	}
}

// A type the page can't show (an invalid name) is kept for the user to fix,
// not lost when another type changes.
func TestChangeProjectTypesKeepsInvalidRows(t *testing.T) {
	s := newTestServer(t, "local")
	if _, err := s.store.db.Exec("INSERT INTO project_types (name, color, position) VALUES ('Bad Name', 'red', 9)"); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)
	types, err := s.loadProjectTypes()
	if err != nil || len(types) != len(defaultProjectTypes) {
		t.Fatalf("types = %v, %v", types, err)
	}
	s.loadProjectTypes() // logged once, not on every load
	if n := strings.Count(logs.String(), `"Bad Name" "red"`); n != 1 {
		t.Errorf("invalid type logged %d times:\n%s", n, logs)
	}
	postSettings(t, s, s.changeProjectTypes, url.Values{"action": {"remove"}, "name": {"experiment"}}, nil)
	if scanInt(t, s.store, "SELECT COUNT(*) FROM project_types WHERE name = 'Bad Name'") != 1 {
		t.Error("the invalid row was lost")
	}
}

func TestChangePriorityColors(t *testing.T) {
	s := newTestServer(t, "local")
	form := func() url.Values {
		return url.Values{"color-1": {"#111111"}, "color-2": {"#222222"}, "color-3": {"#333333"}, "color-4": {"#444444"}, "color-5": {"#555555"}}
	}
	if w := postSettings(t, s, s.changePriorityColors, form(), nil); w.Code != http.StatusSeeOther {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	colors, _ := s.loadPriorityColors()
	for p, want := range map[string]string{"1": "#111111", "2": "#222222", "3": "#333333", "4": "#444444", "5": "#555555"} {
		if colors[p] != want {
			t.Errorf("priority %s = %s, want %s", p, colors[p], want)
		}
	}
	bad := form()
	bad.Set("color-4", "blue")
	if w := postSettings(t, s, s.changePriorityColors, bad, nil); w.Code != http.StatusBadRequest {
		t.Errorf("bad color: %d", w.Code)
	}
	if colors, _ := s.loadPriorityColors(); colors["1"] != "#111111" {
		t.Error("a refused change was partly saved")
	}
}

// A settings change is one transaction: a failure part way leaves the old
// values, not a mix.
func TestSettingsChangeIsTransactional(t *testing.T) {
	s := newTestServer(t, "local")
	logs := captureLog(t)
	// The database refuses the last row the change writes.
	if _, err := s.store.db.Exec(`CREATE TRIGGER refuse_five BEFORE INSERT ON priority_colors
		WHEN NEW.priority = '5' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"color-1": {"#111111"}, "color-2": {"#222222"}, "color-3": {"#333333"}, "color-4": {"#444444"}, "color-5": {"#555555"}}
	w := postSettings(t, s, s.changePriorityColors, form, nil)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "Could not save the settings") {
		t.Errorf("failed save: %d", w.Code)
	}
	if !strings.Contains(logs.String(), "save settings:") {
		t.Errorf("failure not logged:\n%s", logs)
	}
	colors, _ := s.loadPriorityColors()
	for p, want := range defaultPriorityColors {
		if colors[p] != want {
			t.Errorf("priority %s = %s after a failed change, want the old %s", p, colors[p], want)
		}
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM priority_colors"); n != 5 {
		t.Errorf("%d rows after a failed change, want 5", n)
	}

	// The same for a type change: the add fails after the read.
	if _, err := s.store.db.Exec(`CREATE TRIGGER refuse_type BEFORE INSERT ON project_types
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	w = postSettings(t, s, s.changeProjectTypes, url.Values{"action": {"add"}, "name": {"extra"}, "color": {"#123456"}}, nil)
	if w.Code != http.StatusInternalServerError || len(typeRows(t, s)) != len(defaultProjectTypes) {
		t.Errorf("failed add: %d, types %v", w.Code, typeRows(t, s))
	}
}

func TestSettingsChecksPostAndViewer(t *testing.T) {
	colors := func() url.Values {
		return url.Values{"color-1": {"#111111"}, "color-2": {"#222222"}, "color-3": {"#333333"}, "color-4": {"#444444"}, "color-5": {"#555555"}}
	}
	unchanged := func(s *server) {
		t.Helper()
		if c, _ := s.loadPriorityColors(); c["1"] != defaultPriorityColors["1"] {
			t.Error("a refused change was saved")
		}
	}

	local := newTestServer(t, "local")
	forged := colors()
	forged.Set("csrf", "forged")
	if w := postSettings(t, local, local.changePriorityColors, forged, nil); w.Code != http.StatusForbidden {
		t.Errorf("forged token: %d", w.Code)
	}
	unchanged(local)

	// Cross-site posts are refused even with a valid token.
	r := httptest.NewRequest("POST", "/settings/priorities", strings.NewReader(colors().Encode()+"&csrf="+local.csrf))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	local.updateSettings(local.changePriorityColors)(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", w.Code)
	}
	unchanged(local)

	remote := newTestServer(t, "remote")
	if w := postSettings(t, remote, remote.changePriorityColors, colors(), &account{Username: "sam"}); w.Code != http.StatusForbidden {
		t.Errorf("non-admin on a remote: %d", w.Code)
	}
	if w := postSettings(t, remote, remote.changePriorityColors, colors(), nil); w.Code != http.StatusForbidden {
		t.Errorf("no viewer on a remote: %d", w.Code)
	}
	unchanged(remote)
	if w := postSettings(t, remote, remote.changePriorityColors, colors(), &account{Username: "admin", Admin: true}); w.Code != http.StatusSeeOther {
		t.Errorf("admin on a remote: %d", w.Code)
	}
	if c, _ := remote.loadPriorityColors(); c["1"] != "#111111" {
		t.Error("the admin's change was not saved")
	}
}

func TestChangeScanRoots(t *testing.T) {
	s := newTestServer(t, "local")
	l := s.mode.(*localMode)
	change := func(action, path string) int {
		return postSettings(t, s, l.changeScanRoots, url.Values{"action": {action}, "path": {path}}, nil).Code
	}
	roots := func() []string {
		r, err := readScanRoots(s.store.db)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if got := roots(); len(got) != 0 {
		t.Fatalf("a fresh install has scan roots: %v", got)
	}
	for _, p := range []string{"/home/a/code", " ~/work ", "~", "/home/a/more"} {
		if got := change("add", p); got != http.StatusSeeOther {
			t.Errorf("add %q: %d", p, got)
		}
	}
	sameStrings(t, "roots", roots(), "/home/a/code", "~/work", "~", "/home/a/more")
	if got := change("add", "/home/a/code"); got != http.StatusBadRequest {
		t.Errorf("duplicate: %d", got)
	}
	if got := change("add", "relative/dir"); got != http.StatusBadRequest {
		t.Errorf("relative: %d", got)
	}
	if got := change("burn", "/x"); got != http.StatusBadRequest {
		t.Errorf("unknown action: %d", got)
	}
	if got := change("remove", "~/work"); got != http.StatusSeeOther {
		t.Errorf("remove: %d", got)
	}
	sameStrings(t, "roots after remove", roots(), "/home/a/code", "~", "/home/a/more")
	change("add", "/later")
	sameStrings(t, "roots keep their order", roots(), "/home/a/code", "~", "/home/a/more", "/later")
}

func TestSettingsPageShowsStoredValues(t *testing.T) {
	s := newTestServer(t, "local")
	l := s.mode.(*localMode)
	postSettings(t, s, l.changeScanRoots, url.Values{"action": {"add"}, "path": {"/home/a/code"}}, nil)
	postSettings(t, s, s.changeProjectTypes, url.Values{"action": {"add"}, "name": {"client-work"}, "color": {"#abcdef"}}, nil)
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	insertState(t, s, "alpha__keyProject", stateRow{Priority: "2", PrioritySet: mustTime(t, t0), Archived: true})

	w := httptest.NewRecorder()
	s.settings(w, httptest.NewRequest("GET", "/settings", nil))
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("settings: %d", w.Code)
	}
	for _, want := range []string{"/home/a/code", "client-work", "#abcdef", "Alpha"} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
}

func TestRemoteSettingsAreMetaRows(t *testing.T) {
	s := newTestServer(t, "remote")
	m := s.mode.(*remoteMode)
	admin := &account{Username: "admin", Admin: true}
	// The error page a refused form shows lists accounts, so this remote
	// needs login.
	withLogin(t, s, "admin", "admin-password-long")

	if m.acceptAll() || m.maxProjects() != defaultMaxProjects {
		t.Fatalf("defaults: accept all %v, max %d", m.acceptAll(), m.maxProjects())
	}
	if w := postSettings(t, s, m.changeAcceptTypes, url.Values{"all": {"on"}}, admin); w.Code != http.StatusSeeOther {
		t.Fatalf("accept types: %d", w.Code)
	}
	if !m.acceptAll() {
		t.Error("accept_all_types not saved")
	}
	if w := postSettings(t, s, m.changeAcceptTypes, url.Values{}, admin); w.Code != http.StatusSeeOther || m.acceptAll() {
		t.Errorf("unticked: %d, accept all %v", w.Code, m.acceptAll())
	}
	// In order: the last accepted value, 0, is the one that must stick.
	for _, c := range []struct {
		max  string
		code int
	}{{"7", http.StatusSeeOther}, {"-1", http.StatusBadRequest}, {"x", http.StatusBadRequest}, {"100001", http.StatusBadRequest}, {"0", http.StatusSeeOther}} {
		if w := postSettings(t, s, m.changeMaxProjects, url.Values{"max": {c.max}}, admin); w.Code != c.code {
			t.Errorf("max %q: %d, want %d", c.max, w.Code, c.code)
		}
	}
	if m.maxProjects() != 0 {
		t.Errorf("max_projects_per_account 0 (no limit) read as %d", m.maxProjects())
	}
	setMeta(s.store.db, "max_projects_per_account", "7")
	if m.maxProjects() != 7 {
		t.Errorf("max = %d", m.maxProjects())
	}
	// A stored value that is not a count falls back to the default.
	setMeta(s.store.db, "max_projects_per_account", "lots")
	if m.maxProjects() != defaultMaxProjects {
		t.Errorf("max = %d for junk", m.maxProjects())
	}
}

// remoteServer is a stand-in remote: it states its types and records every
// push it receives.
type pushedFile struct {
	id  string
	req pushRequest
}

func fakeRemote(t *testing.T, types typesResponse) (*httptest.Server, *[]pushedFile) {
	t.Helper()
	var pushed []pushedFile
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/types", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer spk_key" {
			http.Error(w, "unknown API key", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(types)
	})
	mux.HandleFunc("PUT /api/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req pushRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		pushed = append(pushed, pushedFile{r.PathValue("id"), req})
		json.NewEncoder(w).Encode(pushResponse{Priority: "3", PrioritySet: mustTime(t, t1)})
	})
	mux.HandleFunc("GET /api/priorities", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]priorityEntry{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &pushed
}

func TestChangeRemotes(t *testing.T) {
	s := newTestServer(t, "local")
	l := s.mode.(*localMode)
	srv, _ := fakeRemote(t, typesResponse{Types: []string{"key-project", "side-project"}})
	change := func(form url.Values) *httptest.ResponseRecorder {
		return postSettings(t, s, l.changeRemotes, form, nil)
	}
	remotes := func() []remoteConfig {
		r, err := readRemotes(s.store.db)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	add := url.Values{"action": {"add"}, "name": {"work"}, "url": {srv.URL + "/"}, "key": {" spk_key "}}
	if w := change(add); w.Code != http.StatusSeeOther {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	got := remotes()
	if len(got) != 1 || got[0].Name != "work" || got[0].URL != srv.URL || got[0].Key != "spk_key" || len(got[0].Types) != 0 {
		t.Fatalf("remotes = %+v", got)
	}
	if w := change(add); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already exists") {
		t.Errorf("duplicate: %d", w.Code)
	}
	for name, form := range map[string]url.Values{
		"bad name": {"action": {"add"}, "name": {"Work Two"}, "url": {srv.URL}, "key": {"spk_key"}},
		"bad url":  {"action": {"add"}, "name": {"two"}, "url": {"ftp://x"}, "key": {"spk_key"}},
		"bad key":  {"action": {"add"}, "name": {"two"}, "url": {srv.URL}, "key": {"wrong"}},
		"unknown":  {"action": {"burn"}, "name": {"work"}},
		"gone":     {"action": {"types"}, "name": {"nope"}},
	} {
		if w := change(form); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(remotes()) != 1 {
		t.Errorf("a refused add stored a remote: %+v", remotes())
	}

	// Types: only ones the remote accepts can be newly ticked.
	if w := change(url.Values{"action": {"types"}, "name": {"work"}, "type": {"key-project", "side-project"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("types: %d %s", w.Code, w.Body)
	}
	sameStrings(t, "types", remotes()[0].Types, "key-project", "side-project")
	if w := change(url.Values{"action": {"types"}, "name": {"work"}, "type": {"key-project", "experiment"}}); w.Code != http.StatusBadRequest {
		t.Errorf("a type the remote does not accept: %d", w.Code)
	}
	sameStrings(t, "types after a refusal", remotes()[0].Types, "key-project", "side-project")
	// Unticking needs no answer from the remote.
	srv.Close()
	if w := change(url.Values{"action": {"types"}, "name": {"work"}, "type": {"side-project"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("untick: %d %s", w.Code, w.Body)
	}
	sameStrings(t, "types after unticking", remotes()[0].Types, "side-project")

	// Removing drops the remote, its types and its sync records.
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	insertState(t, s, "alpha__keyProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0)})
	if _, err := s.store.db.Exec("INSERT INTO sync_records (id, remote, hash) VALUES ('alpha__keyProject', 'work', 'h')"); err != nil {
		t.Fatal(err)
	}
	if w := change(url.Values{"action": {"remove"}, "name": {"work"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", w.Code)
	}
	if len(remotes()) != 0 || scanInt(t, s.store, "SELECT COUNT(*) FROM remote_types") != 0 || scanInt(t, s.store, "SELECT COUNT(*) FROM sync_records") != 0 {
		t.Error("removing a remote left rows behind")
	}
}

// postRoute sends a form through the whole handler, as the settings page's
// forms are sent: the page's own CSRF token unless the form has one, and a
// session when sessionID is set.
func postRoute(h http.Handler, s *server, path string, form url.Values, v *account, sessionID string) *httptest.ResponseRecorder {
	if form.Get("csrf") == "" {
		form.Set("csrf", s.csrfToken(v))
	}
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Host = "localhost:9140"
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if sessionID != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAutosparkCheckbox(t *testing.T) {
	s := newTestServer(t, "local")
	h := s.routes()
	checkbox := `<input type="checkbox" name="every_git_repo" checked>`
	meta := func() []string {
		return queryStrings(t, s.store, "SELECT value FROM meta WHERE key = 'every_git_repo'")
	}
	checked := func() bool {
		t.Helper()
		w := get(h, "/settings", "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `name="every_git_repo"`) {
			t.Fatalf("settings: %d, no checkbox", w.Code)
		}
		return strings.Contains(w.Body.String(), checkbox)
	}
	apiValue := func() bool {
		t.Helper()
		l := s.mode.(*localMode)
		w := httptest.NewRecorder()
		l.apiAutospark(w, httptest.NewRequest("GET", "/api/autospark", nil))
		return strings.Contains(w.Body.String(), `"every_git_repo":true`)
	}

	// No row yet: shown checked, as the API's default.
	if len(meta()) != 0 || !checked() || !apiValue() {
		t.Fatalf("default: row %v, checked %v, api %v", meta(), checked(), apiValue())
	}

	// An unticked box sends no field.
	if w := postRoute(h, s, "/settings/autospark", url.Values{}, nil, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/settings" {
		t.Fatalf("untick: %d %s", w.Code, w.Header().Get("Location"))
	}
	sameStrings(t, "meta", meta(), "false")
	if checked() || apiValue() {
		t.Error("the page or the API still says on after unticking")
	}

	if w := postRoute(h, s, "/settings/autospark", url.Values{"every_git_repo": {"on"}}, nil, ""); w.Code != http.StatusSeeOther {
		t.Fatalf("tick: %d", w.Code)
	}
	sameStrings(t, "meta", meta(), "true")
	if !checked() || !apiValue() {
		t.Error("the page or the API says off after ticking")
	}

	// A stored value that is not a boolean reads as the default.
	if _, err := s.store.db.Exec("UPDATE meta SET value = 'maybe' WHERE key = 'every_git_repo'"); err != nil {
		t.Fatal(err)
	}
	if !checked() || !apiValue() {
		t.Error("a bad stored value is not read as on")
	}

	// CSRF: a forged token and a cross-site post change nothing.
	postRoute(h, s, "/settings/autospark", url.Values{}, nil, "")
	before := meta()
	if w := postRoute(h, s, "/settings/autospark", url.Values{"csrf": {"forged"}, "every_git_repo": {"on"}}, nil, ""); w.Code != http.StatusForbidden {
		t.Errorf("forged token: %d", w.Code)
	}
	r := httptest.NewRequest("POST", "/settings/autospark", strings.NewReader("every_git_repo=on&csrf="+s.csrf))
	r.Host = "localhost:9140"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	cross := httptest.NewRecorder()
	h.ServeHTTP(cross, r)
	if cross.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", cross.Code)
	}
	sameStrings(t, "meta after refused posts", meta(), before...)
}

// noSettingsMode is a mode whose viewers may not change settings.
type noSettingsMode struct{ mode }

func (noSettingsMode) canEditSettings(*account) bool { return false }

func TestLocalSettingsRoutesCheckTheViewer(t *testing.T) {
	f := newAPIFixture(t)
	s := f.s
	old := f.key

	// canEditSettings is enforced by the wrapper the routes use.
	s.mode = noSettingsMode{f.l}
	for name, change := range map[string]func(*http.Request) error{"autospark": f.l.changeAutospark, "local-key": f.l.changeLocalKey} {
		if w := postForm(t, s, s.updateSettings(change), "/settings/"+name, url.Values{}, nil); w.Code != http.StatusForbidden {
			t.Errorf("%s without the right to change settings: %d", name, w.Code)
		}
	}
	if f.readKey(t) != old || len(queryStrings(t, s.store, "SELECT value FROM meta WHERE key = 'every_git_repo'")) != 0 {
		t.Error("a refused post changed something")
	}
	s.mode = f.l

	// Login on: no session, no change.
	s.cfg.MinPassword = 15
	withLogin(t, s, "admin", "admin-password-long")
	h := s.routes()
	for _, path := range []string{"/settings/autospark", "/settings/local-key"} {
		w := postRoute(h, s, path, url.Values{}, nil, "")
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
			t.Errorf("%s without a session: %d %s", path, w.Code, w.Header().Get("Location"))
		}
	}
	if f.readKey(t) != old || len(queryStrings(t, s.store, "SELECT value FROM meta WHERE key = 'every_git_repo'")) != 0 {
		t.Error("a post without a session changed something")
	}
	// With a session and the account's token, both work.
	id, err := s.auth.sessions.create("admin")
	if err != nil {
		t.Fatal(err)
	}
	admin := &account{Username: "admin", Admin: true}
	if acct := s.auth.sessionAccount(func() *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: id})
		return r
	}()); acct != nil {
		admin = acct
	}
	if w := postRoute(h, s, "/settings/autospark", url.Values{}, admin, id); w.Code != http.StatusSeeOther {
		t.Errorf("autospark with a session: %d", w.Code)
	}
	if w := postRoute(h, s, "/settings/local-key", url.Values{}, admin, id); w.Code != http.StatusSeeOther {
		t.Errorf("local-key with a session: %d", w.Code)
	}
	if f.readKey(t) == old {
		t.Error("the key was not replaced")
	}
}

// A remote has neither route.
func TestRemoteHasNoLocalSettingsRoutes(t *testing.T) {
	s, _, admin := remoteFixture(t)
	h := s.routes()
	id, err := s.auth.sessions.create("admin")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/settings/autospark", "/settings/local-key"} {
		if w := postRoute(h, s, path, url.Values{}, admin, id); w.Code != http.StatusNotFound {
			t.Errorf("%s on a remote: %d", path, w.Code)
		}
	}
	page := get(h, "/settings", id).Body.String()
	for _, absent := range []string{"New key", "every_git_repo", "connection.json"} {
		if strings.Contains(page, absent) {
			t.Errorf("a remote's settings page has %q", absent)
		}
	}
}

func TestNewKeyRotatesAndNeverShowsTheKey(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)
	h := f.s.routes()
	f.h = h
	old := f.key
	if w := f.call("GET", "/api/types", old, "198.51.100.1", nil); w.Code != 200 {
		t.Fatalf("old key before: %d", w.Code)
	}

	page := get(h, "/settings", "")
	if !strings.Contains(page.Body.String(), `action="/settings/local-key"`) || !strings.Contains(page.Body.String(), "connection.json") || !strings.Contains(page.Body.String(), ">New key</button>") {
		t.Fatalf("the Skill key row is missing:\n%s", page.Body)
	}

	w := postRoute(h, f.s, "/settings/local-key", url.Values{}, nil, "")
	if w.Code != http.StatusSeeOther {
		t.Fatalf("New key: %d %s", w.Code, w.Body)
	}
	loc := w.Header().Get("Location")
	if loc != "/settings?notice=key-replaced" {
		t.Errorf("redirect to %q", loc)
	}
	fresh := f.readKey(t)
	if fresh == old || !strings.HasPrefix(fresh, "spk_") {
		t.Fatalf("key after: %q", fresh)
	}
	if got := fileMode(t, f.conn); got != 0o600 {
		t.Errorf("connection.json mode %o", got)
	}
	if w := f.call("GET", "/api/types", old, "198.51.100.2", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("old key after: %d, want 401", w.Code)
	}
	if w := f.call("GET", "/api/types", fresh, "198.51.100.3", nil); w.Code != 200 {
		t.Errorf("new key: %d", w.Code)
	}

	// The flash says what happened, and the key is nowhere.
	flash := get(h, loc, "")
	if !strings.Contains(flash.Body.String(), "The skill key was replaced and connection.json was rewritten") {
		t.Errorf("no flash:\n%s", flash.Body)
	}
	if get(h, "/settings", "").Body.String() == flash.Body.String() {
		t.Error("the flash stays on a plain reload")
	}
	// Only fixed messages: an unknown code shows nothing.
	if strings.Contains(get(h, "/settings?notice=%3Cb%3Ehi", "").Body.String(), "<b>hi") {
		t.Error("an unknown notice code is shown")
	}
	for name, text := range map[string]string{
		"post body": w.Body.String(), "post headers": fmt.Sprint(w.Header()),
		"flash": flash.Body.String(), "flash headers": fmt.Sprint(flash.Header()),
		"settings": get(h, "/settings", "").Body.String(), "index": get(h, "/", "").Body.String(),
		"log": logs.String(),
	} {
		if strings.Contains(text, old) || strings.Contains(text, fresh) || strings.Contains(text, strings.TrimPrefix(fresh, "spk_")) {
			t.Errorf("%s carries a key", name)
		}
	}
	if !strings.Contains(logs.String(), "security: local API key replaced") {
		t.Errorf("no rotation line:\n%s", logs)
	}
}
