package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testLocalURL = "http://localhost:9140"

// apiFixture is a local with its connection.json written, and the local API
// behind the same edge as every page. key is the plaintext key from the file.
type apiFixture struct {
	s    *server
	l    *localMode
	h    http.Handler
	key  string
	conn string // path of connection.json
}

func newAPIFixture(t *testing.T) *apiFixture {
	t.Helper()
	s := newTestServer(t, "local")
	s.cfg.PenaltyStart, s.cfg.LockoutAfter, s.cfg.APIRate = 4, 11, 120
	s.cfg.LocalURL = testLocalURL
	l := s.mode.(*localMode)
	if err := l.ensureConnection(); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	l.apiRoutes(mux)
	f := &apiFixture{s: s, l: l, h: s.edge(mux), conn: filepath.Join(s.cfg.Root, connectionFile)}
	f.key = f.readKey(t)
	return f
}

func (f *apiFixture) readKey(t *testing.T) string {
	t.Helper()
	c, ok := readConnection(f.conn)
	if !ok {
		t.Fatal("connection.json is missing or unreadable")
	}
	return c.Key
}

// call sends a request to the API as the host's client would, from addr
// (each address has its own penalties). body is marshaled as JSON unless it
// is a string or []byte, which goes as is. Content-Type is application/json
// when there is a body.
func (f *apiFixture) call(method, path, key, addr string, body any, mods ...func(*http.Request)) *httptest.ResponseRecorder {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		data, _ := json.Marshal(b)
		rd = bytes.NewReader(data)
	}
	r := httptest.NewRequest(method, path, rd)
	r.Host = "localhost:9140"
	r.RemoteAddr = addr + ":4000"
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, m := range mods {
		m(r)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

// do is call with the right key from an address of its own.
func (f *apiFixture) do(method, path string, body any, mods ...func(*http.Request)) *httptest.ResponseRecorder {
	return f.call(method, path, f.key, "127.0.0.1", body, mods...)
}

func (f *apiFixture) post(content, path string, keepNewer bool) *httptest.ResponseRecorder {
	return f.do("POST", "/api/snapshots", snapshotPost{Content: content, Path: path, KeepNewer: keepNewer})
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("reply is not the expected JSON: %v\n%s", err, w.Body)
	}
	return v
}

func TestLocalKeyRequired(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)

	if w := f.call("GET", "/api/types", "", "203.0.113.1", nil); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "missing API key") {
		t.Errorf("no key: %d %s", w.Code, w.Body)
	}
	if w := f.call("GET", "/api/types", "spk_wrong", "203.0.113.2", nil); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "unknown API key") {
		t.Errorf("wrong key: %d %s", w.Code, w.Body)
	}
	// A key that is only the hash of the right one is no better.
	if w := f.call("GET", "/api/types", tokenHash(f.key), "203.0.113.3", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("the stored hash as the key: %d", w.Code)
	}
	// Other schemes and cookies are not keys.
	if w := f.call("GET", "/api/types", "", "203.0.113.4", nil, func(r *http.Request) {
		r.Header.Set("Authorization", "Basic "+f.key)
		r.AddCookie(&http.Cookie{Name: "spark_session", Value: "anything"})
	}); w.Code != http.StatusUnauthorized {
		t.Errorf("Basic scheme and a cookie: %d", w.Code)
	}
	if w := f.call("GET", "/api/types", f.key, "203.0.113.5", nil); w.Code != http.StatusOK {
		t.Errorf("right key: %d %s", w.Code, w.Body)
	}
	for _, line := range []string{
		`security: local api key rejected account="" ip=203.0.113.1 failures="1"`,
		`security: local api key rejected account="" ip=203.0.113.2 failures="1"`,
	} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("log lacks %q:\n%s", line, logs)
		}
	}
	if strings.Contains(logs.String(), f.key) || strings.Contains(logs.String(), "spk_wrong") {
		t.Errorf("a key was logged:\n%s", logs)
	}
}

// Login state plays no part: the routes work with login off and on, without a
// session, registered through the mode's own routes.
func TestLocalAPIIgnoresLogin(t *testing.T) {
	for _, login := range []bool{false, true} {
		f := newAPIFixture(t)
		if login {
			s := f.s
			s.cfg.MinPassword = 15
			withLogin(t, s, "terry", "a-long-enough-password")
		}
		mux := http.NewServeMux()
		f.l.routes(mux)
		f.h = f.s.edge(mux)
		if w := f.do("GET", "/api/types", nil); w.Code != http.StatusOK {
			t.Errorf("login %v: GET /api/types: %d %s", login, w.Code, w.Body)
		}
		if w := f.call("GET", "/api/types", "", "203.0.113.7", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("login %v: no key: %d, want 401, not a redirect to /login", login, w.Code)
		}
	}
}

