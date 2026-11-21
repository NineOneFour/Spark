package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// localMode is a deployment on one person's machine: snapshots arrive from
// the host, and the sync loop (local_sync.go) pushes them to remotes by
// project type.
type localMode struct {
	s    *server
	kick chan struct{} // asks the sync loop to push now

	keyMu sync.Mutex // serializes changes to the local API key (local_api.go)

	// Used by the sync loop only.
	limits   map[string]remoteLimits // by remote name
	nextCall map[string]time.Time    // by remote name: when pace lets the next call go
}

func newLocalMode(s *server) (*localMode, error) {
	if s.cfg.AllowNetwork && s.cfg.URL == nil {
		if s.auth == nil {
			log.Printf("SPARK_ALLOW_NETWORK is on and login is off: anyone who can reach %s can read every snapshot and change the settings, including where snapshots are pushed. Turn login on", s.cfg.Addr)
		} else {
			log.Printf("SPARK_ALLOW_NETWORK is on: answering to any host name, not only localhost")
		}
	}
	if s.cfg.AllowHTTPRemotes {
		log.Printf("SPARK_ALLOW_HTTP_REMOTES is on: API keys may travel unencrypted to http:// remotes on any address")
	}
	switch {
	case s.cfg.APIRate == 0:
		log.Printf("SPARK_API_RATE is 0: calls to the local API are not limited")
	case s.cfg.APIRate > defaultAPIRate:
		log.Printf("SPARK_API_RATE is %d: more local API calls than the recommended %d a minute", s.cfg.APIRate, defaultAPIRate)
	}
	l := &localMode{s: s, kick: make(chan struct{}, 1), limits: map[string]remoteLimits{}, nextCall: map[string]time.Time{}}
	if err := l.ensureConnection(); err != nil {
		return nil, fmt.Errorf("%s: %w", connectionFile, err)
	}
	go l.syncLoop()
	return l, nil
}

// hostAllowed: a local answers only to localhost unless SPARK_ALLOW_NETWORK
// is on, so a website can't reach it through the visitor's browser.
func (l *localMode) hostAllowed(host string) bool {
	return l.s.cfg.AllowNetwork || isLocalhost(host)
}

func (l *localMode) routes(mux *http.ServeMux) {
	s := l.s
	mux.HandleFunc("POST /settings/scan-roots", s.auth.require(s.updateSettings(l.changeScanRoots)))
	mux.HandleFunc("POST /settings/autospark", s.auth.require(s.updateSettings(l.changeAutospark)))
	mux.HandleFunc("POST /settings/local-key", s.auth.require(s.updateSettings(l.changeLocalKey)))
	mux.HandleFunc("POST /settings/remotes", s.auth.require(s.updateSettings(l.changeRemotes)))
	l.apiRoutes(mux)
}

// fileKey: local files are projectName__projectType, with no owner.
func (l *localMode) fileKey(id string) (string, string, bool) { return "", id, true }

func (l *localMode) acceptsType(name string, listed map[string]bool) bool { return listed[name] }

// Local has at most one account, so whoever can see the page owns it all.
func (l *localMode) canEdit(*account, *Project) bool { return true }
func (l *localMode) canEditSettings(*account) bool   { return true }

func (l *localMode) pageData(map[string]any) {}

func (l *localMode) stateChanged() {
	select {
	case l.kick <- struct{}{}:
	default: // a push is already pending
	}
}

func (l *localMode) settingsData(r *http.Request, v *account, data map[string]any) {
	roots, err := readScanRoots(l.s.store.db)
	if err != nil {
		log.Printf("load scan roots: %v", err)
	}
	remotes, err := readRemotes(l.s.store.db)
	if err != nil {
		log.Printf("load remotes: %v", err)
	}
	types, err := l.s.loadProjectTypes()
	if err != nil {
		log.Printf("load project types: %v", err)
	}
	every, err := readEveryGitRepo(l.s.store.db)
	if err != nil {
		log.Printf("load autospark setting: %v", err)
	}
	data["Local"] = true
	data["ScanRoots"] = roots
	data["EveryGitRepo"] = every
	data["Remotes"] = remoteViews(remotes, types)
}

func (l *localMode) changeScanRoots(r *http.Request) error {
	path := strings.TrimSpace(r.PostFormValue("path"))
	action := r.PostFormValue("action")
	return l.s.store.tx(func(tx *sql.Tx) error {
		roots, err := readScanRoots(tx)
		if err != nil {
			return err
		}
		switch action {
		case "add":
			// Autospark reads these on the host, so the container can't check
			// that they exist; it can only check that they are absolute.
			if !strings.HasPrefix(path, "/") && path != "~" && !strings.HasPrefix(path, "~/") {
				return userError("A scan root must start with / or ~/.")
			}
			if slices.Contains(roots, path) {
				return userError(fmt.Sprintf("%s is already a scan root.", path))
			}
			_, err = tx.Exec("INSERT INTO scan_roots (path, position) VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM scan_roots))", path)
		case "remove":
			_, err = tx.Exec("DELETE FROM scan_roots WHERE path = ?", path)
		default:
			return userError("Unknown action.")
		}
		return err
	})
}

