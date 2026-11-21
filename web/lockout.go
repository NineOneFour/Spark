package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Failed logins count per account, and wrong API keys per client address, on
// one penalty schedule (SPARK_PENALTY_START, SPARK_LOCKOUT_AFTER,
// SPARK_LOCKOUT). After a failure the account or address is refused for a
// while; a refused attempt isn't checked and doesn't count. Enough failures
// lock it until `web unlock`. The state is in the lockouts table, read on
// every attempt, so that command, a separate process, can clear it while the
// server runs.

const (
	// The lockouts table's kind column.
	kindAccount = "account"
	kindIP      = "ip"
	// maxGhosts caps the usernames tracked that have no account.
	maxGhosts = 10000
	// ghostKeyLength cuts long typed usernames down before they are kept.
	ghostKeyLength = 64
	// maxIPs caps the addresses kept in the table, and ipForgetAfter is how
	// long after its last wait an address that isn't locked is forgotten.
	maxIPs        = 10000
	ipForgetAfter = 24 * time.Hour
)

const lockedText = "This account is locked after too many failed logins. Whoever runs this Spark can unlock it with: web unlock <username>"

// penalty is how long the nth failure in a row makes the caller wait, and
// whether it locks instead: a 2 s wait up to the start, then 30 s, then 1,
// 2, 4, 8, 16 and 32 minutes, and 32 from there on. A start of 0 means 2 s
// forever.
func (c config) penalty(n int) (wait time.Duration, locked bool) {
	if c.LockoutAfter > 0 && n >= c.LockoutAfter {
		return 0, true
	}
	switch {
	case c.PenaltyStart == 0 || n <= c.PenaltyStart:
		return 2 * time.Second, false
	case n == c.PenaltyStart+1:
		return 30 * time.Second, false
	}
	return time.Minute << min(n-c.PenaltyStart-2, 5), false
}

// lockEntry is one row of the lockouts table. The json tags are the old
// lockouts.json the import reads.
type lockEntry struct {
	Failures int       `json:"failures"`
	Until    time.Time `json:"until"` // refused before this
	Locked   bool      `json:"locked,omitempty"`
}

type lockouts struct {
	st *store

	mu sync.Mutex // serializes the attempts below, and guards inFlight and ghosts
	// inFlight holds the usernames being checked right now. One attempt at
	// a time per account, so parallel guesses can't all slip into one wait.
	inFlight map[string]bool
	// ghosts are usernames with no account. They follow the same schedule,
	// so a refusal doesn't reveal whether an account exists, but they live
	// only in memory, capped, so guessing names can't grow the database.
	ghosts map[string]*lockEntry
}

func newLockouts(st *store) *lockouts {
	return &lockouts{
		st:       st,
		inFlight: map[string]bool{},
		ghosts:   map[string]*lockEntry{},
	}
}

