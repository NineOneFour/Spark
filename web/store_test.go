package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func openTestStore(t *testing.T, root string) *store {
	t.Helper()
	st, err := openStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	return st
}

func scanInt(t *testing.T, st *store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestStoreMigrations(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)

	ms, err := loadMigrations()
	if err != nil || len(ms) == 0 {
		t.Fatalf("loadMigrations = %v, %v", ms, err)
	}
	if got := scanInt(t, st, "PRAGMA user_version"); got != len(ms) {
		t.Errorf("user_version = %d, want %d", got, len(ms))
	}
	for _, table := range []string{
		"meta", "project_types", "priority_colors", "scan_roots", "snapshots", "file_state",
		"sync_records", "paths", "remotes", "remote_types", "accounts", "api_keys", "invites",
		"sessions", "lockouts",
	} {
		if scanInt(t, st, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table) != 1 {
			t.Errorf("table %s is missing", table)
		}
	}

	// The connection settings the plan asks for.
	if got := scanInt(t, st, "PRAGMA foreign_keys"); got != 1 {
		t.Errorf("foreign_keys = %d", got)
	}
	if got := scanInt(t, st, "PRAGMA busy_timeout"); got != 5000 {
		t.Errorf("busy_timeout = %d", got)
	}
	var mode string
	if err := st.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Errorf("journal_mode = %q, %v", mode, err)
	}
	if got := st.db.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d", got)
	}

	// Reopening keeps the data and the version; nothing is applied twice.
	if err := st.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO meta (key, value) VALUES ('k', 'v')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st.close()
	st = openTestStore(t, root)
	if got := scanInt(t, st, "PRAGMA user_version"); got != len(ms) {
		t.Errorf("user_version after reopen = %d", got)
	}
	if scanInt(t, st, "SELECT COUNT(*) FROM meta WHERE key = 'k'") != 1 {
		t.Error("data lost on reopen")
	}
}

func TestStoreMigrateFromVersionZero(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)
	// Pretend the database is at version 0 with no tables: migrate applies
	// everything again, in one transaction, and records the version.
	if err := st.tx(func(tx *sql.Tx) error {
		for _, drop := range []string{"lockouts", "sessions", "invites", "api_keys", "accounts", "remote_types", "remotes", "paths", "sync_records", "file_state", "snapshots", "scan_roots", "priority_colors", "project_types", "meta"} {
			if _, err := tx.Exec("DROP TABLE " + drop); err != nil {
				return err
			}
		}
		_, err := tx.Exec("PRAGMA user_version = 0")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.migrate(); err != nil {
		t.Fatal(err)
	}
	if scanInt(t, st, "PRAGMA user_version") < 1 || scanInt(t, st, "SELECT COUNT(*) FROM meta") != 0 {
		t.Error("migrate did not rebuild the schema")
	}
}

func TestStoreRefusesNewerDatabase(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)
	if err := st.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec("PRAGMA user_version = 9999")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st.close()
	if _, err := openStore(root); err == nil {
		t.Fatal("a database from a newer Spark was opened")
	}
}

func TestStoreFileMode(t *testing.T) {
	root := t.TempDir()
	openTestStore(t, root)
	info, err := os.Stat(filepath.Join(root, dbFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("spark.db mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestStoreTxCommitAndRollback(t *testing.T) {
	st := openTestStore(t, t.TempDir())
	put := func(tx *sql.Tx, k string) error {
		_, err := tx.Exec("INSERT INTO meta (key, value) VALUES (?, 'v')", k)
		return err
	}

	if err := st.tx(func(tx *sql.Tx) error { return put(tx, "committed") }); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := st.tx(func(tx *sql.Tx) error {
		if err := put(tx, "rolled-back"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("tx error = %v, want boom", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		st.tx(func(tx *sql.Tx) error {
			put(tx, "panicked")
			panic("oops")
		})
	}()

	if scanInt(t, st, "SELECT COUNT(*) FROM meta WHERE key = 'committed'") != 1 {
		t.Error("a committed write is missing")
	}
	if scanInt(t, st, "SELECT COUNT(*) FROM meta WHERE key IN ('rolled-back', 'panicked')") != 0 {
		t.Error("a rolled-back write survived")
	}
	// The single connection came back after each rollback.
	if err := st.tx(func(tx *sql.Tx) error { return put(tx, "after") }); err != nil {
		t.Fatalf("store unusable after a rollback: %v", err)
	}
}

// Transactions in one process run one at a time, so a read-modify-write can't
// lose an update.
func TestStoreTxSerializes(t *testing.T) {
	st := openTestStore(t, t.TempDir())
	if _, err := st.db.Exec("INSERT INTO meta (key, value) VALUES ('n', '0')"); err != nil {
		t.Fatal(err)
	}
	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- st.tx(func(tx *sql.Tx) error {
				var v string
				if err := tx.QueryRow("SELECT value FROM meta WHERE key = 'n'").Scan(&v); err != nil {
					return err
				}
				n, _ := strconv.Atoi(v)
				_, err := tx.Exec("UPDATE meta SET value = ? WHERE key = 'n'", strconv.Itoa(n+1))
				return err
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var v string
	st.db.QueryRow("SELECT value FROM meta WHERE key = 'n'").Scan(&v)
	if v != strconv.Itoa(workers) {
		t.Errorf("counter = %s, want %d: an update was lost", v, workers)
	}
}

// tx is BEGIN IMMEDIATE: it holds the write lock from the start, before its
// first statement, so another process can't write meanwhile.
func TestStoreTxTakesWriteLockAtBegin(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)

	other, err := sql.Open("sqlite", "file:"+filepath.Join(root, dbFile)+"?_pragma=busy_timeout(50)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	var otherErr error
	if err := st.tx(func(tx *sql.Tx) error {
		// No statement has run yet; a deferred BEGIN would not hold the lock.
		_, otherErr = other.Exec("INSERT INTO meta (key, value) VALUES ('other', 'v')")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if otherErr == nil {
		t.Error("a second connection wrote while a transaction was open")
	}
	if _, err := other.Exec("INSERT INTO meta (key, value) VALUES ('other', 'v')"); err != nil {
		t.Errorf("the lock was not released after commit: %v", err)
	}
}

func TestSnapshotUpdated(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"valid", "---\nproject: A\ndescription: d\nlast_updated: 2026-01-02T03:04:05-05:00\nproject_type: x\n---\nbody\n", "2026-01-02T03:04:05-05:00"},
		{"crlf", "---\r\nproject: A\r\nlast_updated: 2026-01-02T03:04:05Z\r\n---\r\n", "2026-01-02T03:04:05Z"},
		{"no front matter", "just text", ""},
		{"unterminated", "---\nlast_updated: 2026-01-02T03:04:05Z\n", ""},
		{"bad timestamp", "---\nlast_updated: yesterday\n---\n", ""},
		{"no timestamp", "---\nproject: A\n---\n", ""},
		{"bad yaml", "---\n: : :\n  - [\n---\n", ""},
	} {
		if got := snapshotUpdated([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: snapshotUpdated = %q, want %q", tc.name, got, tc.want)
		}
	}
}
