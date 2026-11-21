package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"
)

// A file's priority and archive flag live in the file_state table, not in
// the snapshot, because a skill or autospark posts a whole new snapshot each
// time and would overwrite a priority set in the web app or on a remote. A
// file seen for the first time starts at newPriority.

// stateRow is one row of file_state, keyed by snapshot id. On remote,
// PrioritySet is the remote's own clock when the change arrived, and the
// latest stamp wins.
type stateRow struct {
	Priority    string
	PrioritySet time.Time
	Archived    bool
	ArchiveAt   *time.Time // archived automatically from then on
}

// newPriority is where every new project starts. Priority is set in the web
// app, never in the snapshot; a priority line left in an old snapshot is
// ignored.
const newPriority = "3"

// queryer and execer are what *sql.DB and *sql.Tx share. Code inside a
// store.tx must pass its tx, never the store's db.
type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// parseTime reads a time written by timeText. Empty text is the zero time.
func parseTime(text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, text)
}

const stateColumns = "id, priority, priority_set, archived, archive_at"

type rowScanner interface{ Scan(dest ...any) error }

func scanState(sc rowScanner) (id string, e *stateRow, err error) {
	var set string
	var archiveAt sql.NullString
	e = &stateRow{}
	if err := sc.Scan(&id, &e.Priority, &set, &e.Archived, &archiveAt); err != nil {
		return "", nil, err
	}
	if e.PrioritySet, err = parseTime(set); err != nil {
		return "", nil, fmt.Errorf("file_state %s: priority_set: %w", id, err)
	}
	if archiveAt.Valid {
		at, err := parseTime(archiveAt.String)
		if err != nil {
			return "", nil, fmt.Errorf("file_state %s: archive_at: %w", id, err)
		}
		e.ArchiveAt = &at
	}
	return id, e, nil
}

