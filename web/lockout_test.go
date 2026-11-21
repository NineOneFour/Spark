package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPenaltySchedule(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PenaltyStart != 4 || cfg.LockoutAfter != 11 {
		t.Fatalf("defaults: start %d, lockout after %d", cfg.PenaltyStart, cfg.LockoutAfter)
	}
	want := []time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second,
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute}
	for i, w := range want {
		if got, locked := cfg.penalty(i + 1); got != w || locked {
			t.Errorf("failure %d: wait %v locked %v, want %v", i+1, got, locked, w)
		}
	}
	if _, locked := cfg.penalty(11); !locked {
		t.Error("failure 11 should lock")
	}

	cfg.LockoutAfter = 0
	if got, locked := cfg.penalty(40); got != 32*time.Minute || locked {
		t.Errorf("lockout off, failure 40: %v %v", got, locked)
	}

	cfg.PenaltyStart, cfg.LockoutAfter = 0, 5
	for n := 1; n < 5; n++ {
		if got, _ := cfg.penalty(n); got != 2*time.Second {
			t.Errorf("start 0, failure %d: %v", n, got)
		}
	}
	if _, locked := cfg.penalty(5); !locked {
		t.Error("start 0, lockout after 5: failure 5 should lock")
	}
}

func TestLockoutSettings(t *testing.T) {
	for _, tt := range []struct {
		env       map[string]string
		start, at int
	}{
		{map[string]string{"SPARK_PENALTY_START": "0"}, 0, 0},
		{map[string]string{"SPARK_PENALTY_START": "2"}, 2, 9},
		{map[string]string{"SPARK_LOCKOUT": "off"}, 4, 0},
		{map[string]string{"SPARK_LOCKOUT_AFTER": "5"}, 4, 5},
	} {
		for k, v := range tt.env {
			t.Setenv(k, v)
		}
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.PenaltyStart != tt.start || cfg.LockoutAfter != tt.at {
			t.Errorf("%v: start %d, lockout after %d; want %d, %d", tt.env, cfg.PenaltyStart, cfg.LockoutAfter, tt.start, tt.at)
		}
		for k := range tt.env {
			os.Unsetenv(k)
		}
	}
}

func TestPasswordRules(t *testing.T) {
	t.Setenv("SPARK_USERNAME", "admin")
	t.Setenv("SPARK_PASSWORD", "short-password")
	if _, err := loadConfig(""); err == nil {
		t.Error("a 14-character SPARK_PASSWORD was accepted")
	}
	t.Setenv("SPARK_MIN_PASSWORD_LENGTH", "8")
	if _, err := loadConfig(""); err != nil {
		t.Errorf("lowered minimum: %v", err)
	}
	cfg := config{MinPassword: 15}
	if cfg.passwordProblem("fifteen-chars!!") != "" {
		t.Error("15 characters refused")
	}
	if cfg.passwordProblem(string(make([]byte, 73))) == "" {
		t.Error("73 bytes accepted")
	}
}

func TestLockouts(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)
	cfg := config{PenaltyStart: 0, LockoutAfter: 3}
	l := newLockouts(st)

	fail := func(user string, known bool) *lockEntry {
		t.Helper()
		v, err := l.begin(user, known)
		if err != nil || !v.ok {
			t.Fatalf("begin %s: %+v %v", user, v, err)
		}
		e, err := l.end(cfg, user, known, false)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	// Waits are over at once, for the test.
	expire := func(user string, known bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.change(user, known, func(e *lockEntry) *lockEntry { e.Until = time.Time{}; return e })
	}

	for _, known := range []bool{true, false} {
		user := map[bool]string{true: "sam", false: "nobody"}[known]
		fail(user, known)
		if v, _ := l.begin(user, known); v.ok || v.wait <= 0 {
			t.Errorf("%s: attempt during the wait was allowed: %+v", user, v)
		}
		expire(user, known)
		fail(user, known)
		expire(user, known)
		if e := fail(user, known); !e.Locked {
			t.Errorf("%s: third failure didn't lock", user)
		}
		expire(user, known)
		if v, _ := l.begin(user, known); v.ok || !v.locked {
			t.Errorf("%s: locked account was allowed: %+v", user, v)
		}
	}

	// One attempt at a time per account.
	if v, _ := l.begin("lee", true); !v.ok {
		t.Fatal("first attempt refused")
	}
	if v, _ := l.begin("lee", true); v.ok {
		t.Error("a second attempt in flight was allowed")
	}
	if _, err := l.end(cfg, "lee", true, true); err != nil {
		t.Fatal(err)
	}

	// Only known accounts reach the database, and unlock clears them.
	sameStrings(t, "lockouts", queryStrings(t, st, "SELECT kind, key FROM lockouts ORDER BY kind, key"), "account|sam")
	if ok, err := unlock(root, false, "sam"); !ok || err != nil {
		t.Fatalf("unlock: %v %v", ok, err)
	}
	if v, _ := l.begin("sam", true); !v.ok {
		t.Errorf("unlocked account refused: %+v", v)
	}
}