// readLockEntry returns the entry for an account or an address, or nil.
func readLockEntry(q queryer, kind, key string) (*lockEntry, error) {
	var until string
	e := &lockEntry{}
	err := q.QueryRow("SELECT failures, until, locked FROM lockouts WHERE kind = ? AND key = ?", kind, key).Scan(&e.Failures, &until, &e.Locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if e.Until, err = parseTime(until); err != nil {
		return nil, fmt.Errorf("lockouts %s %q: until: %w", kind, key, err)
	}
	return e, nil
}

func putLockEntry(x execer, kind, key string, e *lockEntry) error {
	_, err := x.Exec(`INSERT INTO lockouts (kind, key, failures, until, locked) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (kind, key) DO UPDATE SET failures = excluded.failures, until = excluded.until, locked = excluded.locked`,
		kind, key, e.Failures, timeText(e.Until), e.Locked)
	return err
}

func deleteLockEntry(x execer, kind, key string) error {
	_, err := x.Exec("DELETE FROM lockouts WHERE kind = ? AND key = ?", kind, key)
	return err
}

// pruneStoredIPs applies pruneIPs to the address entries in the table. It
// runs in the transaction that wrote the newest entry.
func pruneStoredIPs(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT key, failures, until, locked FROM lockouts WHERE kind = ?", kindIP)
	if err != nil {
		return err
	}
	ips := map[string]*lockEntry{}
	for rows.Next() {
		var key, until string
		e := &lockEntry{}
		if err := rows.Scan(&key, &e.Failures, &until, &e.Locked); err != nil {
			rows.Close()
			return err
		}
		// An unreadable time counts as long ago: such an entry that isn't
		// locked is forgotten.
		e.Until, _ = parseTime(until)
		ips[key] = e
	}
	err = rows.Err()
	rows.Close() // before the deletes: the transaction has one connection
	if err != nil {
		return err
	}
	kept := maps.Clone(ips)
	pruneIPs(kept)
	for key := range ips {
		if _, ok := kept[key]; !ok {
			if err := deleteLockEntry(tx, kindIP, key); err != nil {
				return err
			}
		}
	}
	return nil
}

// ipKey is what an address counts under. One IPv6 host usually holds a
// whole /64, so its failures count together.
func ipKey(ip netip.Addr) string {
	if ip.Is6() && !ip.Is4In6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.Unmap().String()
}

// pruneIPs forgets addresses whose last wait ended long ago, then, over the
// cap, the ones that waited least recently, unlocked ones first.
func pruneIPs(ips map[string]*lockEntry) {
	cutoff := time.Now().Add(-ipForgetAfter)
	for k, e := range ips {
		if !e.Locked && e.Until.Before(cutoff) {
			delete(ips, k)
		}
	}
	if len(ips) <= maxIPs {
		return
	}
	keys := make([]string, 0, len(ips))
	for k := range ips {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		ea, eb := ips[a], ips[b]
		if ea.Locked != eb.Locked {
			if ea.Locked {
				return 1
			}
			return -1
		}
		return ea.Until.Compare(eb.Until)
	})
	for _, k := range keys[:len(keys)-maxIPs] {
		delete(ips, k)
	}
}

// apiAttempt runs check (is the API key right?) for a request from ip,
// unless the address is waiting out a penalty or is locked. The check is
// quick, so it runs under the lock and parallel guesses can't share a wait.
// check may use the store: no transaction is open while it runs. after is the
// address's entry following a wrong key.
func (l *lockouts) apiAttempt(cfg config, ip netip.Addr, check func() (bool, error)) (v verdict, after *lockEntry, err error) {
	key := ipKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	e, err := readLockEntry(l.st.db, kindIP, key)
	if err != nil {
		return verdict{}, nil, err
	}
	if e != nil && e.Locked {
		return verdict{locked: true}, nil, nil
	}
	if e != nil {
		if left := time.Until(e.Until); left > 0 {
			return verdict{wait: left}, nil, nil
		}
	}
	right, err := check()
	if err != nil {
		return verdict{}, nil, err
	}
	if right {
		if e == nil {
			return verdict{ok: true}, nil, nil
		}
		return verdict{ok: true}, nil, deleteLockEntry(l.st.db, kindIP, key)
	}
	n := 1
	if e != nil {
		n = e.Failures + 1
	}
	wait, locked := cfg.penalty(n)
	after = &lockEntry{Failures: n, Until: time.Now().UTC().Add(wait), Locked: locked}
	err = l.st.tx(func(tx *sql.Tx) error {
		if err := putLockEntry(tx, kindIP, key, after); err != nil {
			return err
		}
		return pruneStoredIPs(tx)
	})
	return verdict{}, after, err
}

func ghostKey(username string) string {
	if len(username) > ghostKeyLength {
		return username[:ghostKeyLength]
	}
	return username
}

// change runs fn on username's entry (nil if there is none) under the lock.
// fn returns the entry to keep, or nil to drop it. Known accounts are read
// from and written to the table; ghosts stay in memory.
func (l *lockouts) change(username string, known bool, fn func(e *lockEntry) *lockEntry) error {
	if !known {
		key := ghostKey(username)
		if e := fn(l.ghosts[key]); e != nil {
			l.addGhost(key, e)
		} else {
			delete(l.ghosts, key)
		}
		return nil
	}
	return l.st.tx(func(tx *sql.Tx) error {
		old, err := readLockEntry(tx, kindAccount, username)
		if err != nil {
			return err
		}
		e := fn(old)
		switch {
		case e == nil && old == nil:
			return nil
		case e != nil:
			return putLockEntry(tx, kindAccount, username, e)
		}
		return deleteLockEntry(tx, kindAccount, username)
	})
}