func TestLocalKeyPenalties(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)
	f.s.cfg.PenaltyStart, f.s.cfg.LockoutAfter = 0, 2
	bad := "203.0.113.9"

	if w := f.call("GET", "/api/types", "wrong", bad, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", w.Code)
	}
	// The wait applies even to the right key, and the answer says how long.
	w := f.call("GET", "/api/types", f.key, bad, nil)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "try again in") {
		t.Fatalf("right key during the wait: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	// Another address is not affected.
	if w := f.call("GET", "/api/types", f.key, "203.0.113.10", nil); w.Code != http.StatusOK {
		t.Errorf("another address: %d", w.Code)
	}

	// The wait ends; a second wrong key locks the address.
	expire := func() {
		t.Helper()
		if _, err := f.s.store.db.Exec("UPDATE lockouts SET until = ?", timeText(time.Now().Add(-time.Minute))); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	if w := f.call("GET", "/api/types", "wrong", bad, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("second wrong key: %d", w.Code)
	}
	w = f.call("GET", "/api/types", f.key, bad, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "web unlock --ip "+bad) {
		t.Errorf("locked: %d %s", w.Code, w.Body)
	}
	for _, want := range []string{
		`security: local api key rejected account="" ip=203.0.113.9 failures="2"`,
		`security: api ip blocked account="" ip=203.0.113.9 failures="2"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}

	// `web unlock --ip` clears it, from the same table the remote API uses.
	if ok, err := unlockIn(f.s.store, true, bad); err != nil || !ok {
		t.Fatalf("unlock: %v %v", ok, err)
	}
	if w := f.call("GET", "/api/types", f.key, bad, nil); w.Code != http.StatusOK {
		t.Errorf("after unlock: %d", w.Code)
	}
	// A right key clears earlier failures.
	if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM lockouts WHERE kind = 'ip' AND key = ?", bad); n != 0 {
		t.Errorf("%d lockout rows after a right key", n)
	}
}

func TestLocalRateLimit(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)
	f.s.cfg.APIRate = 2
	var codes []int
	var last *httptest.ResponseRecorder
	for i := 0; i < 3; i++ {
		last = f.do("GET", "/api/types", nil)
		codes = append(codes, last.Code)
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != http.StatusTooManyRequests {
		t.Fatalf("codes %v, want 200 200 429", codes)
	}
	if last.Header().Get("Retry-After") == "" || !strings.Contains(last.Body.String(), "2 a minute") {
		t.Errorf("throttled reply: %q %s", last.Header().Get("Retry-After"), last.Body)
	}
	if !strings.Contains(logs.String(), `security: local api throttled account="" ip=127.0.0.1 rate_per_minute="2"`) {
		t.Errorf("no throttle line:\n%s", logs)
	}
	f.s.rate.mu.Lock()
	_, hasLocal := f.s.rate.buckets["local"]
	f.s.rate.mu.Unlock()
	if !hasLocal {
		t.Error("the local bucket was not used")
	}
	// Valid calls that were throttled are not wrong keys.
	if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM lockouts"); n != 0 {
		t.Errorf("%d lockout rows after throttled right keys", n)
	}
	// Rate 0 is no limit.
	f.s.cfg.APIRate = 0
	for i := 0; i < 5; i++ {
		if w := f.do("GET", "/api/types", nil); w.Code != 200 {
			t.Fatalf("rate 0: call %d got %d", i, w.Code)
		}
	}
}

func TestLocalTypes(t *testing.T) {
	f := newAPIFixture(t)
	w := f.do("GET", "/api/types", nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	got := decode[typesResponse](t, w)
	if got.All || strings.Join(got.Types, ",") != "key-project,side-project,experiment,just-for-fun" {
		t.Errorf("types = %+v", got)
	}
	if got.Limits == nil || *got.Limits != (apiLimits{RatePerMinute: 120, MaxFileBytes: 128 << 10}) {
		t.Errorf("limits = %+v", got.Limits)
	}
	// The same field names as the remote's reply.
	var raw map[string]any
	json.Unmarshal(w.Body.Bytes(), &raw)
	for _, k := range []string{"all", "types", "limits"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("reply has no %q: %s", k, w.Body)
		}
	}
}

func demoSnapshot(project, typ, updated string) string {
	return snapshotText(project, typ, updated)
}

func TestPostSnapshotValidation(t *testing.T) {
	f := newAPIFixture(t)
	ok := demoSnapshot("Alpha", "key-project", t0)
	cases := []struct {
		name    string
		req     any
		mods    []func(*http.Request)
		code    int
		message string
	}{
		{"content over the limit", snapshotPost{Content: ok + strings.Repeat("x", 128<<10), Path: "/p"}, nil, 413, "larger than the limit of 128 KB"},
		{"body far over the limit", snapshotPost{Content: strings.Repeat("x", 3*(128<<10)), Path: "/p"}, nil, 413, "larger than the limit of 128 KB"},
		{"not a snapshot", snapshotPost{Content: "just text", Path: "/p"}, nil, 422, "snapshot rejected: missing front matter"},
		{"missing description", snapshotPost{Content: "---\nproject: A\nlast_updated: " + t0 + "\nproject_type: key-project\n---\n", Path: "/p"}, nil, 422, "project and description are required"},
		{"bad last_updated", snapshotPost{Content: strings.Replace(ok, t0, "yesterday", 1), Path: "/p"}, nil, 422, `last_updated "yesterday" is not an ISO 8601 timestamp`},
		{"unlisted type", snapshotPost{Content: demoSnapshot("Alpha", "nonsense", t0), Path: "/p"}, nil, 422, `project_type "nonsense" is not one of this Spark's project types (key-project, side-project, experiment, just-for-fun)`},
		{"no card name", snapshotPost{Content: demoSnapshot(`"!!!"`, "key-project", t0), Path: "/p"}, nil, 422, "at least one letter or digit"},
		{"relative path", snapshotPost{Content: ok, Path: "proj"}, nil, 422, "absolute path"},
		{"empty path", snapshotPost{Content: ok, Path: ""}, nil, 422, "absolute path"},
		{"NUL in path", snapshotPost{Content: ok, Path: "/p/\x00x"}, nil, 422, "NUL"},
		{"path too long", snapshotPost{Content: ok, Path: "/" + strings.Repeat("a", 4096)}, nil, 422, "longer than 4096 bytes"},
		{"not JSON", "content=1", nil, 400, "JSON object"},
		{"wrong field type", `{"content": 5}`, nil, 400, "JSON object"},
		{"no content type", snapshotPost{Content: ok, Path: "/p"}, []func(*http.Request){func(r *http.Request) { r.Header.Del("Content-Type") }}, 415, "application/json"},
		{"text/plain", snapshotPost{Content: ok, Path: "/p"}, []func(*http.Request){func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }}, 415, "application/json"},
		{"form", snapshotPost{Content: ok, Path: "/p"}, []func(*http.Request){func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }}, 415, "application/json"},
	}
	for _, c := range cases {
		w := f.do("POST", "/api/snapshots", c.req, c.mods...)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.message) {
			t.Errorf("%s: %d %q, want %d containing %q", c.name, w.Code, w.Body.String(), c.code, c.message)
		}
	}
	for _, table := range []string{"snapshots", "file_state", "paths"} {
		if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("rejected posts left %d rows in %s", n, table)
		}
	}

	// A charset parameter is fine.
	w := f.do("POST", "/api/snapshots", snapshotPost{Content: ok, Path: "/p"}, func(r *http.Request) {
		r.Header.Set("Content-Type", "application/json; charset=utf-8")
	})
	if w.Code != 200 {
		t.Errorf("charset parameter: %d %s", w.Code, w.Body)
	}
	// Content exactly at the limit is accepted.
	atLimit := ok + strings.Repeat("y", 128<<10-len(ok))
	if w := f.post(atLimit, "/p2", false); w.Code != 200 {
		t.Errorf("content at the limit: %d %s", w.Code, w.Body)
	}
}