func TestWaitText(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Second:                      "1 second",
		1500 * time.Millisecond:          "2 seconds",
		30 * time.Second:                 "30 seconds",
		4*time.Minute - time.Millisecond: "4 minutes",
		32 * time.Minute:                 "32 minutes",
	} {
		if got := waitText(d); got != want {
			t.Errorf("waitText(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestLoginFlow(t *testing.T) {
	s := newTestServer(t, "local")
	s.cfg.PenaltyStart, s.cfg.LockoutAfter, s.cfg.MinPassword = 1, 4, 15
	withLogin(t, s, "admin", "correct-horse-battery")

	// The login page sets the form's cookie and token.
	w := httptest.NewRecorder()
	s.loginPage(w, httptest.NewRequest("GET", "/login", nil))
	cookie := w.Result().Cookies()[0]
	token := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(w.Body.String())[1]

	post := func(pass, tok string) int {
		form := url.Values{"username": {"admin"}, "password": {pass}, "csrf": {tok}}
		r := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.login(w, r)
		return w.Code
	}
	if got := post("correct-horse-battery", "forged"); got != http.StatusForbidden {
		t.Errorf("wrong form token: %d", got)
	}
	// An oversized body is refused before the password is checked, so it
	// doesn't count as a failure.
	if got := post(strings.Repeat("x", maxLoginBody), token); got != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", got)
	}
	if e, err := readLockEntry(s.store.db, kindAccount, "admin"); err != nil {
		t.Fatal(err)
	} else if e != nil {
		t.Errorf("oversized body counted as a failure: %+v", e)
	}
	if got := post("wrong", token); got != http.StatusUnauthorized {
		t.Errorf("wrong password: %d", got)
	}
	if got := post("correct-horse-battery", token); got != http.StatusTooManyRequests {
		t.Errorf("during the wait: %d", got)
	}
	s.lock.mu.Lock()
	s.lock.change("admin", true, func(e *lockEntry) *lockEntry { e.Until = time.Time{}; return e })
	s.lock.mu.Unlock()
	if got := post("correct-horse-battery", token); got != http.StatusSeeOther {
		t.Errorf("right password after the wait: %d", got)
	}
}

// A local with login off has no auth, but its lockouts and rate limiter exist
// on the server (the local API uses them) and keep their state in the database.
func TestLockoutsAndRateLimiterExistWithLoginOff(t *testing.T) {
	s := newTestServer(t, "local")
	if s.auth != nil {
		t.Fatal("a local with no SPARK_USERNAME has an auth")
	}
	if s.lock == nil || s.rate == nil {
		t.Fatal("lockouts or the rate limiter missing with login off")
	}
	s.cfg.PenaltyStart, s.cfg.LockoutAfter = 0, 2
	ip := netip.MustParseAddr("203.0.113.9")

	v, after, err := s.lock.apiAttempt(s.cfg, ip, func() (bool, error) { return false, nil })
	if err != nil || v.ok || after == nil || after.Failures != 1 || after.Locked {
		t.Fatalf("first wrong key: %+v %+v %v", v, after, err)
	}
	sameStrings(t, "lockouts", queryStrings(t, s.store, "SELECT kind, key, failures, locked FROM lockouts"), "ip|203.0.113.9|1|0")

	// During the wait the key isn't even checked.
	checked := false
	v, after, err = s.lock.apiAttempt(s.cfg, ip, func() (bool, error) { checked = true; return true, nil })
	if err != nil || v.ok || v.wait <= 0 || after != nil || checked {
		t.Errorf("attempt during the wait: %+v %+v checked %v %v", v, after, checked, err)
	}

	if ok, _ := s.rate.allow("local", 1); !ok {
		t.Error("first call refused")
	}
	if ok, wait := s.rate.allow("local", 1); ok || wait <= 0 {
		t.Errorf("second call: ok %v, wait %v; want refused", ok, wait)
	}
}

// A right key clears the address's entry; a wrong one locks it at the
// threshold, and stays locked however long it waits.
func TestAPIAttemptSchedule(t *testing.T) {
	s := newTestServer(t, "local")
	s.cfg.PenaltyStart, s.cfg.LockoutAfter = 0, 2
	ip := netip.MustParseAddr("203.0.113.9")
	wrong := func() (bool, error) { return false, nil }
	right := func() (bool, error) { return true, nil }
	expire := func() {
		if _, err := s.store.db.Exec("UPDATE lockouts SET until = ?", timeText(time.Time{})); err != nil {
			t.Fatal(err)
		}
	}

	s.lock.apiAttempt(s.cfg, ip, wrong)
	expire()
	if v, _, _ := s.lock.apiAttempt(s.cfg, ip, right); !v.ok {
		t.Fatalf("right key after the wait: %+v", v)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM lockouts"); n != 0 {
		t.Errorf("a right key left %d entries", n)
	}

	s.lock.apiAttempt(s.cfg, ip, wrong)
	expire()
	if _, after, _ := s.lock.apiAttempt(s.cfg, ip, wrong); after == nil || !after.Locked {
		t.Fatalf("second failure didn't lock: %+v", after)
	}
	expire()
	if v, _, _ := s.lock.apiAttempt(s.cfg, ip, right); !v.locked || v.ok {
		t.Errorf("a locked address was let through: %+v", v)
	}
}

// Addresses forgotten after a day, and the cap, keep the table from growing;
// locked addresses are the last to go.
func TestAPIAttemptPrunesAddresses(t *testing.T) {
	s := newTestServer(t, "local")
	s.cfg.PenaltyStart, s.cfg.LockoutAfter = 4, 11
	err := s.store.tx(func(tx *sql.Tx) error {
		old := &lockEntry{Failures: 1, Until: time.Now().Add(-48 * time.Hour)}
		if err := putLockEntry(tx, kindIP, "198.51.100.1", old); err != nil {
			return err
		}
		old.Locked = true
		return putLockEntry(tx, kindIP, "198.51.100.2", old)
	})
	if err != nil {
		t.Fatal(err)
	}
	s.lock.apiAttempt(s.cfg, netip.MustParseAddr("203.0.113.9"), func() (bool, error) { return false, nil })
	sameStrings(t, "lockouts", queryStrings(t, s.store, "SELECT key, locked FROM lockouts ORDER BY key"), "198.51.100.2|1", "203.0.113.9|0")

	// Over the cap, the entries that waited least recently go, unlocked first.
	err = s.store.tx(func(tx *sql.Tx) error {
		for i := 0; i < maxIPs+5; i++ {
			e := &lockEntry{Failures: 1, Until: time.Now().Add(time.Duration(i+1) * time.Minute)}
			if i < 3 {
				e.Locked, e.Until = true, time.Now().Add(-time.Hour) // oldest, but locked
			}
			if err := putLockEntry(tx, kindIP, fmt.Sprintf("10.%d.%d.%d", i>>16, (i>>8)&255, i&255), e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s.lock.apiAttempt(s.cfg, netip.MustParseAddr("203.0.113.10"), func() (bool, error) { return false, nil })
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM lockouts WHERE kind = 'ip'"); n > maxIPs {
		t.Errorf("%d addresses kept, the cap is %d", n, maxIPs)
	}
	if n := scanInt(t, s.store, "SELECT COUNT(*) FROM lockouts WHERE kind = 'ip' AND locked = 1"); n != 4 {
		t.Errorf("%d locked addresses kept, want the 4 that were locked", n)
	}
}

// `web unlock` is another process: it opens its own connection to spark.db
// while the server holds one. What it clears is gone on the server's next
// attempt, with nothing restarted or reloaded.
func TestUnlockAgainstTheDatabaseWhileTheServerHoldsIt(t *testing.T) {
	s := newTestServer(t, "remote")
	s.cfg.PenaltyStart, s.cfg.LockoutAfter = 0, 2
	insertAccount(t, s, "sam")

	// Lock the account, and lock two addresses (a v4 one and a whole v6 /64).
	for i := 0; i < 2; i++ {
		if v, err := s.lock.begin("sam", true); err != nil || !v.ok {
			t.Fatalf("begin %d: %+v %v", i, v, err)
		}
		s.lock.end(s.cfg, "sam", true, false)
		s.lock.mu.Lock()
		s.lock.change("sam", true, func(e *lockEntry) *lockEntry { e.Until = time.Time{}; return e })
		s.lock.mu.Unlock()
	}
	if v, _ := s.lock.begin("sam", true); !v.locked {
		t.Fatalf("sam not locked: %+v", v)
	}
	v4, v6 := netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("2001:db8:1:2:3:4:5:6")
	for _, ip := range []netip.Addr{v4, v6} {
		for i := 0; i < 2; i++ {
			s.lock.apiAttempt(s.cfg, ip, func() (bool, error) { return false, nil })
			if _, err := s.store.db.Exec("UPDATE lockouts SET until = ? WHERE kind = 'ip'", timeText(time.Time{})); err != nil {
				t.Fatal(err)
			}
		}
		if v, _, _ := s.lock.apiAttempt(s.cfg, ip, func() (bool, error) { return true, nil }); !v.locked {
			t.Fatalf("%s not locked: %+v", ip, v)
		}
	}

	// The command, as main runs it: through runCommand, from another store on
	// the same root, while s.store stays open.
	run := func(args ...string) int { return runCommand(config{Root: s.cfg.Root}, args) }
	if code := run("unlock", "sam"); code != 0 {
		t.Fatalf("unlock sam: exit %d", code)
	}
	if v, err := s.lock.begin("sam", true); err != nil || !v.ok {
		t.Errorf("the server still refuses sam after web unlock: %+v %v", v, err)
	}
	s.lock.end(s.cfg, "sam", true, true)

	if code := run("unlock", "--ip", "203.0.113.9"); code != 0 {
		t.Fatalf("unlock --ip: exit %d", code)
	}
	if v, _, err := s.lock.apiAttempt(s.cfg, v4, func() (bool, error) { return true, nil }); err != nil || !v.ok {
		t.Errorf("the server still blocks the v4 address after web unlock: %+v %v", v, err)
	}
	// Any address of the /64 clears the whole /64.
	if code := run("unlock", "--ip", "2001:db8:1:2::99"); code != 0 {
		t.Fatalf("unlock --ip v6: exit %d", code)
	}
	if v, _, err := s.lock.apiAttempt(s.cfg, v6, func() (bool, error) { return true, nil }); err != nil || !v.ok {
		t.Errorf("the server still blocks the v6 /64 after web unlock: %+v %v", v, err)
	}

	// Nothing to clear, and bad arguments, are not failures of the command.
	if code := run("unlock", "nobody"); code != 0 {
		t.Errorf("unlock of an account with no failures: exit %d", code)
	}
	if code := run("unlock", "--ip", "not-an-ip"); code != 1 {
		t.Errorf("unlock of a bad address: exit %d, want 1", code)
	}
	if code := run("unlock"); code != 2 {
		t.Errorf("unlock with no name: exit %d, want 2", code)
	}
}

// With no spark.db there is nothing to clear, and the command doesn't make one.
func TestUnlockWithoutADatabase(t *testing.T) {
	root := t.TempDir()
	if ok, err := unlock(root, false, "sam"); ok || err != nil {
		t.Errorf("unlock = %v, %v", ok, err)
	}
	if pathExists(filepath.Join(root, dbFile)) {
		t.Error("unlock created spark.db")
	}
}