// addGhost keeps a ghost entry, making room when the map is full: first by
// dropping entries whose wait is over, then any entry.
func (l *lockouts) addGhost(key string, e *lockEntry) {
	if _, ok := l.ghosts[key]; !ok && len(l.ghosts) >= maxGhosts {
		now := time.Now()
		for k, g := range l.ghosts {
			if !g.Locked && now.After(g.Until) {
				delete(l.ghosts, k)
			}
		}
		for k := range l.ghosts {
			if len(l.ghosts) < maxGhosts {
				break
			}
			delete(l.ghosts, k)
		}
	}
	l.ghosts[key] = e
}

// verdict is what begin decided about a login attempt.
type verdict struct {
	ok     bool          // check the password
	wait   time.Duration // when refused and not locked: how long is left
	locked bool
}

// begin decides whether a login attempt for username may be checked. When
// it may, the caller must call end with the result.
func (l *lockouts) begin(username string, known bool) (verdict, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := username
	if !known {
		key = ghostKey(username)
	}
	if l.inFlight[key] {
		return verdict{wait: 2 * time.Second}, nil
	}
	var e *lockEntry
	if known {
		var err error
		if e, err = readLockEntry(l.st.db, kindAccount, username); err != nil {
			return verdict{}, err
		}
	} else {
		e = l.ghosts[key]
	}
	if e != nil && e.Locked {
		return verdict{locked: true}, nil
	}
	if e != nil {
		if left := time.Until(e.Until); left > 0 {
			return verdict{wait: left}, nil
		}
	}
	l.inFlight[key] = true
	return verdict{ok: true}, nil
}

// end records the result of an attempt begin allowed. A correct password
// clears the count; a wrong one moves it along the schedule. It returns the
// entry after a failure.
func (l *lockouts) end(cfg config, username string, known, correct bool) (*lockEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := username
	if !known {
		key = ghostKey(username)
	}
	delete(l.inFlight, key)
	var after *lockEntry
	err := l.change(username, known, func(e *lockEntry) *lockEntry {
		if correct {
			return nil
		}
		n := 1
		if e != nil {
			n = e.Failures + 1
		}
		wait, locked := cfg.penalty(n)
		after = &lockEntry{Failures: n, Until: time.Now().UTC().Add(wait), Locked: locked}
		return after
	})
	return after, err
}

// forget drops an account's entry, for an account that was removed.
func (l *lockouts) forget(username string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.change(username, true, func(*lockEntry) *lockEntry { return nil })
}

// unlock clears an account's or an address's failures and lock. It runs as
// its own process (`web unlock`), which opens spark.db beside the server's
// connection and waits on busy_timeout if the server is writing. It reports
// whether there was anything to clear.
func unlock(root string, ip bool, name string) (bool, error) {
	if _, err := os.Stat(filepath.Join(root, dbFile)); errors.Is(err, fs.ErrNotExist) {
		return false, nil // no database yet, so nothing to clear
	}
	st, err := openStore(root)
	if err != nil {
		return false, err
	}
	defer st.close()
	return unlockIn(st, ip, name)
}

func unlockIn(st *store, ip bool, name string) (bool, error) {
	kind, key := kindAccount, name
	if ip {
		addr, err := netip.ParseAddr(name)
		if err != nil {
			return false, fmt.Errorf("%q is not an IP address", name)
		}
		kind, key = kindIP, ipKey(addr)
	}
	res, err := st.db.Exec("DELETE FROM lockouts WHERE kind = ? AND key = ?", kind, key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// waitText is a wait as people say it, rounded up.
func waitText(d time.Duration) string {
	if d <= time.Minute {
		s := int((d + time.Second - 1) / time.Second)
		if s == 1 {
			return "1 second"
		}
		return fmt.Sprintf("%d seconds", s)
	}
	m := int((d + time.Minute - 1) / time.Minute)
	return fmt.Sprintf("%d minutes", m)
}
