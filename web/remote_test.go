package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// remoteFixture is a remote with login on (admin is the env account), and
// sam, a second account with an API key.
func remoteFixture(t *testing.T) (*server, *remoteMode, *account) {
	t.Helper()
	s := newTestServer(t, "remote")
	s.cfg.MinPassword = 15
	withLogin(t, s, "admin", "admin-password-long")
	insertAccount(t, s, "sam", apiKey{Name: "laptop", Hash: tokenHash("spk_sam"), Created: time.Now()})
	return s, s.mode.(*remoteMode), &account{Username: "admin", Admin: true}
}

func apiGet(h http.Handler, path, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+key)
	r.RemoteAddr = "203.0.113.9:4000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func snapshotIDs(t *testing.T, s *server) []string {
	t.Helper()
	return queryStrings(t, s.store, "SELECT id, owner FROM snapshots ORDER BY id")
}

// The account must still exist when the push is written, not only when the
// key was checked: a push that races a removal, or reaches the handler with a
// viewer whose account is gone, stores nothing.
func TestPushRechecksTheAccountInsideTheTransaction(t *testing.T) {
	m, h, key := apiRemote(t, config{PenaltyStart: 4, LockoutAfter: 11, APIRate: 0, MaxFileBytes: 128 << 10})
	if w := apiPushReq(t, h, key, 1, "ok"); w.Code != http.StatusOK {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}

	// The account goes after requireKey let the request through.
	if _, err := m.s.store.db.Exec("DELETE FROM accounts WHERE username = 'sam'"); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(pushRequest{Content: fmt.Sprintf(apiDemo, 2, "late")})
	r := httptest.NewRequest("PUT", "/api/files/demo2__sideProject", bytes.NewReader(body))
	r.SetPathValue("id", "demo2__sideProject")
	r = r.WithContext(withViewer(r.Context(), &account{Username: "sam"}))
	w := httptest.NewRecorder()
	m.apiPush(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("push for a deleted account: %d %s", w.Code, w.Body)
	}
	sameStrings(t, "snapshots", snapshotIDs(t, m.s), "sam__demo1__sideProject|sam")
	if n := scanInt(t, m.s.store, "SELECT COUNT(*) FROM file_state WHERE id = 'sam__demo2__sideProject'"); n != 0 {
		t.Error("a push for a deleted account seeded state")
	}

	// Its key went with it (ON DELETE CASCADE), so the key no longer works.
	if w := apiPushReq(t, h, key, 3, "ok"); w.Code != http.StatusUnauthorized {
		t.Errorf("push with the key of a deleted account: %d", w.Code)
	}
}

