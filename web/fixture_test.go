package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// newImportedStore opens a store in root with the defaults a fresh install
// gets: the import finds no Config/ or Projects/ and inserts them.
func newImportedStore(t *testing.T, root, mode string) *store {
	t.Helper()
	st := openTestStore(t, root)
	if err := importOnce(st, root, mode); err != nil {
		t.Fatal(err)
	}
	return st
}

// newTestServer is a server over a temp-dir store with default settings, with
// lockouts and a rate limiter as main makes them. It has no sync loop and no
// login; tests that need either set them up (see withLogin).
func newTestServer(t *testing.T, mode string) *server {
	t.Helper()
	root := t.TempDir()
	st := newImportedStore(t, root, mode)
	s := &server{
		cfg:   config{Root: root, Mode: mode, MaxFileBytes: 128 << 10, SessionIdle: time.Hour},
		store: st,
		tmpl:  parseTemplates(),
		csrf:  newCSRFToken(),
		lock:  newLockouts(st),
		rate:  newRateLimiter(),
	}
	if mode == "remote" {
		s.mode = &remoteMode{s: s}
	} else {
		s.mode = &localMode{s: s, kick: make(chan struct{}, 1), limits: map[string]remoteLimits{}, nextCall: map[string]time.Time{}}
	}
	return s
}

// insertSnapshot stores a snapshot row as the importer and the API would: the
// content as raw bytes.
func insertSnapshot(t *testing.T, s *server, id string, content []byte) {
	t.Helper()
	owner := ""
	if m := remoteFileRe.FindStringSubmatch(id); m != nil && s.cfg.Mode == "remote" {
		owner = m[1]
	}
	if _, err := s.store.db.Exec("INSERT INTO snapshots (id, owner, content, last_updated, received_at) VALUES (?, ?, ?, ?, ?)",
		id, owner, content, snapshotUpdated(content), timeText(time.Now())); err != nil {
		t.Fatal(err)
	}
}

// insertState stores a file_state row.
func insertState(t *testing.T, s *server, id string, e stateRow) {
	t.Helper()
	if err := putFileState(s.store.db, id, &e); err != nil {
		t.Fatal(err)
	}
}

// postForm sends a form to handler, with the page's own CSRF token unless
// form already has one, as a viewer (nil: login off).
func postForm(t *testing.T, s *server, h http.HandlerFunc, path string, form url.Values, v *account) *httptest.ResponseRecorder {
	t.Helper()
	if form.Get("csrf") == "" {
		form.Set("csrf", s.csrfToken(v))
	}
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("key", strings.TrimSuffix(strings.TrimPrefix(path, "/p/"), "/state"))
	r = r.WithContext(withViewer(r.Context(), v))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// withLogin turns login on, as main does when SPARK_USERNAME is set: the env
// account exists as admin with the given password.
func withLogin(t *testing.T, s *server, username, password string) {
	t.Helper()
	s.cfg.Username, s.cfg.Password = username, password
	var err error
	if s.auth, err = newAuth(s.cfg, s.store); err != nil {
		t.Fatal(err)
	}
}

// insertAccount stores an account (not an admin) with the given API keys and
// no usable password.
func insertAccount(t *testing.T, s *server, username string, keys ...apiKey) {
	t.Helper()
	if _, err := s.store.db.Exec("INSERT INTO accounts (username, password, admin) VALUES (?, 'x', 0)", username); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		var lastUsed any
		if k.LastUsed != nil {
			lastUsed = timeText(*k.LastUsed)
		}
		if _, err := s.store.db.Exec("INSERT INTO api_keys (username, name, hash, created, last_used) VALUES (?, ?, ?, ?, ?)",
			username, k.Name, k.Hash, timeText(k.Created), lastUsed); err != nil {
			t.Fatal(err)
		}
	}
}
