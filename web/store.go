package main

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite" // pure Go driver, so the build keeps CGO_ENABLED=0
)

// Everything Spark stores lives in SparkRoot/spark.db (schema/*.sql).

//go:embed schema/*.sql
var schemaFS embed.FS

const dbFile = "spark.db"

// store is the SQLite database. It holds one connection, so access inside
// this process is serialized the way the old per-file mutexes were; another
// process, such as `web unlock`, waits on busy_timeout.
type store struct {
	db *sql.DB
}

// openStore creates SparkRoot/spark.db if needed, opens it and applies any
// migrations it has not seen.
func openStore(root string) (*store, error) {
	path := filepath.Join(root, dbFile)
	// Create the file ourselves first, so it is 0600 from the start; the
	// driver would create it with the umask's default.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}

	// _txlock=immediate makes every database/sql transaction BEGIN IMMEDIATE,
	// so the write lock is taken up front and a read-modify-write never has to
	// upgrade a read lock (which would fail with SQLITE_BUSY). journal_mode
	// DELETE is the rollback journal: no shared-memory file, so it works on
	// Docker Desktop and FUSE bind mounts.
	q := url.Values{}
	q.Set("_txlock", "immediate")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "journal_mode(DELETE)")
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	st := &store{db: db}
	if err := st.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return st, nil
}

func (st *store) close() error { return st.db.Close() }

// tx runs fn in one BEGIN IMMEDIATE transaction: it commits if fn returns nil
// and rolls back if fn returns an error or panics.
//
// Code inside fn must use the tx it is given, never the store's db handle.
// The store has a single connection, which the transaction holds until it
// ends, so a query on st.db from inside fn waits for a connection that never
// frees and deadlocks.
func (st *store) tx(fn func(*sql.Tx) error) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return errors.Join(err, rbErr)
		}
		return err
	}
	return tx.Commit()
}

// migration is one schema/NNNN_name.sql file. PRAGMA user_version holds the
// number of the last one applied.
type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := schemaFS.ReadDir("schema")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for _, e := range entries {
		name := e.Name()
		num, _, _ := strings.Cut(name, "_")
		v, err := strconv.Atoi(num)
		if err != nil || v < 1 || !strings.HasSuffix(name, ".sql") {
			return nil, fmt.Errorf("schema/%s: name must be NNNN_name.sql", name)
		}
		data, err := schemaFS.ReadFile("schema/" + name)
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{v, name, string(data)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	for i, m := range ms {
		if m.version != i+1 {
			return nil, fmt.Errorf("schema/%s: migrations must be numbered 1, 2, 3 without gaps", m.name)
		}
	}
	return ms, nil
}

// migrate applies each migration newer than the database's user_version, each
// in its own transaction together with the version bump.
func (st *store) migrate() error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	return st.tx(func(tx *sql.Tx) error {
		// Read the version inside the transaction, so two processes starting
		// together don't both apply the same migration.
		var have int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&have); err != nil {
			return err
		}
		if have > len(ms) {
			return fmt.Errorf("the database is from a newer Spark (schema version %d, this one knows %d)", have, len(ms))
		}
		for _, m := range ms[have:] {
			if _, err := tx.Exec(m.sql); err != nil {
				return fmt.Errorf("migration %s: %w", m.name, err)
			}
			// PRAGMA takes no bound parameters; m.version is our own integer.
			if _, err := tx.Exec("PRAGMA user_version = " + strconv.Itoa(m.version)); err != nil {
				return err
			}
		}
		return nil
	})
}

// timeText is how times are stored: RFC 3339 in UTC, to the nanosecond.
func timeText(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// snapshotUpdated returns the front matter's last_updated for the
// snapshots.last_updated column, or "" if the content doesn't parse or the
// value is not an ISO 8601 timestamp with offset.
func snapshotUpdated(raw []byte) string {
	fm, _, err := splitFrontMatter(raw)
	if err != nil {
		return ""
	}
	var meta frontMatter
	if err := yaml.Unmarshal(fm, &meta); err != nil {
		return ""
	}
	if _, err := time.Parse(time.RFC3339, meta.LastUpdated); err != nil {
		return ""
	}
	return meta.LastUpdated
}