// A push writes the snapshot as raw bytes owned by the key's account, seeds
// its state, and applies a priority and archive flag when they are sent.
func TestPushStoresSnapshotAndState(t *testing.T) {
	m, h, key := apiRemote(t, config{PenaltyStart: 4, LockoutAfter: 11, APIRate: 0, MaxFileBytes: 128 << 10})
	content := fmt.Sprintf(apiDemo, 1, "ok")
	if w := apiPushReq(t, h, key, 1, "ok"); w.Code != http.StatusOK {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	var got []byte
	var lastUpdated string
	if err := m.s.store.db.QueryRow("SELECT content, last_updated FROM snapshots WHERE id = 'sam__demo1__sideProject' AND owner = 'sam'").Scan(&got, &lastUpdated); err != nil {
		t.Fatal(err)
	}
	if string(got) != content || lastUpdated != "2026-10-01T09:00:00-04:00" {
		t.Errorf("stored %q with last_updated %q", got, lastUpdated)
	}
	sameStrings(t, "file_state", queryStrings(t, m.s.store, "SELECT id, priority, archived, archive_at FROM file_state"), "sam__demo1__sideProject|3|0|NULL")

	// A second push replaces the content and leaves state alone unless sent.
	prio, archived := "1", true
	body, _ := json.Marshal(pushRequest{Content: fmt.Sprintf(apiDemo, 1, "newer"), Priority: &prio, Archived: &archived})
	r := httptest.NewRequest("PUT", "/api/files/demo1__sideProject", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.RemoteAddr = "203.0.113.9:4000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var resp pushResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Priority != "1" || resp.PrioritySet.IsZero() {
		t.Fatalf("second push: %d %s", w.Code, w.Body)
	}
	sameStrings(t, "file_state", queryStrings(t, m.s.store, "SELECT id, priority, archived FROM file_state"), "sam__demo1__sideProject|1|1")
	if n := scanInt(t, m.s.store, "SELECT COUNT(*) FROM snapshots WHERE instr(CAST(content AS TEXT), 'newer') > 0"); n != 1 {
		t.Error("the second push did not replace the content")
	}
	if w := apiPushReq(t, h, key, 1, "again"); w.Code != http.StatusOK {
		t.Fatalf("third push: %d", w.Code)
	}
	sameStrings(t, "file_state", queryStrings(t, m.s.store, "SELECT id, priority, archived FROM file_state"), "sam__demo1__sideProject|1|1")
}

// A snapshot whose id doesn't match what Spark derives is refused, and the
// message names the skill, not the collector that no longer exists.
func TestPushIDMismatchMessage(t *testing.T) {
	_, h, key := apiRemote(t, config{PenaltyStart: 4, LockoutAfter: 11, APIRate: 0, MaxFileBytes: 128 << 10})
	body, _ := json.Marshal(pushRequest{Content: fmt.Sprintf(apiDemo, 1, "ok")})
	r := httptest.NewRequest("PUT", "/api/files/other1__sideProject", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	r.RemoteAddr = "203.0.113.9:4000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "which the skill names demo1__sideProject") {
		t.Errorf("mismatched id: %d %s", w.Code, w.Body)
	}
}

// The cap counts the account's snapshots (archived ones too) and nobody
// else's, and an update to a project it already has is never refused.
func TestProjectCapCountsTheOwnersSnapshots(t *testing.T) {
	m, h, key := apiRemote(t, config{PenaltyStart: 4, LockoutAfter: 11, APIRate: 0, MaxFileBytes: 128 << 10})
	insertAccount(t, m.s, "lee", apiKey{Name: "pc", Hash: tokenHash("spk_lee"), Created: time.Now()})
	if err := setMeta(m.s.store.db, "max_projects_per_account", "2"); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 2; n++ {
		if w := apiPushReq(t, h, key, n, "ok"); w.Code != http.StatusOK {
			t.Fatalf("sam push %d: %d %s", n, w.Code, w.Body)
		}
	}
	if w := apiPushReq(t, h, key, 3, "ok"); w.Code != http.StatusConflict {
		t.Errorf("sam's third project: %d %s", w.Code, w.Body)
	}
	// Another account has its own count, and a removed account's snapshots
	// (owner deleted-sam) are nobody's.
	for n := 1; n <= 2; n++ {
		if w := apiPushReq(t, h, "spk_lee", n, "ok"); w.Code != http.StatusOK {
			t.Errorf("lee push %d: %d %s", n, w.Code, w.Body)
		}
	}
	insertSnapshot(t, m.s, "deleted-sam__old__thing", []byte(snapshotText("Old", "key-project", t0)))

	n, isNew, err := m.countProjects(m.s.store.db, "sam", "sam__demo2__sideProject")
	if err != nil || n != 2 || isNew {
		t.Errorf("countProjects for an existing project = %d, %v, %v; want 2, false", n, isNew, err)
	}
	if n, isNew, err = m.countProjects(m.s.store.db, "sam", "sam__demo9__sideProject"); err != nil || n != 2 || !isNew {
		t.Errorf("countProjects for a new project = %d, %v, %v; want 2, true", n, isNew, err)
	}

	// Archived projects count.
	if _, err := m.s.store.db.Exec("UPDATE file_state SET archived = 1 WHERE substr(id, 1, 5) = 'sam__'"); err != nil {
		t.Fatal(err)
	}
	if w := apiPushReq(t, h, key, 3, "ok"); w.Code != http.StatusConflict {
		t.Errorf("a third project while two are archived: %d", w.Code)
	}
	if w := apiPushReq(t, h, key, 2, "changed"); w.Code != http.StatusOK {
		t.Errorf("update over the cap: %d %s", w.Code, w.Body)
	}

	// 0 means no limit.
	if err := setMeta(m.s.store.db, "max_projects_per_account", "0"); err != nil {
		t.Fatal(err)
	}
	if w := apiPushReq(t, h, key, 3, "ok"); w.Code != http.StatusOK {
		t.Errorf("no limit: %d %s", w.Code, w.Body)
	}
}

func TestAPIPriorities(t *testing.T) {
	m, h, _ := apiRemote(t, config{PenaltyStart: 4, LockoutAfter: 11, APIRate: 0, MaxFileBytes: 128 << 10})
	if w := apiGet(h, "/api/priorities", "spk_test"); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
		t.Errorf("no files: %d %s", w.Code, w.Body)
	}
	set := mustTime(t, t1)
	for id, prio := range map[string]string{
		"sam__alpha__keyProject":      "2",
		"sam__beta__sideProject":      "4",
		"lee__gamma__sideProject":     "1",
		"sam-lee__delta__sideProject": "5",
		"deleted-sam__old__thing":     "3",
	} {
		insertState(t, m.s, id, stateRow{Priority: prio, PrioritySet: set})
	}
	w := apiGet(h, "/api/priorities", "spk_test")
	var got map[string]priorityEntry
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("priorities: %d %s", w.Code, w.Body)
	}
	if len(got) != 2 || got["alpha__keyProject"].Priority != "2" || got["beta__sideProject"].Priority != "4" ||
		!got["alpha__keyProject"].PrioritySet.Equal(set) {
		t.Errorf("priorities = %+v, want only sam's two files under local ids", got)
	}
}