func TestPostSnapshotStoresAsSent(t *testing.T) {
	f := newAPIFixture(t)
	// CRLF, a quoted multi-word name with punctuation, no final newline.
	content := "---\r\nproject: \"Spark / Web App\"\r\ndescription: d\r\nlast_updated: " + t0 + "\r\nproject_type: key-project\r\n---\r\n\r\n# Overview\r\n\r\nno newline"
	before := time.Now().UTC().Add(-time.Second)
	w := f.post(content, "/home/me/spark", false)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	var raw map[string]any
	json.Unmarshal(w.Body.Bytes(), &raw)
	if len(raw) != 3 || raw["id"] != "sparkWebApp__keyProject" || raw["stored"] != true || raw["last_updated"] != t0 {
		t.Errorf("reply = %v", raw)
	}

	var gotContent []byte
	var owner, updated, received string
	if err := f.s.store.db.QueryRow("SELECT owner, content, last_updated, received_at FROM snapshots WHERE id = 'sparkWebApp__keyProject'").Scan(&owner, &gotContent, &updated, &received); err != nil {
		t.Fatal(err)
	}
	if string(gotContent) != content || owner != "" || updated != t0 {
		t.Errorf("row: owner %q, updated %q, content equal %v", owner, updated, string(gotContent) == content)
	}
	if at, err := parseTime(received); err != nil || at.Before(before) {
		t.Errorf("received_at %q", received)
	}
	sameStrings(t, "paths", queryStrings(t, f.s.store, "SELECT path, id FROM paths"), "/home/me/spark|sparkWebApp__keyProject")
	e, err := getFileState(f.s.store.db, "sparkWebApp__keyProject")
	if err != nil || e == nil || e.Priority != "3" || e.Archived || e.PrioritySet.Before(before) {
		t.Errorf("state = %+v, %v", e, err)
	}

	// The sync loop is asked to push.
	select {
	case <-f.l.kick:
	default:
		t.Error("the sync loop was not kicked")
	}
	// The card loads from the stored bytes.
	projects, err := f.s.loadProjects()
	if err != nil || len(projects) != 1 || projects[0].Name != "Spark / Web App" || projects[0].Priority != "3" {
		t.Errorf("projects = %+v, %v", projects, err)
	}
	// And the id is the same one a remote would derive from the snapshot.
	if !localFileRe.MatchString("sparkWebApp__keyProject") {
		t.Error("derived id is not a valid sync id")
	}
}

func TestPostSnapshotKeepNewer(t *testing.T) {
	f := newAPIFixture(t)
	const id = "alpha__keyProject"
	at := func(updated string) string { return demoSnapshot("Alpha", "key-project", updated) }
	stored := func() string {
		var c []byte
		if err := f.s.store.db.QueryRow("SELECT content FROM snapshots WHERE id = ?", id).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return string(c)
	}
	reply := func(w *httptest.ResponseRecorder) snapshotPostResponse {
		t.Helper()
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return decode[snapshotPostResponse](t, w)
	}
	if r := reply(f.post(at(t1), "/a", true)); !r.Stored || r.LastUpdated != t1 {
		t.Errorf("first post with keep_newer (no snapshot yet): %+v", r)
	}
	<-f.l.kick

	// Older: kept the stored one, and said which time is now stored.
	if r := reply(f.post(at(t0), "/b", true)); r.Stored || r.LastUpdated != t1 || r.ID != id {
		t.Errorf("older with keep_newer: %+v", r)
	}
	if stored() != at(t1) {
		t.Error("an older snapshot replaced the newer one")
	}
	select {
	case <-f.l.kick:
		t.Error("the sync loop was kicked though nothing was stored")
	default:
	}
	// The folder is linked all the same.
	sameStrings(t, "paths", queryStrings(t, f.s.store, "SELECT path, id FROM paths ORDER BY path"), "/a|"+id, "/b|"+id)

	// Equal is not newer.
	if r := reply(f.post(at(t1)+"\nedited", "/b", true)); r.Stored {
		t.Errorf("same time with keep_newer: %+v", r)
	}
	// Times compare as times, not as text: 10:00 at -05:00 is 15:00Z, after t1 (2026-03-02 is a day later, so use the same day).
	sameDay := "2026-03-02T09:00:00-05:00" // 14:00Z, after t1's 11:30Z
	if r := reply(f.post(at(sameDay), "/b", true)); !r.Stored || r.LastUpdated != sameDay {
		t.Errorf("newer in another offset: %+v", r)
	}
	if r := reply(f.post(at("2026-03-02T13:00:00+02:00"), "/b", true)); r.Stored || r.LastUpdated != sameDay {
		t.Errorf("older in another offset (11:00Z): %+v", r)
	}
	// Without keep_newer, the post always replaces.
	if r := reply(f.post(at(t0), "/b", false)); !r.Stored || r.LastUpdated != t0 || stored() != at(t0) {
		t.Errorf("older without keep_newer: %+v", r)
	}
	// A stored value that is not a time counts as older.
	for _, junk := range []string{"garbage", ""} {
		if _, err := f.s.store.db.Exec("UPDATE snapshots SET last_updated = ? WHERE id = ?", junk, id); err != nil {
			t.Fatal(err)
		}
		if r := reply(f.post(at(t0), "/b", true)); !r.Stored || r.LastUpdated != t0 {
			t.Errorf("stored %q with keep_newer: %+v", junk, r)
		}
	}
}

