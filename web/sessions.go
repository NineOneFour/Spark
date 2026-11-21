package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"
)

// Sessions live on the server, in the sessions table, so logging out ends
// one for real and an account can be logged out everywhere. The cookie holds
// a random id; the table keeps only its hash, so reading the database doesn't
// let anyone log in. A session ends after SPARK_SESSION_IDLE without use, and
// 30 days after login whatever happens.

// lastSeenEvery is how stale a session's last use may get before it is
// written again, so browsing doesn't write to the database on every page.
const lastSeenEvery = 5 * time.Minute

// session is one row of the sessions table, apart from its hash. The json
// tags are the old sessions.json the import reads.
type session struct {
	Username string    `json:"username"`
	Created  time.Time `json:"created"`
	LastSeen time.Time `json:"last_seen"`
}

type sessionStore struct {
	st   *store
	idle time.Duration
}

func newSessionStore(st *store, idle time.Duration) *sessionStore {
	return &sessionStore{st: st, idle: idle}
}

func (ss *sessionStore) expired(s *session, now time.Time) bool {
	return now.Sub(s.LastSeen) > ss.idle || now.Sub(s.Created) > sessionLength
}

// get returns the session with this hash, or nil.
func (ss *sessionStore) get(q queryer, hash string) (*session, error) {
	var created, lastSeen string
	s := &session{}
	err := q.QueryRow("SELECT username, created, last_seen FROM sessions WHERE hash = ?", hash).Scan(&s.Username, &created, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if s.Created, err = parseTime(created); err != nil {
		return nil, fmt.Errorf("sessions: created: %w", err)
	}
	if s.LastSeen, err = parseTime(lastSeen); err != nil {
		return nil, fmt.Errorf("sessions: last_seen: %w", err)
	}
	return s, nil
}

// sweep deletes expired sessions. A row whose times can't be read is expired
// too: it could never be valid. Every write to the table ends with one, as
// every write to the old file did.
func (ss *sessionStore) sweep(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT hash, created, last_seen FROM sessions")
	if err != nil {
		return err
	}
	var drop []string
	now := time.Now()
	for rows.Next() {
		var hash, created, lastSeen string
		if err := rows.Scan(&hash, &created, &lastSeen); err != nil {
			rows.Close()
			return err
		}
		s := &session{}
		var cerr, lerr error
		s.Created, cerr = parseTime(created)
		s.LastSeen, lerr = parseTime(lastSeen)
		if cerr != nil || lerr != nil || ss.expired(s, now) {
			drop = append(drop, hash)
		}
	}
	err = rows.Err()
	rows.Close() // before the deletes: the transaction has one connection
	if err != nil {
		return err
	}
	for _, hash := range drop {
		if _, err := tx.Exec("DELETE FROM sessions WHERE hash = ?", hash); err != nil {
			return err
		}
	}
	return nil
}

// write runs change in a transaction, then sweeps expired sessions.
func (ss *sessionStore) write(change func(tx *sql.Tx) error) error {
	return ss.st.tx(func(tx *sql.Tx) error {
		if err := change(tx); err != nil {
			return err
		}
		return ss.sweep(tx)
	})
}

// create starts a session and returns its id, for the cookie.
func (ss *sessionStore) create(username string) (string, error) {
	id := randomToken(32)
	now := timeText(time.Now())
	return id, ss.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO sessions (hash, username, created, last_seen) VALUES (?, ?, ?, ?)", tokenHash(id), username, now, now)
		return err
	})
}

// lookup returns the username a session id belongs to, and notes its use. A
// session that can't be read is treated as not there.
func (ss *sessionStore) lookup(id string) (string, bool) {
	h := tokenHash(id)
	now := time.Now().UTC()
	s, err := ss.get(ss.st.db, h)
	if err != nil {
		log.Printf("load session: %v", err)
		return "", false
	}
	if s == nil {
		return "", false
	}
	if ss.expired(s, now) {
		err := ss.write(func(tx *sql.Tx) error {
			_, err := tx.Exec("DELETE FROM sessions WHERE hash = ?", h)
			return err
		})
		if err != nil {
			log.Printf("save sessions: %v", err)
		}
		return "", false
	}
	if now.Sub(s.LastSeen) > lastSeenEvery {
		// The session may have been ended since it was read; if the update
		// finds no row, it is gone.
		found := true
		err := ss.write(func(tx *sql.Tx) error {
			res, err := tx.Exec("UPDATE sessions SET last_seen = ? WHERE hash = ?", timeText(now), h)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			found = n > 0
			return err
		})
		if err != nil {
			log.Printf("save sessions: %v", err)
		} else if !found {
			return "", false
		}
	}
	return s.Username, true
}

// end ends one session.
func (ss *sessionStore) end(id string) error {
	return ss.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM sessions WHERE hash = ?", tokenHash(id))
		return err
	})
}

// endAll ends every session of an account except keepID ("" for none).
func (ss *sessionStore) endAll(username, keepID string) error {
	keep := ""
	if keepID != "" {
		keep = tokenHash(keepID)
	}
	return ss.write(func(tx *sql.Tx) error {
		// A hash is never empty, so keep == "" keeps nothing.
		_, err := tx.Exec("DELETE FROM sessions WHERE username = ? AND hash != ?", username, keep)
		return err
	})
}