// retire moves every snapshot, its state and its sync rows to the removed
// name in one transaction, and leaves other accounts alone, including one
// whose name starts with the same letters.
func TestRetireRewritesIdsOwnerAndState(t *testing.T) {
	s, m, _ := remoteFixture(t)
	for _, id := range []string{"sam__alpha__keyProject", "sam__beta__sideProject", "sam-lee__alpha__keyProject", "lee__alpha__keyProject"} {
		insertSnapshot(t, s, id, []byte(snapshotText("X", "key-project", t0)))
		insertState(t, s, id, stateRow{Priority: "2", PrioritySet: mustTime(t, t0)})
	}
	insertState(t, s, "sam__beta__sideProject", stateRow{Priority: "2", PrioritySet: mustTime(t, t0), Archived: true})
	for _, q := range []string{
		"INSERT INTO sync_records (id, remote) VALUES ('sam__alpha__keyProject', 'r')",
		"INSERT INTO paths (path, id, linked_at) VALUES ('/p/alpha', 'sam__alpha__keyProject', '2026-01-01T00:00:00Z')",
	} {
		if _, err := s.store.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	before := time.Now()
	if err := m.retire("sam"); err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "snapshots", snapshotIDs(t, s),
		"deleted-sam__alpha__keyProject|deleted-sam", "deleted-sam__beta__sideProject|deleted-sam",
		"lee__alpha__keyProject|lee", "sam-lee__alpha__keyProject|sam-lee")
	sameStrings(t, "file_state ids", queryStrings(t, s.store, "SELECT id, priority, archived FROM file_state ORDER BY id"),
		"deleted-sam__alpha__keyProject|2|0", "deleted-sam__beta__sideProject|2|1",
		"lee__alpha__keyProject|2|0", "sam-lee__alpha__keyProject|2|0")
	sameStrings(t, "sync_records", queryStrings(t, s.store, "SELECT id, remote FROM sync_records"), "deleted-sam__alpha__keyProject|r")
	sameStrings(t, "paths", queryStrings(t, s.store, "SELECT path, id FROM paths"), "/p/alpha|deleted-sam__alpha__keyProject")

	// A file that wasn't archived archives itself in 30 days; one that was keeps
	// no date; other accounts' files get none.
	archiveAt := func(id string) *time.Time {
		e, err := getFileState(s.store.db, id)
		if err != nil || e == nil {
			t.Fatalf("state of %s: %v %v", id, e, err)
		}
		return e.ArchiveAt
	}
	at := archiveAt("deleted-sam__alpha__keyProject")
	if at == nil || at.Before(before.Add(retiredArchiveAfter)) || at.After(time.Now().Add(retiredArchiveAfter)) {
		t.Errorf("archive_at = %v, want 30 days from now", at)
	}
	for _, id := range []string{"deleted-sam__beta__sideProject", "lee__alpha__keyProject", "sam-lee__alpha__keyProject"} {
		if got := archiveAt(id); got != nil {
			t.Errorf("%s got archive_at %v", id, got)
		}
	}

	// The same username removed again takes the next free name.
	insertSnapshot(t, s, "sam__gamma__keyProject", []byte(snapshotText("G", "key-project", t0)))
	if err := m.retire("sam"); err != nil {
		t.Fatal(err)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM snapshots WHERE id = 'deleted-sam-2__gamma__keyProject' AND owner = 'deleted-sam-2'"); n != 1 {
		t.Errorf("second removal: %v", snapshotIDs(t, s))
	}
	if err := m.retire("sam"); err != nil {
		t.Fatal(err) // nothing left to move is not an error
	}
}