func TestPostSnapshotStateUntouchedForExistingCards(t *testing.T) {
	f := newAPIFixture(t)
	const id = "alpha__keyProject"
	if w := f.post(demoSnapshot("Alpha", "key-project", t0), "/a", false); w.Code != 200 {
		t.Fatal(w.Body)
	}
	set := mustTime(t, t1)
	at := mustTime(t, "2026-05-01T00:00:00Z")
	insertState2 := stateRow{Priority: "1", PrioritySet: set, Archived: true, ArchiveAt: &at}
	if err := putFileState(f.s.store.db, id, &insertState2); err != nil {
		t.Fatal(err)
	}
	for _, keep := range []bool{false, true} {
		if w := f.post(demoSnapshot("Alpha", "key-project", "2027-01-01T00:00:00Z"), "/a", keep); w.Code != 200 {
			t.Fatal(w.Body)
		}
		e, err := getFileState(f.s.store.db, id)
		if err != nil || e == nil || e.Priority != "1" || !e.PrioritySet.Equal(set) || !e.Archived || e.ArchiveAt == nil || !e.ArchiveAt.Equal(at) {
			t.Fatalf("keep_newer %v: state = %+v, %v", keep, e, err)
		}
	}
	// A different card is new and starts at 3.
	if w := f.post(demoSnapshot("Alpha", "side-project", t0), "/a", false); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if e, _ := getFileState(f.s.store.db, "alpha__sideProject"); e == nil || e.Priority != "3" {
		t.Errorf("new card's state = %+v", e)
	}
	if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM file_state"); n != 2 {
		t.Errorf("%d state rows", n)
	}
}

func TestPostSnapshotPaths(t *testing.T) {
	f := newAPIFixture(t)
	x := demoSnapshot("Alpha", "key-project", t0)
	y := demoSnapshot("Beta", "key-project", t1)
	links := func() []string {
		return queryStrings(t, f.s.store, "SELECT path, id FROM paths ORDER BY path")
	}
	f.post(x, "/work/a", false)
	linkedAt := queryStrings(t, f.s.store, "SELECT linked_at FROM paths WHERE path = '/work/a'")[0]
	f.post(x, "/work/a-copy", false)
	sameStrings(t, "two folders, one card", links(), "/work/a|alpha__keyProject", "/work/a-copy|alpha__keyProject")

	// The same folder posted again keeps its link time.
	time.Sleep(2 * time.Millisecond)
	f.post(x+"\nmore", "/work/a", false)
	if got := queryStrings(t, f.s.store, "SELECT linked_at FROM paths WHERE path = '/work/a'")[0]; got != linkedAt {
		t.Errorf("linked_at changed on a repost: %s -> %s", linkedAt, got)
	}

	// A folder posted for another card moves to it.
	f.post(y, "/work/a", false)
	sameStrings(t, "moved", links(), "/work/a|beta__keyProject", "/work/a-copy|alpha__keyProject")
	if got := queryStrings(t, f.s.store, "SELECT linked_at FROM paths WHERE path = '/work/a'")[0]; got == linkedAt {
		t.Error("linked_at did not change when the folder moved")
	}
	if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM snapshots"); n != 2 {
		t.Errorf("%d snapshots", n)
	}
}

func TestSnapshotByPath(t *testing.T) {
	f := newAPIFixture(t)
	content := "---\r\nproject: Alpha\r\ndescription: d\r\nlast_updated: " + t0 + "\r\nproject_type: key-project\r\n---\r\n\r\n# Overview\r\n\r\n  trailing spaces  \r\nno newline"
	path := "/work/my project & more/ä"
	f.post(content, path, false)

	get := func(p string) *httptest.ResponseRecorder {
		return f.do("GET", "/api/snapshots/by-path?"+url.Values{"path": {p}}.Encode(), nil)
	}
	w := get(path)
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if !bytes.Equal(w.Body.Bytes(), []byte(content)) {
		t.Errorf("body is not byte for byte what was posted:\n%q\n%q", w.Body.String(), content)
	}
	for _, p := range []string{"/work/other", "/work/my project & more", path + "/"} {
		if w := get(p); w.Code != http.StatusNotFound {
			t.Errorf("%q: %d, want 404", p, w.Code)
		}
	}
	if w := f.do("GET", "/api/snapshots/by-path", nil); w.Code != http.StatusBadRequest {
		t.Errorf("no path: %d", w.Code)
	}
	// The link is there but the snapshot is gone.
	if _, err := f.s.store.db.Exec("DELETE FROM snapshots"); err != nil {
		t.Fatal(err)
	}
	if w := get(path); w.Code != http.StatusNotFound {
		t.Errorf("snapshot gone: %d, want 404", w.Code)
	}
}

