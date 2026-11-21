package main

import (
	"testing"
	"time"
)

// setSessionTimes rewrites a session's stored times, to age it.
func setSessionTimes(t *testing.T, st *store, id string, created, lastSeen time.Time) {
	t.Helper()
	if _, err := st.db.Exec("UPDATE sessions SET created = ?, last_seen = ? WHERE hash = ?", timeText(created), timeText(lastSeen), tokenHash(id)); err != nil {
		t.Fatal(err)
	}
}

func storedLastSeen(t *testing.T, st *store, id string) time.Time {
	t.Helper()
	var text string
	if err := st.db.QueryRow("SELECT last_seen FROM sessions WHERE hash = ?", tokenHash(id)).Scan(&text); err != nil {
		t.Fatal(err)
	}
	at, err := parseTime(text)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestSessions(t *testing.T) {
	s := newTestServer(t, "local")
	for _, name := range []string{"sam", "lee", "kim"} {
		insertAccount(t, s, name)
	}
	st := s.store
	ss := newSessionStore(st, time.Hour)
	a1, _ := ss.create("sam")
	a2, _ := ss.create("sam")
	b, _ := ss.create("lee")

	if u, ok := ss.lookup(a1); !ok || u != "sam" {
		t.Fatalf("lookup = %q %v", u, ok)
	}
	if _, ok := ss.lookup("made-up"); ok {
		t.Error("an unknown id was accepted")
	}

	// Only hashes reach the database, and a restart keeps the sessions.
	for _, id := range []string{a1, a2, b} {
		if n := scanInt(t, st, "SELECT COUNT(*) FROM sessions WHERE hash = ?", id); n != 0 {
			t.Error("the sessions table holds a session id")
		}
		if n := scanInt(t, st, "SELECT COUNT(*) FROM sessions WHERE hash = ?", tokenHash(id)); n != 1 {
			t.Error("the sessions table lacks a session's hash")
		}
	}
	if _, ok := newSessionStore(st, time.Hour).lookup(b); !ok {
		t.Fatal("sessions lost on reload")
	}

	// Log out everywhere but here.
	if err := ss.endAll("sam", a2); err != nil {
		t.Fatal(err)
	}
	if _, ok := ss.lookup(a1); ok {
		t.Error("other session survived endAll")
	}
	if _, ok := ss.lookup(a2); !ok {
		t.Error("kept session ended")
	}
	if _, ok := ss.lookup(b); !ok {
		t.Error("another account's session ended")
	}
	if err := ss.end(a2); err != nil {
		t.Fatal(err)
	}
	if _, ok := ss.lookup(a2); ok {
		t.Error("ended session still works")
	}

	// With no session to keep, every one of the account's sessions ends.
	a3, _ := ss.create("sam")
	a4, _ := ss.create("sam")
	if err := ss.endAll("sam", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a3, a4} {
		if _, ok := ss.lookup(id); ok {
			t.Error("endAll with no kept session left one open")
		}
	}

	// Idle too long: refused, and removed from the table.
	setSessionTimes(t, st, b, time.Now().Add(-3*time.Hour), time.Now().Add(-2*time.Hour))
	if _, ok := ss.lookup(b); ok {
		t.Error("idle session still works")
	}
	if n := scanInt(t, st, "SELECT COUNT(*) FROM sessions WHERE hash = ?", tokenHash(b)); n != 0 {
		t.Error("an expired session stays in the table")
	}

	// Recent use isn't written every time, older use is.
	c, _ := ss.create("kim")
	seen := time.Now().Add(-time.Minute).UTC()
	setSessionTimes(t, st, c, time.Now(), seen)
	ss.lookup(c)
	if !storedLastSeen(t, st, c).Equal(seen) {
		t.Error("last seen bumped within lastSeenEvery")
	}
	setSessionTimes(t, st, c, time.Now(), time.Now().Add(-10*time.Minute))
	ss.lookup(c)
	if time.Since(storedLastSeen(t, st, c)) > time.Minute {
		t.Error("last seen not bumped after lastSeenEvery")
	}
}

// A session ends 30 days after login however recently it was used, and every
// write sweeps out expired sessions of other accounts.
func TestSessionsExpireAndSweep(t *testing.T) {
	s := newTestServer(t, "local")
	for _, name := range []string{"sam", "lee"} {
		insertAccount(t, s, name)
	}
	ss := newSessionStore(s.store, 90*24*time.Hour)
	old, _ := ss.create("sam")
	stale, _ := ss.create("lee")

	// Used a minute ago, but logged in 31 days ago.
	setSessionTimes(t, s.store, old, time.Now().Add(-31*24*time.Hour), time.Now().Add(-time.Minute))
	if _, ok := ss.lookup(old); ok {
		t.Error("a session older than 30 days still works")
	}

	// An expired session nobody looks up goes when anything else is written.
	setSessionTimes(t, s.store, stale, time.Now().Add(-40*24*time.Hour), time.Now().Add(-40*24*time.Hour))
	if _, err := ss.create("sam"); err != nil {
		t.Fatal(err)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM sessions WHERE hash = ?", tokenHash(stale)); n != 0 {
		t.Error("an expired session survived a write")
	}
}

// Removing an account takes its sessions with it, and a session can't be made
// for an account that doesn't exist.
func TestSessionsBelongToAccounts(t *testing.T) {
	s := newTestServer(t, "local")
	insertAccount(t, s, "sam")
	ss := newSessionStore(s.store, time.Hour)
	id, err := ss.create("sam")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ss.create("nobody"); err == nil {
		t.Error("a session was created for an account that doesn't exist")
	}
	if _, err := s.store.db.Exec("DELETE FROM accounts WHERE username = 'sam'"); err != nil {
		t.Fatal(err)
	}
	if _, ok := ss.lookup(id); ok {
		t.Error("a session outlived its account")
	}
}