// If any row can't move, none does.
func TestRetireIsOneTransaction(t *testing.T) {
	s, m, _ := remoteFixture(t)
	for _, id := range []string{"sam__alpha__keyProject", "sam__beta__keyProject"} {
		insertSnapshot(t, s, id, []byte(snapshotText("X", "key-project", t0)))
		insertState(t, s, id, stateRow{Priority: "2", PrioritySet: mustTime(t, t0)})
	}
	// The second snapshot's sync row would collide with one already at its new
	// id, after the first snapshot has moved.
	for _, q := range []string{
		"INSERT INTO sync_records (id, remote) VALUES ('sam__beta__keyProject', 'r')",
		"INSERT INTO sync_records (id, remote) VALUES ('deleted-sam__beta__keyProject', 'r')",
	} {
		if _, err := s.store.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.retire("sam"); err == nil {
		t.Fatal("retire succeeded despite a collision")
	}
	sameStrings(t, "snapshots", snapshotIDs(t, s), "sam__alpha__keyProject|sam", "sam__beta__keyProject|sam")
	sameStrings(t, "file_state", queryStrings(t, s.store, "SELECT id, archive_at FROM file_state ORDER BY id"),
		"sam__alpha__keyProject|NULL", "sam__beta__keyProject|NULL")
}

// Removing an account takes its keys, sessions, lockout and invites' account
// with it, and retires its snapshots.
func TestRemoveAccount(t *testing.T) {
	s, m, admin := remoteFixture(t)
	insertSnapshot(t, s, "sam__alpha__keyProject", []byte(snapshotText("A", "key-project", t0)))
	id, err := s.auth.sessions.create("sam")
	if err != nil {
		t.Fatal(err)
	}
	s.lock.change("sam", true, func(*lockEntry) *lockEntry { return &lockEntry{Failures: 3, Until: time.Now().Add(time.Hour)} })

	if w := postSettings(t, s, m.changeAccounts, url.Values{"username": {"admin"}, "action": {"remove"}}, admin); w.Code != http.StatusBadRequest {
		t.Errorf("removing the env admin: %d", w.Code)
	}
	if w := postSettings(t, s, m.changeAccounts, url.Values{"username": {"sam"}, "action": {"nope"}}, admin); w.Code != http.StatusBadRequest {
		t.Errorf("unknown action: %d", w.Code)
	}
	if w := postSettings(t, s, m.changeAccounts, url.Values{"username": {"sam"}, "action": {"remove"}}, &account{Username: "sam"}); w.Code != http.StatusForbidden {
		t.Errorf("a non-admin removing an account: %d", w.Code)
	}
	if w := postSettings(t, s, m.changeAccounts, url.Values{"username": {"sam"}, "action": {"remove"}}, admin); w.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if _, ok := s.auth.sessions.lookup(id); ok {
		t.Error("a removed account's session still works")
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM accounts WHERE username = 'sam'",
		"SELECT COUNT(*) FROM api_keys WHERE username = 'sam'",
		"SELECT COUNT(*) FROM sessions WHERE username = 'sam'",
		"SELECT COUNT(*) FROM lockouts WHERE key = 'sam'",
	} {
		if n := scanInt(t, s.store, q); n != 0 {
			t.Errorf("%s = %d after removal", q, n)
		}
	}
	sameStrings(t, "snapshots", snapshotIDs(t, s), "deleted-sam__alpha__keyProject|deleted-sam")
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM accounts WHERE username = 'admin'"); n != 1 {
		t.Error("the env admin went too")
	}
}

func inviteToken(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	m := regexp.MustCompile(`/invite/([A-Za-z0-9_-]{20,})`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("no invite link in the page: %d %s", w.Code, w.Body)
	}
	return m[1]
}

func acceptInviteReq(m *remoteMode, token string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/invite/"+token, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("token", token)
	w := httptest.NewRecorder()
	m.acceptInvite(w, r)
	return w
}