func TestAutosparkListing(t *testing.T) {
	f := newAPIFixture(t)
	type linked = linkedFolder
	list := func() autosparkResponse {
		t.Helper()
		w := f.do("GET", "/api/autospark", nil)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return decode[autosparkResponse](t, w)
	}

	// Nothing yet: empty lists, not null, and every_git_repo defaults to true.
	if _, err := f.s.store.db.Exec("DELETE FROM meta WHERE key = 'every_git_repo'"); err != nil {
		t.Fatal(err)
	}
	w := f.do("GET", "/api/autospark", nil)
	if strings.TrimSpace(w.Body.String()) != `{"every_git_repo":true,"scan_roots":[],"linked":[]}` {
		t.Errorf("empty listing: %s", w.Body)
	}

	if err := setMeta(f.s.store.db, "every_git_repo", "false"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/z/code", "~/projects", "/a/code"} {
		if w := f.do("POST", "/api/scan-roots", map[string]string{"path": p}); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	f.post(demoSnapshot("Alpha", "key-project", t0), "/work/b", false)
	f.post(demoSnapshot("Beta", "side-project", t1), "/work/a", false)
	f.post(demoSnapshot("Gone", "side-project", t1), "/work/gone", false)
	if _, err := f.s.store.db.Exec("DELETE FROM snapshots WHERE id = 'gone__sideProject'"); err != nil {
		t.Fatal(err)
	}

	got := list()
	want := autosparkResponse{
		EveryGitRepo: false,
		ScanRoots:    []string{"/z/code", "~/projects", "/a/code"}, // in the order added
		Linked: []linked{
			{"/work/a", "beta__sideProject", t1},
			{"/work/b", "alpha__keyProject", t0},
			{"/work/gone", "gone__sideProject", ""},
		},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("listing\n got  %+v\n want %+v", got, want)
	}
	var raw map[string]json.RawMessage
	json.Unmarshal(f.do("GET", "/api/autospark", nil).Body.Bytes(), &raw)
	if len(raw) != 3 {
		t.Errorf("reply fields: %v", raw)
	}
	var entries []map[string]string
	json.Unmarshal(raw["linked"], &entries)
	if len(entries[0]) != 3 {
		t.Errorf("linked entry fields: %v", entries[0])
	}
	if err := setMeta(f.s.store.db, "every_git_repo", "true"); err != nil {
		t.Fatal(err)
	}
	if !list().EveryGitRepo {
		t.Error("every_git_repo true not read")
	}
}

func TestAddScanRootAPI(t *testing.T) {
	f := newAPIFixture(t)
	roots := func() []string { return queryStrings(t, f.s.store, "SELECT path FROM scan_roots ORDER BY position") }
	add := func(p string) *httptest.ResponseRecorder {
		return f.do("POST", "/api/scan-roots", map[string]string{"path": p})
	}
	for _, p := range []string{"/home/me/code", "~/code", "~", "  /padded  "} {
		w := add(p)
		if w.Code != 200 || w.Body.String() != "{}\n" || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("add %q: %d %q", p, w.Code, w.Body)
		}
	}
	sameStrings(t, "roots", roots(), "/home/me/code", "~/code", "~", "/padded")

	// Adding again is fine and changes nothing.
	if w := add("/home/me/code"); w.Code != 200 || w.Body.String() != "{}\n" {
		t.Errorf("again: %d %s", w.Code, w.Body)
	}
	sameStrings(t, "roots after a repeat", roots(), "/home/me/code", "~/code", "~", "/padded")

	// The Settings form's rule and its message.
	for _, p := range []string{"code", "./code", "~me/code", "", "  ", "C:\\code"} {
		w := add(p)
		if w.Code != http.StatusUnprocessableEntity || strings.TrimSpace(w.Body.String()) != "A scan root must start with / or ~/." {
			t.Errorf("add %q: %d %q", p, w.Code, w.Body)
		}
	}
	for _, p := range []string{"/" + strings.Repeat("a", 4096), "/a\x00b"} {
		if w := add(p); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("add %.20q: %d", p, w.Code)
		}
	}
	if w := f.do("POST", "/api/scan-roots", `{"path": 5}`); w.Code != http.StatusBadRequest {
		t.Errorf("wrong type: %d", w.Code)
	}
	if w := f.do("POST", "/api/scan-roots", map[string]string{"path": "/x"}, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: %d", w.Code)
	}
	sameStrings(t, "roots after rejects", roots(), "/home/me/code", "~/code", "~", "/padded")

	// The Settings form adds through the same code.
	if w := postSettings(t, f.s, f.l.changeScanRoots, url.Values{"action": {"add"}, "path": {"/from/form"}}, nil); w.Code != http.StatusSeeOther {
		t.Errorf("form add: %d", w.Code)
	}
	if w := postSettings(t, f.s, f.l.changeScanRoots, url.Values{"action": {"add"}, "path": {"/from/form"}}, nil); w.Code != http.StatusBadRequest {
		t.Errorf("form add of an existing root should still be refused: %d", w.Code)
	}
}

func TestLocalAPINoCORS(t *testing.T) {
	f := newAPIFixture(t)
	// A preflight is not answered: the mux's own refusal, no CORS headers, and
	// no key was needed or counted.
	w := f.call("OPTIONS", "/api/snapshots", "", "203.0.113.20", nil, func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	})
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("OPTIONS: %d, want 405", w.Code)
	}
	for _, path := range []string{"/api/types", "/api/snapshots", "/api/autospark", "/api/scan-roots", "/api/snapshots/by-path"} {
		w := f.call("OPTIONS", path, "", "203.0.113.20", nil, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
		for k := range w.Header() {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("OPTIONS %s sent %s", path, k)
			}
		}
	}
	if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM lockouts"); n != 0 {
		t.Errorf("preflights counted as wrong keys: %d lockout rows", n)
	}
	// Real calls with an Origin get no CORS headers either.
	for _, c := range []struct{ method, path string }{{"GET", "/api/types"}, {"GET", "/api/autospark"}} {
		w := f.do(c.method, c.path, nil, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
		for k := range w.Header() {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("%s %s sent %s", c.method, c.path, k)
			}
		}
		if w.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s: the edge's security headers are missing", c.path)
		}
	}
}

// The API sits behind the host check like every page.
func TestLocalAPIHostCheck(t *testing.T) {
	f := newAPIFixture(t)
	for _, host := range []string{"evil.example", "evil.example:9140", "10.0.0.5:9140"} {
		w := f.do("GET", "/api/types", nil, func(r *http.Request) { r.Host = host })
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %s: %d, want 421", host, w.Code)
		}
	}
	for _, host := range []string{"localhost", "127.0.0.1:9140", "[::1]:9140"} {
		if w := f.do("GET", "/api/types", nil, func(r *http.Request) { r.Host = host }); w.Code != 200 {
			t.Errorf("Host %s: %d", host, w.Code)
		}
	}
	// A refused host is refused before the key is looked at, so it costs no penalty.
	if n := scanInt(t, f.s.store, "SELECT COUNT(*) FROM lockouts"); n != 0 {
		t.Errorf("%d lockout rows", n)
	}
	// SPARK_URL narrows it to that host name.
	f.s.cfg.URL, _ = url.Parse("http://spark.localhost:9140")
	if w := f.do("GET", "/api/types", nil); w.Code != http.StatusMisdirectedRequest {
		t.Errorf("localhost with SPARK_URL set to another name: %d", w.Code)
	}
}