// readEveryGitRepo returns meta.every_git_repo: whether autospark also runs
// in git repos that have no snapshot yet. It is on when the row is missing or
// not a boolean, which is the local API's default too.
func readEveryGitRepo(q queryer) (bool, error) {
	var v string
	err := q.QueryRow("SELECT value FROM meta WHERE key = 'every_git_repo'").Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return true, nil
	}
	return b, nil
}

// changeAutospark saves the Scan roots checkbox. An unticked box sends no
// field at all, so a missing every_git_repo means off.
func (l *localMode) changeAutospark(r *http.Request) error {
	return l.s.store.tx(func(tx *sql.Tx) error {
		return setMeta(tx, "every_git_repo", strconv.FormatBool(r.PostFormValue("every_git_repo") != ""))
	})
}

// changeLocalKey replaces the key the host skills use. The key itself is
// never shown: not on the page, not in the message, not in the log.
func (l *localMode) changeLocalKey(r *http.Request) error {
	if err := l.rotateLocalKey(); err != nil {
		return err
	}
	return noticeKeyReplaced
}

// checkScanRoot applies the scan root rule. Autospark reads the roots on the
// host, so the container can't check that they exist; it can only check that
// they are absolute.
func checkScanRoot(path string) error {
	if !strings.HasPrefix(path, "/") && path != "~" && !strings.HasPrefix(path, "~/") {
		return userError("A scan root must start with / or ~/.")
	}
	return nil
}

// insertScanRoot adds a scan root after the others. The caller has checked
// the path and that it is not there yet.
func insertScanRoot(x execer, path string) error {
	_, err := x.Exec("INSERT INTO scan_roots (path, position) VALUES (?, (SELECT COALESCE(MAX(position), -1) + 1 FROM scan_roots))", path)
	return err
}

// readScanRoots returns the scan roots in the order they were added.
func readScanRoots(q queryer) ([]string, error) {
	rows, err := q.Query("SELECT path FROM scan_roots ORDER BY position")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var roots []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		roots = append(roots, p)
	}
	return roots, rows.Err()
}

// remotesFile is the old Config file listing the remotes this deployment
// pushes to, which the first-start import reads. The key is kept as given:
// local needs it to push, and it never leaves this SparkRoot except in the
// Authorization header.
const remotesFile = "remotes.json"

type remoteConfig struct {
	Name  string   `json:"name"`
	URL   string   `json:"url"`
	Key   string   `json:"key"`
	Types []string `json:"types"` // local project types pushed to this remote
}

// remoteView is what the settings page shows of a remote: never the key.
type remoteView struct {
	Name  string
	URL   string
	Types []typeChoice
}

type typeChoice struct {
	Name    string
	Checked bool
}

// readRemotes returns the remotes in the order they were added, each with
// the types pushed to it.
func readRemotes(q queryer) ([]remoteConfig, error) {
	rows, err := q.Query("SELECT name, url, key FROM remotes ORDER BY position")
	if err != nil {
		return nil, err
	}
	var remotes []remoteConfig
	for rows.Next() {
		var rc remoteConfig
		if err := rows.Scan(&rc.Name, &rc.URL, &rc.Key); err != nil {
			rows.Close()
			return nil, err
		}
		remotes = append(remotes, rc)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	rows, err = q.Query("SELECT remote, type FROM remote_types ORDER BY remote, type")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(remotes, func(rc remoteConfig) bool { return rc.Name == name }); i >= 0 {
			remotes[i].Types = append(remotes[i].Types, typ)
		}
	}
	return remotes, rows.Err()
}

func remoteExists(q queryer, name string) (bool, error) {
	var n int
	err := q.QueryRow("SELECT COUNT(*) FROM remotes WHERE name = ?", name).Scan(&n)
	return n > 0, err
}

// remoteViews pairs each remote with every local type, ticked if pushed.
func remoteViews(remotes []remoteConfig, types []projectType) []remoteView {
	var views []remoteView
	for _, rc := range remotes {
		v := remoteView{Name: rc.Name, URL: rc.URL}
		for _, t := range types {
			v.Types = append(v.Types, typeChoice{t.Name, slices.Contains(rc.Types, t.Name)})
		}
		views = append(views, v)
	}
	return views
}