// readFileStates returns every file_state row by id.
func readFileStates(q queryer) (map[string]*stateRow, error) {
	rows, err := q.Query("SELECT " + stateColumns + " FROM file_state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*stateRow{}
	for rows.Next() {
		id, e, err := scanState(rows)
		if err != nil {
			return nil, err
		}
		out[id] = e
	}
	return out, rows.Err()
}

// getFileState returns one row, or nil if the id has none.
func getFileState(q queryer, id string) (*stateRow, error) {
	_, e, err := scanState(q.QueryRow("SELECT "+stateColumns+" FROM file_state WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// putFileState writes a row, replacing the id's old one.
func putFileState(x execer, id string, e *stateRow) error {
	var archiveAt any
	if e.ArchiveAt != nil {
		archiveAt = timeText(*e.ArchiveAt)
	}
	_, err := x.Exec(`INSERT INTO file_state (id, priority, priority_set, archived, archive_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET priority = excluded.priority, priority_set = excluded.priority_set,
			archived = excluded.archived, archive_at = excluded.archive_at`,
		id, e.Priority, timeText(e.PrioritySet), e.Archived, archiveAt)
	return err
}

// applyState copies each file's state onto it, seeding file_state for files
// it hasn't seen and archiving files whose archive date has passed.
func (s *server) applyState(projects []*Project) error {
	return s.store.tx(func(tx *sql.Tx) error {
		states, err := readFileStates(tx)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, p := range projects {
			e := states[p.ID]
			changed := false
			if e == nil {
				e = &stateRow{Priority: newPriority, PrioritySet: now.UTC()}
				changed = true
			}
			if e.ArchiveAt != nil && now.After(*e.ArchiveAt) {
				e.Archived, e.ArchiveAt = true, nil
				changed = true
			}
			if changed {
				if err := putFileState(tx, p.ID, e); err != nil {
					return err
				}
			}
			p.Priority, p.Archived = e.Priority, e.Archived
		}
		return nil
	})
}

// errNotArchived is returned inside the delete transaction when the file is
// not archived (any more).
var errNotArchived = errors.New("not archived")

// changeState sets a file's priority, or archives, unarchives or deletes it,
// from the form on the project page and the Archived list in settings.
func (s *server) changeState(w http.ResponseWriter, r *http.Request) {
	if !s.checkPost(r) {
		http.Error(w, "This form has expired. Reload the page and try again.", http.StatusForbidden)
		return
	}
	projects, err := s.loadProjects()
	if err != nil {
		log.Printf("load projects: %v", err)
		http.Error(w, "Could not read the project directory. Check the server log.", http.StatusInternalServerError)
		return
	}
	var p *Project
	for _, f := range projects {
		if f.ID == r.PostFormValue("file") && f.Key == r.PathValue("key") {
			p = f
		}
	}
	if p == nil {
		http.NotFound(w, r)
		return
	}
	if !s.mode.canEdit(viewer(r), p) {
		http.Error(w, "Only the file's owner or an admin can change this.", http.StatusForbidden)
		return
	}

	back := "/p/" + url.PathEscape(p.Key)
	if p.Owner != "" {
		back += "?u=" + url.QueryEscape(p.Owner)
	}
	action, priority := r.PostFormValue("action"), r.PostFormValue("priority")
	switch action {
	case "priority":
		if _, ok := priorityNames[priority]; !ok {
			http.Error(w, "Unknown priority.", http.StatusBadRequest)
			return
		}
	case "archive":
		back = "/"
	case "unarchive":
		back = "/settings"
	case "delete":
		// The browser's required box is a convenience; this is the check.
		if r.PostFormValue("confirm") == "" {
			http.Error(w, "Tick the box to confirm the delete.", http.StatusBadRequest)
			return
		}
		if !p.Archived {
			http.Error(w, "Only an archived project can be deleted.", http.StatusBadRequest)
			return
		}
		back = "/settings"
	default:
		http.Error(w, "Unknown action.", http.StatusBadRequest)
		return
	}

	if action == "delete" {
		err = s.store.tx(func(tx *sql.Tx) error { return deleteArchived(tx, p.ID) })
		switch {
		case errors.Is(err, errNotArchived):
			http.Error(w, "Only an archived project can be deleted.", http.StatusBadRequest)
			return
		case err != nil:
			log.Printf("delete snapshot: %v", err)
			http.Error(w, "Could not delete the snapshot. Check the server log.", http.StatusInternalServerError)
			return
		}
		by := ""
		if v := viewer(r); v != nil {
			by = v.Username
		}
		s.securityEvent(r, "snapshot deleted", p.Owner, "id", p.ID, "by", by)
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}

	err = s.store.tx(func(tx *sql.Tx) error {
		e, err := getFileState(tx, p.ID)
		if err != nil {
			return err
		}
		if e == nil { // loadProjects seeded it, unless the row was just removed
			e = &stateRow{Priority: p.Priority, Archived: p.Archived}
		}
		switch action {
		case "priority":
			e.Priority, e.PrioritySet = priority, time.Now().UTC()
		case "archive":
			e.Archived, e.ArchiveAt = true, nil // a choice made by hand wins
		case "unarchive":
			e.Archived, e.ArchiveAt = false, nil
		}
		return putFileState(tx, p.ID, e)
	})
	if err != nil {
		log.Printf("save state: %v", err)
		http.Error(w, "Could not save the change. Check the server log.", http.StatusInternalServerError)
		return
	}
	s.mode.stateChanged()
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// deleteArchived removes a snapshot and everything kept about it: its
// file_state, its sync_records and the folders linked to it. It runs inside
// the caller's transaction and uses only tx. It checks the archive flag again
// in that transaction, so a snapshot unarchived since the page was read is
// left alone and errNotArchived comes back.
func deleteArchived(tx *sql.Tx, id string) error {
	e, err := getFileState(tx, id)
	if err != nil {
		return err
	}
	if e == nil || !e.Archived {
		return errNotArchived
	}
	for _, table := range []string{"snapshots", "file_state", "sync_records", "paths"} {
		// table is one of the names above, never input.
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE id = ?", id); err != nil {
			return err
		}
	}
	return nil
}