func TestRemoteHasNoLocalAPI(t *testing.T) {
	s := newTestServer(t, "remote")
	s.cfg.Username = "admin"
	withLogin(t, s, "admin", "admin-password-long")
	m := newRemoteMode(s)
	mux := http.NewServeMux()
	m.routes(mux)
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/snapshots"},
		{"GET", "/api/snapshots/by-path?path=/x"},
		{"GET", "/api/autospark"},
		{"POST", "/api/scan-roots"},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer spk_whatever")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("remote answered %s %s with %d", c.method, c.path, w.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(s.cfg.Root, connectionFile)); !os.IsNotExist(err) {
		t.Errorf("a remote wrote %s (%v)", connectionFile, err)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM meta WHERE key = 'local_key_hash'"); n != 0 {
		t.Error("a remote stored a local key hash")
	}
	// And a local has no /api/files or /api/priorities, which are the remote's.
	f := newAPIFixture(t)
	for _, c := range []struct{ method, path string }{{"PUT", "/api/files/a__keyProject"}, {"GET", "/api/priorities"}} {
		if w := f.do(c.method, c.path, "{}"); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("local answered %s %s with %d", c.method, c.path, w.Code)
		}
	}
}

// Folder paths stay on the local Spark: not in what local pushes to a remote,
// and not on any page.
func TestFolderPathsNeverLeave(t *testing.T) {
	s, l, _ := syncFixture(t)
	s.cfg.PenaltyStart, s.cfg.LockoutAfter, s.cfg.APIRate = 4, 11, 120
	s.cfg.LocalURL = testLocalURL
	if err := l.ensureConnection(); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	l.apiRoutes(mux)
	f := &apiFixture{s: s, l: l, h: s.edge(mux), conn: filepath.Join(s.cfg.Root, connectionFile)}
	f.key = f.readKey(t)

	// Point the remote at a server that records the raw bodies.
	var mu sync.Mutex
	var bodies []string
	raw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(data))
		mu.Unlock()
		switch r.URL.Path {
		case "/api/types":
			json.NewEncoder(w).Encode(typesResponse{Types: []string{"key-project"}})
		case "/api/priorities":
			io.WriteString(w, "{}")
		default:
			json.NewEncoder(w).Encode(pushResponse{Priority: "3", PrioritySet: mustTime(t, t1)})
		}
	}))
	t.Cleanup(raw.Close)
	if _, err := s.store.db.Exec("UPDATE remotes SET url = ?", raw.URL); err != nil {
		t.Fatal(err)
	}

	const folder = "/home/secret-person/very-private-folder"
	if w := f.post(demoSnapshot("Alpha", "key-project", t0), folder, false); w.Code != 200 {
		t.Fatal(w.Body)
	}
	l.push()
	l.pull()

	mu.Lock()
	defer mu.Unlock()
	pushes := 0
	for _, b := range bodies {
		if strings.Contains(b, "PUT /api/files/alpha__keyProject") {
			pushes++
		}
		if strings.Contains(b, "secret-person") || strings.Contains(b, "very-private-folder") {
			t.Errorf("a folder path reached the remote: %s", b)
		}
	}
	if pushes != 1 {
		t.Fatalf("%d pushes of the snapshot, want 1; bodies: %q", pushes, bodies)
	}

	// Pages: the index, the project page and settings.
	for name, page := range map[string]struct {
		h    http.HandlerFunc
		path string
	}{
		"index":    {s.index, "/"},
		"project":  {s.project, "/p/alpha__keyProject"},
		"settings": {s.settings, "/settings"},
	} {
		r := httptest.NewRequest("GET", page.path, nil)
		r.SetPathValue("key", "alpha__keyProject")
		w := httptest.NewRecorder()
		page.h(w, r)
		if w.Code != 200 {
			t.Errorf("%s: %d", name, w.Code)
		}
		if strings.Contains(w.Body.String(), "secret-person") {
			t.Errorf("%s shows a folder path", name)
		}
	}
	// Nor does a remote's API shape have a place for one.
	if strings.Contains(fmt.Sprintf("%+v", pushRequest{}), "ath") {
		t.Error("pushRequest has a path field")
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestConnectionFileWritten(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)

	if m := fileMode(t, f.conn); m != 0o600 {
		t.Errorf("connection.json mode %o, want 600", m)
	}
	data, _ := os.ReadFile(f.conn)
	var raw map[string]string
	if err := json.Unmarshal(data, &raw); err != nil || len(raw) != 2 || raw["url"] != testLocalURL || !strings.HasPrefix(raw["key"], "spk_") {
		t.Fatalf("connection.json = %s (%v)", data, err)
	}
	// 32 random bytes, base64url without padding, after the prefix.
	if got := len(strings.TrimPrefix(f.key, "spk_")); got != 43 {
		t.Errorf("key has %d characters after spk_, want 43", got)
	}

	// The database holds the hash only.
	hash := queryStrings(t, f.s.store, "SELECT value FROM meta WHERE key = 'local_key_hash'")
	sameStrings(t, "local_key_hash", hash, tokenHash(f.key))
	dbBytes, err := os.ReadFile(filepath.Join(f.s.cfg.Root, dbFile))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dbBytes, []byte(f.key)) || bytes.Contains(dbBytes, []byte(strings.TrimPrefix(f.key, "spk_"))) {
		t.Error("the plaintext key is in spark.db")
	}
	// No temp file is left behind.
	entries, _ := os.ReadDir(f.s.cfg.Root)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("left behind: %s", e.Name())
		}
	}
	if strings.Contains(logs.String(), f.key) || strings.Contains(logs.String(), strings.TrimPrefix(f.key, "spk_")) {
		t.Errorf("the key was logged:\n%s", logs)
	}
	if !strings.Contains(logs.String(), "created connection.json with a new key") {
		t.Errorf("no creation line:\n%s", logs)
	}
}