// changeRemotes adds a remote (after checking the URL and key work), saves
// which types go to it (only types the remote accepts), or removes it. The
// calls to the remote happen before the transaction, so a slow remote never
// holds the database; the transaction checks again what it relied on.
func (l *localMode) changeRemotes(r *http.Request) error {
	st := l.s.store
	name := strings.TrimSpace(r.PostFormValue("name"))
	action := r.PostFormValue("action")
	gone := userError(fmt.Sprintf("%s no longer exists.", name))

	switch action {
	case "add":
		if !typeNameRe.MatchString(name) {
			return userError("A remote name uses lowercase letters and digits, with words joined by hyphens, like work.")
		}
		exists := userError(fmt.Sprintf("%s already exists.", name))
		if ok, err := remoteExists(st.db, name); err != nil {
			return err
		} else if ok {
			return exists
		}
		rc := remoteConfig{
			Name: name,
			URL:  strings.TrimRight(strings.TrimSpace(r.PostFormValue("url")), "/"),
			Key:  strings.TrimSpace(r.PostFormValue("key")),
		}
		if u, err := url.Parse(rc.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return userError("The URL must start with https:// (or http://).")
		}
		if _, err := l.fetchRemoteTypes(rc); err != nil {
			return userError(fmt.Sprintf("Could not connect to %s: %v", rc.URL, err))
		}
		err := st.tx(func(tx *sql.Tx) error {
			if ok, err := remoteExists(tx, name); err != nil {
				return err
			} else if ok {
				return exists
			}
			if _, err := tx.Exec("INSERT INTO remotes (name, url, key, position) VALUES (?, ?, ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM remotes))", rc.Name, rc.URL, rc.Key); err != nil {
				return err
			}
			// A remote added under a removed one's name may be a different
			// server, so what was pushed to the old one says nothing about it.
			return forgetPushes(tx, name)
		})
		if err != nil {
			return err
		}
	case "types":
		remotes, err := readRemotes(st.db)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(remotes, func(rc remoteConfig) bool { return rc.Name == name })
		if i < 0 {
			return gone
		}
		chosen := r.PostForm["type"]
		// Only newly ticked types need the remote's say, so unticking
		// works while the remote is down.
		var added []string
		for _, t := range chosen {
			if !slices.Contains(remotes[i].Types, t) {
				added = append(added, t)
			}
		}
		if len(added) > 0 {
			accepted, err := l.fetchRemoteTypes(remotes[i])
			if err != nil {
				return userError(fmt.Sprintf("Could not reach %s to check its project types: %v", name, err))
			}
			for _, t := range added {
				if !accepted.All && !slices.Contains(accepted.Types, t) {
					return userError(fmt.Sprintf("%s does not accept %s projects. It accepts: %s.", name, t, strings.Join(accepted.Types, ", ")))
				}
			}
		}
		err = st.tx(func(tx *sql.Tx) error {
			if ok, err := remoteExists(tx, name); err != nil {
				return err
			} else if !ok {
				return gone
			}
			if _, err := tx.Exec("DELETE FROM remote_types WHERE remote = ?", name); err != nil {
				return err
			}
			for _, t := range chosen {
				if _, err := tx.Exec("INSERT OR IGNORE INTO remote_types (remote, type) VALUES (?, ?)", name, t); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	case "remove":
		err := st.tx(func(tx *sql.Tx) error {
			// remote_types goes with the remote (ON DELETE CASCADE).
			if _, err := tx.Exec("DELETE FROM remotes WHERE name = ?", name); err != nil {
				return err
			}
			return forgetPushes(tx, name)
		})
		if err != nil {
			return err
		}
	case "resync":
		err := st.tx(func(tx *sql.Tx) error {
			if ok, err := remoteExists(tx, name); err != nil {
				return err
			} else if !ok {
				return gone
			}
			return resetPushes(tx, name)
		})
		if err != nil {
			return err
		}
	default:
		return userError("Unknown action.")
	}
	l.stateChanged() // push to a new remote, or newly chosen types, now
	return nil
}

// resetPushes makes the next push mirror this deployment to a remote, for
// "Push everything again": every file's record for it is set to differ in
// content, priority and archive flag, so all three are sent and replace the
// remote's. Files never pushed there keep having no record, so one archived
// before it was ever pushed still stays here.
func resetPushes(x execer, name string) error {
	// No hash, no priority, no remote stamp, and the archive flag opposite
	// to the file's own.
	_, err := x.Exec(`UPDATE sync_records SET hash = '', priority = '', remote_set = '',
		archived = 1 - COALESCE((SELECT archived FROM file_state WHERE file_state.id = sync_records.id), 0)
		WHERE remote = ? AND EXISTS (SELECT 1 FROM file_state WHERE file_state.id = sync_records.id)`, name)
	return err
}

// forgetPushes drops every file's sync record for a remote, so the next
// push treats it as new.
func forgetPushes(x execer, name string) error {
	_, err := x.Exec("DELETE FROM sync_records WHERE remote = ?", name)
	return err
}