// An invite is a one-time link that expires, stored as a hash, with one live
// invite per username.
func TestInvites(t *testing.T) {
	s, m, admin := remoteFixture(t)
	create := func(name string) *httptest.ResponseRecorder {
		return postForm(t, s, m.changeInvites, "/settings/invites", url.Values{"action": {"create"}, "username": {name}}, admin)
	}
	passwords := url.Values{"password": {"a-long-enough-password"}, "confirm": {"a-long-enough-password"}}

	// Only an admin, and only valid new usernames.
	if w := postForm(t, s, m.changeInvites, "/settings/invites", url.Values{"action": {"create"}, "username": {"kim"}}, &account{Username: "sam"}); w.Code != http.StatusForbidden {
		t.Errorf("a non-admin creating an invite: %d", w.Code)
	}
	for _, name := range []string{"Kim", "kim__x", "", "sam", "deleted-kim"} {
		if w := create(name); w.Code != http.StatusBadRequest {
			t.Errorf("invite for %q: %d", name, w.Code)
		}
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM invites"); n != 0 {
		t.Fatalf("%d invites after refused ones", n)
	}

	w := create("kim")
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	token := inviteToken(t, w)
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM invites WHERE hash = ?", tokenHash(token)); n != 1 {
		t.Error("the invite's hash is not stored")
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM invites WHERE hash = ?", token); n != 0 {
		t.Error("the invite token is stored in the clear")
	}
	if m.findInvite(token) == nil || m.findInvite("not-the-token") != nil {
		t.Error("findInvite")
	}

	// A new invite for the same username replaces the old link.
	token2 := inviteToken(t, create("kim"))
	if m.findInvite(token) != nil || m.findInvite(token2) == nil {
		t.Error("the old link survived a new invite")
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM invites"); n != 1 {
		t.Errorf("%d invites for one username", n)
	}

	// Short password, mismatch, then success; the link works once.
	if w := acceptInviteReq(m, token2, url.Values{"password": {"short"}, "confirm": {"short"}}); w.Code != http.StatusBadRequest {
		t.Errorf("short password: %d", w.Code)
	}
	if w := acceptInviteReq(m, token2, url.Values{"password": {"a-long-enough-password"}, "confirm": {"another-long-password"}}); w.Code != http.StatusBadRequest {
		t.Errorf("mismatched passwords: %d", w.Code)
	}
	if w := acceptInviteReq(m, token, passwords); w.Code != http.StatusNotFound {
		t.Errorf("a replaced link: %d", w.Code)
	}
	w = acceptInviteReq(m, token2, passwords)
	if w.Code != http.StatusSeeOther || !strings.Contains(strings.Join(w.Result().Header.Values("Set-Cookie"), ";"), sessionCookie+"=") {
		t.Fatalf("accept: %d %s", w.Code, w.Header())
	}
	kim, err := getAccount(s.store.db, "kim")
	if err != nil || kim == nil || kim.Admin || kim.Password == "a-long-enough-password" || s.auth.checkCredentials(&accountsData{Accounts: []*account{kim}}, "kim", "a-long-enough-password") == nil {
		t.Errorf("the new account: %+v %v", kim, err)
	}
	if w := acceptInviteReq(m, token2, passwords); w.Code != http.StatusNotFound {
		t.Errorf("a used link: %d", w.Code)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM invites"); n != 0 {
		t.Errorf("%d invites after one was used", n)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM sessions WHERE username = 'kim'"); n != 1 {
		t.Error("accepting an invite did not log the new user in")
	}
}