func TestConnectionFileLifecycle(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)
	hashOf := func() string {
		return queryStrings(t, f.s.store, "SELECT value FROM meta WHERE key = 'local_key_hash'")[0]
	}
	ensure := func() {
		t.Helper()
		if err := f.l.ensureConnection(); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := os.ReadFile(f.conn)
	firstHash := hashOf()

	// A restart leaves everything as it was.
	ensure()
	if again, _ := os.ReadFile(f.conn); !bytes.Equal(first, again) || hashOf() != firstHash {
		t.Error("a restart changed connection.json or the hash")
	}

	// A new URL keeps the key, and the file is still 0600.
	f.s.cfg.LocalURL = "http://host.docker.internal:9150"
	ensure()
	c, ok := readConnection(f.conn)
	if !ok || c.URL != "http://host.docker.internal:9150" || c.Key != f.key || hashOf() != firstHash {
		t.Errorf("after a URL change: %+v %v, hash same %v", c, ok, hashOf() == firstHash)
	}
	if m := fileMode(t, f.conn); m != 0o600 {
		t.Errorf("mode %o after a URL change", m)
	}
	if w := f.do("GET", "/api/types", nil); w.Code != 200 {
		t.Errorf("the same key after a URL change: %d", w.Code)
	}
	f.s.cfg.LocalURL = testLocalURL
	ensure()

	// Anything that does not verify makes a fresh key.
	cases := map[string]func(){
		"another key in the file": func() {
			writeConnection(f.conn, connection{URL: testLocalURL, Key: "spk_somebody_elses"})
		},
		"corrupt file":  func() { os.WriteFile(f.conn, []byte("{not json"), 0o600) },
		"empty file":    func() { os.WriteFile(f.conn, nil, 0o600) },
		"no key field":  func() { os.WriteFile(f.conn, []byte(`{"url":"`+testLocalURL+`"}`), 0o600) },
		"missing file":  func() { os.Remove(f.conn) },
		"hash missing":  func() { f.s.store.db.Exec("DELETE FROM meta WHERE key = 'local_key_hash'") },
		"hash is wrong": func() { setMeta(f.s.store.db, "local_key_hash", tokenHash("something else")) },
		"loose file (0644) with a wrong key": func() {
			os.WriteFile(f.conn, []byte(`{"url":"`+testLocalURL+`","key":"spk_old"}`), 0o644)
			os.Chmod(f.conn, 0o644)
		},
	}
	for name, damage := range cases {
		old := f.readKeyOrEmpty()
		damage()
		ensure()
		key := f.readKey(t)
		if key == old || key == "spk_somebody_elses" || key == "spk_old" || !strings.HasPrefix(key, "spk_") {
			t.Errorf("%s: key = %q, want a fresh one", name, key)
		}
		if hashOf() != tokenHash(key) {
			t.Errorf("%s: the stored hash is not the new key's", name)
		}
		if m := fileMode(t, f.conn); m != 0o600 {
			t.Errorf("%s: mode %o, want 600", name, m)
		}
		f.key = key
		if w := f.call("GET", "/api/types", key, "198.51.100.1", nil); w.Code != 200 {
			t.Errorf("%s: the new key does not work: %d", name, w.Code)
		}
	}
	// A crash between writing the file and storing the hash is the same case
	// as "another key in the file": covered above, and what the log says:
	if !strings.Contains(logs.String(), "does not match the key Spark has on record: making a new key") {
		t.Errorf("no mismatch line:\n%s", logs)
	}
	if strings.Contains(logs.String(), "spk_") {
		t.Errorf("a key was logged:\n%s", logs)
	}
}

func (f *apiFixture) readKeyOrEmpty() string {
	c, _ := readConnection(f.conn)
	return c.Key
}

func TestRotateLocalKey(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)
	old := f.key
	if w := f.call("GET", "/api/types", old, "198.51.100.1", nil); w.Code != 200 {
		t.Fatalf("old key before rotating: %d", w.Code)
	}

	if err := f.l.rotateLocalKey(); err != nil {
		t.Fatal(err)
	}
	fresh := f.readKey(t)
	if fresh == old || !strings.HasPrefix(fresh, "spk_") {
		t.Fatalf("key after rotating: %q", fresh)
	}
	c, _ := readConnection(f.conn)
	if c.URL != testLocalURL || fileMode(t, f.conn) != 0o600 {
		t.Errorf("connection.json after rotating: %+v, mode %o", c, fileMode(t, f.conn))
	}
	sameStrings(t, "hash", queryStrings(t, f.s.store, "SELECT value FROM meta WHERE key = 'local_key_hash'"), tokenHash(fresh))

	if w := f.call("GET", "/api/types", old, "198.51.100.2", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("old key after rotating: %d, want 401", w.Code)
	}
	if w := f.call("GET", "/api/types", fresh, "198.51.100.3", nil); w.Code != 200 {
		t.Errorf("new key: %d", w.Code)
	}
	if !strings.Contains(logs.String(), "security: local API key replaced") {
		t.Errorf("no rotation line:\n%s", logs)
	}
	if strings.Contains(logs.String(), old) || strings.Contains(logs.String(), fresh) {
		t.Errorf("a key was logged:\n%s", logs)
	}

	// A start after a crash between the file and the hash makes a fresh key:
	// the file got the new key, the hash is still the old one.
	writeConnection(f.conn, connection{URL: testLocalURL, Key: "spk_written_but_not_stored"})
	if err := f.l.ensureConnection(); err != nil {
		t.Fatal(err)
	}
	if k := f.readKey(t); k == "spk_written_but_not_stored" || k == fresh {
		t.Errorf("start after a crash kept key %q", k)
	}
}

