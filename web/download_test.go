package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// get sends a GET through the whole handler (edge, routes, login), as a
// browser on the host would, with a session cookie when sessionID is set.
func get(h http.Handler, path, sessionID string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Host = "localhost:9140"
	r.RemoteAddr = "127.0.0.1:4000"
	if sessionID != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// snapshotWith is a snapshot whose description names its owner, so a page or
// a download shows whose file it is.
func snapshotWith(project, typ, updated, description string) string {
	return "---\r\nproject: " + project + "\r\ndescription: " + description + "\r\nlast_updated: " + updated + "\r\nproject_type: " + typ + "\r\n---\r\n\r\n# Overview\r\n\r\nHello.\r\n\r\n#   Odd spacing\t\r\nno newline at the end"
}

func TestDownloadSendsTheStoredBytes(t *testing.T) {
	s := newTestServer(t, "local")
	content := snapshotWith("Alpha", "key-project", t0, "Alpha's description")
	insertSnapshot(t, s, "alpha__keyProject", []byte(content))
	h := s.routes()

	w := get(h, "/p/alpha__keyProject/spark.md", "")
	if w.Code != http.StatusOK {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	for header, want := range map[string]string{
		"Content-Type":            "text/markdown; charset=utf-8",
		"Content-Disposition":     `attachment; filename="spark.md"`,
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'",
	} {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	// Byte for byte: CRLF kept, no trailing newline added, nothing rendered.
	if w.Body.String() != content {
		t.Errorf("body differs from the stored content:\n got %q\nwant %q", w.Body.String(), content)
	}
	if !strings.Contains(w.Body.String(), "\r\n") || strings.HasSuffix(w.Body.String(), "\n") {
		t.Error("the fixture lost its CRLF or gained a trailing newline")
	}

	// GET only.
	r := httptest.NewRequest("POST", "/p/alpha__keyProject/spark.md", nil)
	r.Host = "localhost:9140"
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, r)
	if pw.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", pw.Code)
	}
}

// A key that matches no visible card gets the page's own 404, and so does a
// file the page would not show.
func TestDownloadOnlyServesVisibleCards(t *testing.T) {
	s := newTestServer(t, "local")
	s.cfg.MaxFileBytes = 1 << 10
	good := snapshotText("Good", "key-project", t0)
	insertSnapshot(t, s, "good__keyProject", []byte(good))
	insertSnapshot(t, s, "dlBroken__keyProject", []byte("no front matter here\n"))
	insertSnapshot(t, s, "dlBadtype__otherType", []byte(snapshotText("Badtype", "other-type", t0)))
	insertSnapshot(t, s, "dlHuge__keyProject", []byte(good+"\n# Notes\n\n"+strings.Repeat("x", 2<<10)))
	insertSnapshot(t, s, "gone__keyProject", []byte(snapshotText("Gone", "key-project", t0)))
	insertState(t, s, "gone__keyProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0), Archived: true})
	logs := captureLog(t)
	h := s.routes()

	if w := get(h, "/p/good__keyProject/spark.md", ""); w.Code != http.StatusOK || w.Body.String() != good {
		t.Fatalf("good: %d", w.Code)
	}
	for _, key := range []string{"dlBroken__keyProject", "dlBadtype__otherType", "dlHuge__keyProject", "gone__keyProject", "missing__keyProject", "..%2Fgood__keyProject"} {
		dl, page := get(h, "/p/"+key+"/spark.md", ""), get(h, "/p/"+key, "")
		if dl.Code != http.StatusNotFound || dl.Body.String() != page.Body.String() || page.Code != http.StatusNotFound {
			t.Errorf("%s: download %d %q, page %d %q", key, dl.Code, dl.Body, page.Code, page.Body)
		}
		if dl.Header().Get("Content-Disposition") != "" {
			t.Errorf("%s: a 404 carries a download header", key)
		}
	}
	if strings.Contains(logs.String(), "panic") {
		t.Errorf("log:\n%s", logs)
	}
}

func TestDownloadNeedsLogin(t *testing.T) {
	s := newTestServer(t, "local")
	withLogin(t, s, "admin", "admin-password-long")
	content := snapshotText("Alpha", "key-project", t0)
	insertSnapshot(t, s, "alpha__keyProject", []byte(content))
	h := s.routes()

	w := get(h, "/p/alpha__keyProject/spark.md", "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" || strings.Contains(w.Body.String(), "Alpha") {
		t.Errorf("no session: %d %s %q", w.Code, w.Header().Get("Location"), w.Body)
	}
	// The same answer the page gives.
	if p := get(h, "/p/alpha__keyProject", ""); p.Code != w.Code || p.Header().Get("Location") != w.Header().Get("Location") {
		t.Errorf("page without a session: %d %s", p.Code, p.Header().Get("Location"))
	}
	if w := get(h, "/p/alpha__keyProject/spark.md", "not-a-session"); w.Code != http.StatusSeeOther {
		t.Errorf("made-up session: %d", w.Code)
	}

	id, err := s.auth.sessions.create("admin")
	if err != nil {
		t.Fatal(err)
	}
	if w := get(h, "/p/alpha__keyProject/spark.md", id); w.Code != http.StatusOK || w.Body.String() != content {
		t.Errorf("with a session: %d", w.Code)
	}
	if w := get(h, "/p/missing__keyProject/spark.md", id); w.Code != http.StatusNotFound {
		t.Errorf("unknown card with a session: %d", w.Code)
	}
}

// On a team server the ?u= tab picks the file, by the same code as the page.
func TestRemoteDownloadFollowsThePagesFileSelection(t *testing.T) {
	s, _, _ := remoteFixture(t)
	insertAccount(t, s, "lee")
	insertAccount(t, s, "kim")
	files := map[string]string{
		"lee": snapshotWith("Demo", "side-project", t0, "Description of lee"),
		"sam": snapshotWith("Demo", "side-project", t1, "Description of sam"),
	}
	for owner, content := range files {
		insertSnapshot(t, s, owner+"__demo__sideProject", []byte(content))
	}
	h := s.routes()
	session := func(user string) string {
		t.Helper()
		id, err := s.auth.sessions.create(user)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// owner is whose file the page shows: its description is on the page.
	pageOwner := func(page string) string {
		for owner := range files {
			if strings.Contains(page, "Description of "+owner) {
				return owner
			}
		}
		return ""
	}
	for _, c := range []struct{ viewer, query, want string }{
		{"admin", "", "lee"},             // first by owner
		{"admin", "?u=sam", "sam"},       // the tab
		{"admin", "?u=lee", "lee"},       //
		{"sam", "", "sam"},               // the viewer's own file
		{"sam", "?u=lee", "lee"},         // a tab beats it
		{"lee", "", "lee"},               //
		{"kim", "", "lee"},               // no file of their own
		{"kim", "?u=sam", "sam"},         //
		{"kim", "?u=nobody", "lee"},      // an owner with no file here: as on the page
		{"admin", "?u=kim", "lee"},       // kim has an account but no file
		{"admin", "?u=sam&u=lee", "sam"}, // only the first ?u counts, as on the page
	} {
		sid := session(c.viewer)
		path := "/p/demo__sideProject"
		page, dl := get(h, path+c.query, sid), get(h, path+"/spark.md"+c.query, sid)
		if page.Code != http.StatusOK || dl.Code != http.StatusOK {
			t.Errorf("%s %s: page %d, download %d", c.viewer, c.query, page.Code, dl.Code)
			continue
		}
		want := c.want
		if got := pageOwner(page.Body.String()); got != want {
			t.Errorf("%s %s: the page shows %q's file, want %q", c.viewer, c.query, got, want)
		}
		if dl.Body.String() != files[want] {
			t.Errorf("%s %s: the download is not %q's stored file: %q", c.viewer, c.query, want, dl.Body)
		}
	}
}

// Another person's archived or invalid file is never reached through ?u=.
func TestRemoteDownloadSkipsFilesNotOnTheCard(t *testing.T) {
	s, _, _ := remoteFixture(t)
	insertAccount(t, s, "lee")
	lee := snapshotWith("Demo", "side-project", t0, "Description of lee")
	insertSnapshot(t, s, "lee__demo__sideProject", []byte(lee))
	insertSnapshot(t, s, "sam__demo__sideProject", []byte(snapshotWith("Demo", "side-project", t1, "Description of sam")))
	h := s.routes()
	admin, err := s.auth.sessions.create("admin")
	if err != nil {
		t.Fatal(err)
	}

	// sam's file is archived: ?u=sam falls back to what the page shows.
	insertState(t, s, "sam__demo__sideProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0), Archived: true})
	if w := get(h, "/p/demo__sideProject/spark.md?u=sam", admin); w.Code != http.StatusOK || w.Body.String() != lee {
		t.Errorf("archived: %d %q", w.Code, w.Body)
	}
	// Archive lee's too: no file on the card, so no download.
	insertState(t, s, "lee__demo__sideProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0), Archived: true})
	for _, q := range []string{"", "?u=sam", "?u=lee"} {
		if w := get(h, "/p/demo__sideProject/spark.md"+q, admin); w.Code != http.StatusNotFound {
			t.Errorf("all archived %q: %d", q, w.Code)
		}
	}

	// An invalid file of sam's is hidden, so it can't be picked.
	if _, err := s.store.db.Exec("UPDATE snapshots SET content = ? WHERE id = 'sam__demo__sideProject'", []byte("broken")); err != nil {
		t.Fatal(err)
	}
	insertState(t, s, "sam__demo__sideProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0)})
	insertState(t, s, "lee__demo__sideProject", stateRow{Priority: "3", PrioritySet: mustTime(t, t0)})
	if w := get(h, "/p/demo__sideProject/spark.md?u=sam", admin); w.Code != http.StatusOK || w.Body.String() != lee {
		t.Errorf("invalid: %d %q", w.Code, w.Body)
	}
}

func TestProjectPageLinksToTheDownload(t *testing.T) {
	s := newTestServer(t, "local")
	insertSnapshot(t, s, "alpha__keyProject", []byte(snapshotText("Alpha", "key-project", t0)))
	w := get(s.routes(), "/p/alpha__keyProject", "")
	if !strings.Contains(w.Body.String(), `<a href="/p/alpha__keyProject/spark.md">Download spark.md</a>`) {
		t.Errorf("local page lacks the link:\n%s", w.Body)
	}

	// On a team server it points at the tab being viewed, for a viewer who
	// can't edit the file as well as for the owner.
	r, _, _ := remoteFixture(t)
	insertAccount(t, r, "lee")
	insertAccount(t, r, "kim")
	insertSnapshot(t, r, "sam__demo__sideProject", []byte(snapshotText("Demo", "side-project", t0)))
	insertSnapshot(t, r, "lee__demo__sideProject", []byte(snapshotText("Demo", "side-project", t1)))
	h := r.routes()
	for _, c := range []struct{ viewer, query, want string }{
		{"lee", "", "?u=lee"},   // the viewer's own tab
		{"admin", "", "?u=lee"}, // first by owner
		{"admin", "?u=sam", "?u=sam"},
		{"kim", "?u=sam", "?u=sam"}, // can't edit sam's file, still sees the link
	} {
		id, err := r.auth.sessions.create(c.viewer)
		if err != nil {
			t.Fatal(err)
		}
		page := get(h, "/p/demo__sideProject"+c.query, id).Body.String()
		if !strings.Contains(page, `<a href="/p/demo__sideProject/spark.md`+c.want+`">Download spark.md</a>`) {
			t.Errorf("%s %s: the page lacks the link with %s:\n%s", c.viewer, c.query, c.want, page)
		}
	}
}