func TestInvitesExpire(t *testing.T) {
	s, m, admin := remoteFixture(t)
	passwords := url.Values{"password": {"a-long-enough-password"}, "confirm": {"a-long-enough-password"}}
	token := inviteToken(t, postForm(t, s, m.changeInvites, "/settings/invites", url.Values{"action": {"create"}, "username": {"kim"}}, admin))
	var expires string
	if err := s.store.db.QueryRow("SELECT expires FROM invites WHERE username = 'kim'").Scan(&expires); err != nil {
		t.Fatal(err)
	}
	at, err := parseTime(expires)
	if err != nil || at.Before(time.Now().Add(inviteLength-time.Minute)) || at.After(time.Now().Add(inviteLength+time.Minute)) {
		t.Errorf("expires = %q (%v), want a week from now", expires, err)
	}

	if _, err := s.store.db.Exec("UPDATE invites SET expires = ?", timeText(time.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	if m.findInvite(token) != nil {
		t.Error("an expired invite was found")
	}
	r := httptest.NewRequest("GET", "/invite/"+token, nil)
	r.SetPathValue("token", token)
	w := httptest.NewRecorder()
	m.invitePage(w, r)
	if w.Code != http.StatusNotFound {
		t.Errorf("expired invite page: %d", w.Code)
	}
	if w := acceptInviteReq(m, token, passwords); w.Code != http.StatusNotFound {
		t.Errorf("accepting an expired invite: %d", w.Code)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM accounts WHERE username = 'kim'"); n != 0 {
		t.Error("an expired invite made an account")
	}

	// Expired invites are swept when invites change, and revoking works.
	postForm(t, s, m.changeInvites, "/settings/invites", url.Values{"action": {"create"}, "username": {"lee"}}, admin)
	sameStrings(t, "invites", queryStrings(t, s.store, "SELECT username FROM invites"), "lee")
	if w := postForm(t, s, m.changeInvites, "/settings/invites", url.Values{"action": {"revoke"}, "username": {"lee"}}, admin); w.Code != http.StatusSeeOther {
		t.Errorf("revoke: %d", w.Code)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM invites"); n != 0 {
		t.Errorf("%d invites after a revoke", n)
	}
	if w := postForm(t, s, m.changeInvites, "/settings/invites", url.Values{"action": {"nope"}, "username": {"lee"}}, admin); w.Code != http.StatusBadRequest {
		t.Errorf("unknown action: %d", w.Code)
	}
}

// A key is shown once and stored as its hash; names are unique per account.
func TestAccountKeys(t *testing.T) {
	s, m, _ := remoteFixture(t)
	sam := &account{Username: "sam", Password: "x"}
	post := func(form url.Values) *httptest.ResponseRecorder {
		return postForm(t, s, m.changeKeys, "/account/keys", form, sam)
	}

	w := post(url.Values{"action": {"create"}, "name": {"desktop"}})
	key := regexp.MustCompile(`spk_[A-Za-z0-9_-]{20,}`).FindString(w.Body.String())
	if w.Code != http.StatusOK || key == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM api_keys WHERE username = 'sam' AND name = 'desktop' AND hash = ?", tokenHash(key)); n != 1 {
		t.Error("the key's hash is not stored")
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM api_keys WHERE hash = ?", key); n != 0 {
		t.Error("the API key is stored in the clear")
	}
	for name, want := range map[string]int{"desktop": http.StatusBadRequest, "": http.StatusBadRequest, strings.Repeat("x", maxKeyNameLength+1): http.StatusBadRequest} {
		if w := post(url.Values{"action": {"create"}, "name": {name}}); w.Code != want {
			t.Errorf("key named %q: %d, want %d", name, w.Code, want)
		}
	}
	if w := post(url.Values{"action": {"nope"}, "name": {"desktop"}}); w.Code != http.StatusBadRequest {
		t.Errorf("unknown action: %d", w.Code)
	}
	if w := post(url.Values{"action": {"revoke"}, "name": {"desktop"}}); w.Code != http.StatusSeeOther {
		t.Errorf("revoke: %d", w.Code)
	}
	sameStrings(t, "keys", queryStrings(t, s.store, "SELECT name FROM api_keys"), "laptop")

	// An account removed meanwhile can't make a key.
	if _, err := s.store.db.Exec("DELETE FROM accounts WHERE username = 'sam'"); err != nil {
		t.Fatal(err)
	}
	if w := post(url.Values{"action": {"create"}, "name": {"again"}}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no longer exists") {
		t.Errorf("key for a deleted account: %d", w.Code)
	}
}

// requireKey notes a key's use at most hourly, for its own account only.
func TestKeyLastUse(t *testing.T) {
	m, _, key := apiRemote(t, config{PenaltyStart: 4, LockoutAfter: 11, APIRate: 0, MaxFileBytes: 128 << 10})
	insertAccount(t, m.s, "lee")
	hash := tokenHash(key)
	lastUsed := func() string {
		return queryStrings(t, m.s.store, "SELECT COALESCE(last_used, 'NULL') FROM api_keys WHERE hash = ?", hash)[0]
	}
	setLast := func(at time.Time) {
		if _, err := m.s.store.db.Exec("UPDATE api_keys SET last_used = ? WHERE hash = ?", timeText(at), hash); err != nil {
			t.Fatal(err)
		}
	}

	if lastUsed() != "NULL" {
		t.Fatalf("a new key was used: %s", lastUsed())
	}
	m.noteKeyUse("sam", hash)
	if lastUsed() == "NULL" {
		t.Error("first use not recorded")
	}

	recent := time.Now().Add(-10 * time.Minute).UTC()
	setLast(recent)
	m.noteKeyUse("sam", hash)
	if lastUsed() != timeText(recent) {
		t.Error("use within an hour was written again")
	}

	setLast(time.Now().Add(-2 * time.Hour))
	m.noteKeyUse("lee", hash) // not lee's key
	m.noteKeyUse("sam", "no-such-hash")
	if at, _ := parseTime(lastUsed()); time.Since(at) < time.Hour {
		t.Error("another account's call, or an unknown hash, noted a use")
	}
	m.noteKeyUse("sam", hash)
	if at, _ := parseTime(lastUsed()); time.Since(at) > time.Minute {
		t.Errorf("use after an hour not recorded: %s", lastUsed())
	}

	// The account page reads it back.
	d, _ := m.s.auth.load()
	if k := d.find("sam").Keys[0]; k.LastUsed == nil || k.Name != "laptop" || k.Unused() {
		t.Errorf("key as loaded: %+v", k)
	}
}

// The env account is admin with the env password; changing the password in the
// env logs it out everywhere, and a restart alone doesn't.
func TestEnvAccountFollowsTheEnv(t *testing.T) {
	s := newTestServer(t, "local")
	withLogin(t, s, "admin", "first-password-long!!")
	id, err := s.auth.sessions.create("admin")
	if err != nil {
		t.Fatal(err)
	}
	key := s.auth.key

	a, err := newAuth(s.cfg, s.store)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := a.sessions.lookup(id); !ok {
		t.Error("a restart ended the session")
	}
	if !bytes.Equal(a.key, key) {
		t.Error("a restart changed the form-token key")
	}

	// Demoted by hand: the env restores it.
	if _, err := s.store.db.Exec("UPDATE accounts SET admin = 0"); err != nil {
		t.Fatal(err)
	}
	if a, err = newAuth(s.cfg, s.store); err != nil {
		t.Fatal(err)
	}
	if acct, _ := getAccount(s.store.db, "admin"); acct == nil || !acct.Admin {
		t.Errorf("admin not restored: %+v", acct)
	}

	s.cfg.Password = "second-password-long!!"
	if a, err = newAuth(s.cfg, s.store); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.sessions.lookup(id); ok {
		t.Error("a new env password left the old session open")
	}
	d, _ := a.load()
	if a.checkCredentials(d, "admin", "second-password-long!!") == nil || a.checkCredentials(d, "admin", "first-password-long!!") != nil {
		t.Error("the env password did not replace the old one")
	}
	if a.checkCredentials(d, "nobody", "second-password-long!!") != nil {
		t.Error("an unknown user passed checkCredentials")
	}
}

// Changing a password ends the other sessions, not this one.
func TestChangePasswordEndsOtherSessions(t *testing.T) {
	s, m, _ := remoteFixture(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("old-password-long-enough"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec("UPDATE accounts SET password = ? WHERE username = 'sam'", string(hash)); err != nil {
		t.Fatal(err)
	}
	here, _ := s.auth.sessions.create("sam")
	there, _ := s.auth.sessions.create("sam")
	sam, _ := getAccount(s.store.db, "sam")

	form := url.Values{"current": {"old-password-long-enough"}, "password": {"new-password-long-enough"}, "confirm": {"new-password-long-enough"}}
	r := httptest.NewRequest("POST", "/account/password", strings.NewReader(postFormBody(s, form, sam)))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: here})
	r.RemoteAddr = "203.0.113.9:4000"
	r = r.WithContext(withViewer(r.Context(), sam))
	w := httptest.NewRecorder()
	m.changePassword(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", w.Code, w.Body)
	}
	if _, ok := s.auth.sessions.lookup(here); !ok {
		t.Error("the session that changed the password ended")
	}
	if _, ok := s.auth.sessions.lookup(there); ok {
		t.Error("another session survived a password change")
	}
	d, _ := s.auth.load()
	if s.auth.checkCredentials(d, "sam", "new-password-long-enough") == nil {
		t.Error("the new password does not work")
	}
}

func postFormBody(s *server, form url.Values, v *account) string {
	form.Set("csrf", s.csrfToken(v))
	return form.Encode()
}