// No response, header or log line carries the key.
func TestKeyNeverInReplies(t *testing.T) {
	logs := captureLog(t)
	f := newAPIFixture(t)
	f.post(demoSnapshot("Alpha", "key-project", t0), "/work/a", false)
	calls := []*httptest.ResponseRecorder{
		f.do("GET", "/api/types", nil),
		f.post(demoSnapshot("Alpha", "key-project", t1), "/work/a", true),
		f.post("bad", "/work/a", false),
		f.do("GET", "/api/snapshots/by-path?path=/work/a", nil),
		f.do("GET", "/api/snapshots/by-path?path=/nope", nil),
		f.do("GET", "/api/autospark", nil),
		f.do("POST", "/api/scan-roots", map[string]string{"path": "/r"}),
		f.do("POST", "/api/scan-roots", map[string]string{"path": "r"}),
		f.call("GET", "/api/types", f.key+"x", "198.51.100.9", nil),
		f.call("GET", "/api/types", f.key, "198.51.100.9", nil),
	}
	for i, w := range calls {
		if strings.Contains(w.Body.String(), f.key) || strings.Contains(fmt.Sprint(w.Header()), f.key) {
			t.Errorf("call %d carries the key", i)
		}
	}
	if strings.Contains(logs.String(), f.key) {
		t.Errorf("the key is in the log:\n%s", logs)
	}
	for _, page := range []http.HandlerFunc{f.s.index, f.s.settings} {
		w := httptest.NewRecorder()
		page(w, httptest.NewRequest("GET", "/", nil))
		if strings.Contains(w.Body.String(), f.key) {
			t.Error("a page carries the key")
		}
	}
}

func TestLocalURLDerivation(t *testing.T) {
	for _, c := range []struct {
		value, addr, want string
	}{
		{"", ":9140", "http://localhost:9140"},
		{"", "0.0.0.0:9140", "http://localhost:9140"},
		{"", "127.0.0.1:9333", "http://localhost:9333"},
		{"", "[::]:9140", "http://localhost:9140"},
		{"", ":http", "http://localhost:80"},
		{"  ", ":9140", "http://localhost:9140"},
		{"http://host.docker.internal:9140", ":9140", "http://host.docker.internal:9140"},
		{"http://localhost:9150/", ":9140", "http://localhost:9150"},
		{"HTTPS://Spark.Example.com", ":9140", "https://spark.example.com"},
		{"http://[::1]:9140", ":9140", "http://[::1]:9140"},
	} {
		got, err := localURL(c.value, c.addr)
		if err != nil || got != c.want {
			t.Errorf("localURL(%q, %q) = %q, %v; want %q", c.value, c.addr, got, err, c.want)
		}
	}
	for _, c := range []struct{ value, addr string }{
		{"", ":0"},
		{"", "9140"},
		{"", ""},
		{"", "host:notaport"},
		{"ftp://localhost:9140", ":9140"},
		{"localhost:9140", ":9140"},
		{"//localhost:9140", ":9140"},
		{"http://", ":9140"},
		{"http://localhost:9140/path", ":9140"},
		{"http://user:pw@localhost:9140", ":9140"},
		{"http://localhost:9140?x=1", ":9140"},
		{"http://localhost:9140?", ":9140"},
		{"http://localhost:9140#frag", ":9140"},
		{"not a url", ":9140"},
		{"http://bad host", ":9140"},
	} {
		if got, err := localURL(c.value, c.addr); err == nil {
			t.Errorf("localURL(%q, %q) = %q, want an error", c.value, c.addr, got)
		}
	}
}

func TestLoadConfigLocalURL(t *testing.T) {
	env := func(kv ...string) {
		t.Helper()
		for _, k := range configKeys {
			t.Setenv(k, "") // restored when the test ends
			os.Unsetenv(k)
		}
		t.Setenv("SPARK_ROOT", t.TempDir())
		for i := 0; i+1 < len(kv); i += 2 {
			t.Setenv(kv[i], kv[i+1])
		}
	}

	env()
	if cfg, err := loadConfig(""); err != nil || cfg.LocalURL != "http://localhost:9140" {
		t.Errorf("default: %q, %v", cfg.LocalURL, err)
	}
	env("SPARK_ADDR", ":9300")
	if cfg, err := loadConfig(""); err != nil || cfg.LocalURL != "http://localhost:9300" {
		t.Errorf("from SPARK_ADDR: %q, %v", cfg.LocalURL, err)
	}
	env("SPARK_ADDR", ":9300", "SPARK_LOCAL_URL", "http://host.docker.internal:9301")
	if cfg, err := loadConfig(""); err != nil || cfg.LocalURL != "http://host.docker.internal:9301" {
		t.Errorf("set: %q, %v", cfg.LocalURL, err)
	}
	env("SPARK_LOCAL_URL", "ftp://nope")
	if _, err := loadConfig(""); err == nil || !strings.Contains(err.Error(), "SPARK_LOCAL_URL") {
		t.Errorf("bad value: %v", err)
	}
	env("SPARK_ADDR", "9140")
	if _, err := loadConfig(""); err == nil || !strings.Contains(err.Error(), "SPARK_LOCAL_URL") {
		t.Errorf("an address with no port: %v", err)
	}

	// In remote mode it is ignored, even when it is wrong, and not derived.
	env("SPARK_MODE", "remote", "SPARK_USERNAME", "admin", "SPARK_PASSWORD", "admin-password-long", "SPARK_LOCAL_URL", "ftp://nope", "SPARK_ADDR", "9140")
	if cfg, err := loadConfig(""); err != nil || cfg.LocalURL != "" {
		t.Errorf("remote: %q, %v", cfg.LocalURL, err)
	}

	// The env file works too, and the environment overrides it.
	env()
	file := filepath.Join(t.TempDir(), "web.env")
	os.WriteFile(file, []byte("SPARK_LOCAL_URL=http://localhost:9400\n"), 0o600)
	if cfg, err := loadConfig(file); err != nil || cfg.LocalURL != "http://localhost:9400" {
		t.Errorf("env file: %q, %v", cfg.LocalURL, err)
	}
}
