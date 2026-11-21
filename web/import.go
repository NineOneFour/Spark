package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// First start after the move to spark.db imports the old Config/*.json and
// Projects/*.md once, then sets those folders aside as Config.imported and
// Projects.imported. Nothing is deleted.
//
// The import is guarded by the imported_at row in meta, never by the absence
// of spark.db: an interrupted import leaves an empty spark.db, and a rename
// can fail after the commit, so guarding on the file would import twice.
//
// Startup calls, in this order, before serving:
//
//	st, err := openStore(cfg.Root)
//	err = importLegacy(st, cfg.Root, cfg.Mode)

const importedAtKey = "imported_at"

// Old Config/ files the import reads. The others are named beside the code
// that used them: scanRootsFile, projectTypesFile and priorityColorsFile in
// settings.go, remotesFile in local.go and remoteSettingsFile in remote.go.
const (
	accountsFile   = "accounts.json"
	sessionsFile   = "sessions.json"
	sessionKeyFile = "session_key.json"
	lockoutsFile   = "lockouts.json"
	stateFile      = "state.json"
)

// importLegacy runs the first-start import if it has not been committed, then
// sets the old folders aside once it has. mode is "local" or "remote", which
// decides which Projects/ file names fit.
//
// An error means nothing was committed and the old files are untouched. A
// failed rename is logged and is not an error: Spark serves from spark.db and
// the next start tries again.
func importLegacy(st *store, root, mode string) error {
	if err := importOnce(st, root, mode); err != nil {
		return err
	}
	setAsideLegacy(root)
	return nil
}

// importOnce commits the import in one transaction unless the marker is
// already set.
func importOnce(st *store, root, mode string) error {
	return st.tx(func(tx *sql.Tx) error {
		// Checked inside the transaction, so a second process that waited on
		// the first one's write lock finds the marker and imports nothing.
		if hasImportMarker(tx) {
			return nil
		}
		if pathExists(filepath.Join(root, "Config")) || pathExists(filepath.Join(root, "Projects")) {
			im := &importer{tx: tx, root: root, mode: mode, accountSet: map[string]bool{}}
			if err := im.run(); err != nil {
				return fmt.Errorf("import of Config/ and Projects/: %w", err)
			}
		} else if err := insertDefaults(tx); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO meta (key, value) VALUES (?, ?)", importedAtKey, timeText(time.Now()))
		return err
	})
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func hasImportMarker(q queryRower) bool {
	var v string
	return q.QueryRow("SELECT value FROM meta WHERE key = ?", importedAtKey).Scan(&v) == nil
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// setAsideLegacy renames Config/ and Projects/ to <name>.imported, or
// <name>.imported-2, -3 and so on when that name is taken. A failure is
// logged and skipped.
func setAsideLegacy(root string) {
	for _, name := range []string{"Config", "Projects"} {
		from := filepath.Join(root, name)
		if !pathExists(from) {
			continue
		}
		to := from + ".imported"
		for n := 2; pathExists(to); n++ {
			to = from + ".imported-" + strconv.Itoa(n)
		}
		if err := os.Rename(from, to); err != nil {
			log.Printf("could not set %s aside as %s (spark.db is used anyway; the next start tries again): %v", from, filepath.Base(to), err)
			continue
		}
		log.Printf("imported %s into %s; the old folder is now %s", name, dbFile, filepath.Base(to))
	}
}

// insertDefaults writes the default types and colors a fresh install starts with.
func insertDefaults(tx *sql.Tx) error {
	if err := insertProjectTypes(tx, defaultProjectTypes); err != nil {
		return err
	}
	return insertPriorityColors(tx, defaultPriorityColors)
}

func insertProjectTypes(tx *sql.Tx, types []projectType) error {
	for i, t := range types {
		if _, err := tx.Exec("INSERT INTO project_types (name, color, position) VALUES (?, ?, ?)", t.Name, t.Color, i); err != nil {
			return err
		}
	}
	return nil
}

func insertPriorityColors(tx *sql.Tx, colors map[string]string) error {
	for p, c := range colors {
		if _, err := tx.Exec("INSERT INTO priority_colors (priority, color) VALUES (?, ?)", p, c); err != nil {
			return err
		}
	}
	return nil
}

type importer struct {
	tx         *sql.Tx
	root       string
	mode       string
	accountSet map[string]bool // usernames imported, which sessions must belong to
}

// run imports every Config file and then Projects/. A file that is missing is
// skipped (the types and colors fall back to their defaults); one that isn't
// JSON of the right shape fails the import, so nothing is half done. Entries
// inside a file that are invalid are dropped and logged, as the loaders do
// today; the originals stay in Config.imported/.
func (im *importer) run() error {
	steps := []func() error{
		im.projectTypes, im.priorityColors, im.scanRoots,
		im.accounts, im.sessions, im.sessionKey, im.lockouts,
		im.remotes, im.remoteSettings, im.autospark,
		im.state, im.projects,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (im *importer) drop(file, what string, why any) {
	log.Printf("import: %s: dropped %s: %v", file, what, why)
}

func (im *importer) setMeta(key, value string) error {
	_, err := im.tx.Exec("INSERT INTO meta (key, value) VALUES (?, ?)", key, value)
	return err
}

// read returns a Config file, or ok=false if there is none.
func (im *importer) read(file string) (data []byte, ok bool, err error) {
	data, err = os.ReadFile(filepath.Join(im.root, "Config", file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// list reads a Config file holding a JSON array, one raw entry per element.
func (im *importer) list(file string) ([]json.RawMessage, bool, error) {
	data, ok, err := im.read(file)
	if !ok || err != nil {
		return nil, false, err
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, false, fmt.Errorf("Config/%s: %w", file, err)
	}
	return entries, true, nil
}

// object reads a Config file holding a JSON object, one raw value per key.
func (im *importer) object(file string) (map[string]json.RawMessage, bool, error) {
	data, ok, err := im.read(file)
	if !ok || err != nil {
		return nil, false, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, false, fmt.Errorf("Config/%s: %w", file, err)
	}
	return obj, true, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (im *importer) projectTypes() error {
	entries, ok, err := im.list(projectTypesFile)
	if err != nil {
		return err
	}
	if !ok {
		return insertProjectTypes(im.tx, defaultProjectTypes)
	}
	var types []projectType
	seen := map[string]bool{}
	for _, raw := range entries {
		var t projectType
		switch err := json.Unmarshal(raw, &t); {
		case err != nil:
			im.drop(projectTypesFile, string(raw), err)
		case !typeNameRe.MatchString(t.Name) || !colorRe.MatchString(t.Color):
			im.drop(projectTypesFile, fmt.Sprintf("%q %q", t.Name, t.Color), "invalid name or color")
		case seen[t.Name]:
			im.drop(projectTypesFile, fmt.Sprintf("%q", t.Name), "duplicate name")
		default:
			seen[t.Name] = true
			types = append(types, t)
		}
	}
	return insertProjectTypes(im.tx, types)
}

// priorityColors keeps a valid color for each priority 1-5 and fills any
// other with its default, which is what loadPriorityColors does on every read.
func (im *importer) priorityColors() error {
	obj, ok, err := im.object(priorityColorsFile)
	if err != nil {
		return err
	}
	if !ok {
		return insertPriorityColors(im.tx, defaultPriorityColors)
	}
	colors := map[string]string{}
	for _, p := range sortedKeys(obj) {
		_, known := defaultPriorityColors[p]
		var c string
		switch err := json.Unmarshal(obj[p], &c); {
		case !known:
			im.drop(priorityColorsFile, strconv.Quote(p), "not a priority from 1 to 5")
		case err != nil || !colorRe.MatchString(c):
			im.drop(priorityColorsFile, p+": "+string(obj[p]), "invalid color")
		default:
			colors[p] = c
		}
	}
	for p, def := range defaultPriorityColors {
		if _, ok := colors[p]; !ok {
			colors[p] = def
		}
	}
	return insertPriorityColors(im.tx, colors)
}

func (im *importer) scanRoots() error {
	entries, _, err := im.list(scanRootsFile)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	pos := 0
	for _, raw := range entries {
		var p string
		switch err := json.Unmarshal(raw, &p); {
		case err != nil:
			im.drop(scanRootsFile, string(raw), err)
		case !strings.HasPrefix(p, "/") && p != "~" && !strings.HasPrefix(p, "~/"):
			im.drop(scanRootsFile, strconv.Quote(p), "must start with / or ~/")
		case seen[p]:
			im.drop(scanRootsFile, strconv.Quote(p), "duplicate")
		default:
			seen[p] = true
			if _, err := im.tx.Exec("INSERT INTO scan_roots (path, position) VALUES (?, ?)", p, pos); err != nil {
				return err
			}
			pos++
		}
	}
	return nil
}

func (im *importer) accounts() error {
	obj, ok, err := im.object(accountsFile)
	if err != nil || !ok {
		return err
	}
	// Local usernames are not held to usernameRe (SPARK_USERNAME is free
	// text there), so an account is valid when it has a name and a hash.
	var accts, invites []json.RawMessage
	if raw := obj["accounts"]; raw != nil {
		if err := json.Unmarshal(raw, &accts); err != nil {
			return fmt.Errorf("Config/%s: accounts: %w", accountsFile, err)
		}
	}
	if raw := obj["invites"]; raw != nil {
		if err := json.Unmarshal(raw, &invites); err != nil {
			return fmt.Errorf("Config/%s: invites: %w", accountsFile, err)
		}
	}

	seenKeys := map[string]bool{}
	for _, raw := range accts {
		var a struct {
			Username string            `json:"username"`
			Password string            `json:"password"`
			Admin    bool              `json:"admin"`
			Keys     []json.RawMessage `json:"keys"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			im.drop(accountsFile, "an account", err)
			continue
		}
		if a.Username == "" || a.Password == "" {
			im.drop(accountsFile, fmt.Sprintf("account %q", a.Username), "no username or no password hash")
			continue
		}
		if im.accountSet[a.Username] {
			im.drop(accountsFile, fmt.Sprintf("account %q", a.Username), "duplicate username")
			continue
		}
		im.accountSet[a.Username] = true
		if _, err := im.tx.Exec("INSERT INTO accounts (username, password, admin) VALUES (?, ?, ?)", a.Username, a.Password, a.Admin); err != nil {
			return err
		}
		for _, kraw := range a.Keys {
			var k apiKey
			switch err := json.Unmarshal(kraw, &k); {
			case err != nil:
				im.drop(accountsFile, fmt.Sprintf("an API key of %q", a.Username), err)
				continue
			case k.Hash == "" || seenKeys[k.Hash]:
				im.drop(accountsFile, fmt.Sprintf("API key %q of %q", k.Name, a.Username), "no hash or a duplicate hash")
				continue
			}
			seenKeys[k.Hash] = true
			var lastUsed any
			if k.LastUsed != nil {
				lastUsed = timeText(*k.LastUsed)
			}
			if _, err := im.tx.Exec("INSERT INTO api_keys (username, name, hash, created, last_used) VALUES (?, ?, ?, ?, ?)",
				a.Username, k.Name, k.Hash, timeText(k.Created), lastUsed); err != nil {
				return err
			}
		}
	}

	seenInvites := map[string]bool{}
	for _, raw := range invites {
		var inv invite
		switch err := json.Unmarshal(raw, &inv); {
		case err != nil:
			im.drop(accountsFile, "an invite", err)
		case inv.Username == "" || inv.Hash == "":
			im.drop(accountsFile, fmt.Sprintf("invite %q", inv.Username), "no username or no hash")
		case seenInvites[inv.Username]:
			im.drop(accountsFile, fmt.Sprintf("invite %q", inv.Username), "duplicate username")
		default:
			seenInvites[inv.Username] = true
			if _, err := im.tx.Exec("INSERT INTO invites (username, hash, expires) VALUES (?, ?, ?)", inv.Username, inv.Hash, timeText(inv.Expires)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (im *importer) sessions() error {
	obj, ok, err := im.object(sessionsFile)
	if err != nil || !ok {
		return err
	}
	raw := obj["sessions"]
	if raw == nil {
		return nil
	}
	var byHash map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byHash); err != nil {
		return fmt.Errorf("Config/%s: sessions: %w", sessionsFile, err)
	}
	for _, h := range sortedKeys(byHash) {
		var s session
		switch err := json.Unmarshal(byHash[h], &s); {
		case err != nil:
			im.drop(sessionsFile, "a session", err)
		case h == "" || !im.accountSet[s.Username]:
			im.drop(sessionsFile, "a session", fmt.Sprintf("no account %q", s.Username))
		default:
			if _, err := im.tx.Exec("INSERT INTO sessions (hash, username, created, last_seen) VALUES (?, ?, ?, ?)",
				h, s.Username, timeText(s.Created), timeText(s.LastSeen)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (im *importer) sessionKey() error {
	obj, ok, err := im.object(sessionKeyFile)
	if err != nil || !ok {
		return err
	}
	var key string
	if err := json.Unmarshal(obj["key"], &key); err != nil {
		im.drop(sessionKeyFile, "the key", err)
		return nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(key); err != nil || len(b) == 0 {
		im.drop(sessionKeyFile, "the key", "not base64url text")
		return nil
	}
	return im.setMeta("session_key", key)
}

func (im *importer) lockouts() error {
	obj, ok, err := im.object(lockoutsFile)
	if err != nil || !ok {
		return err
	}
	for _, g := range []struct{ field, kind string }{{"accounts", "account"}, {"ips", "ip"}} {
		raw := obj[g.field]
		if raw == nil {
			continue
		}
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return fmt.Errorf("Config/%s: %s: %w", lockoutsFile, g.field, err)
		}
		for _, key := range sortedKeys(entries) {
			var e lockEntry
			switch err := json.Unmarshal(entries[key], &e); {
			case err != nil:
				im.drop(lockoutsFile, g.kind+" "+strconv.Quote(key), err)
			case key == "" || e.Failures < 0:
				im.drop(lockoutsFile, g.kind+" "+strconv.Quote(key), "no key or negative failures")
			default:
				if _, err := im.tx.Exec("INSERT INTO lockouts (kind, key, failures, until, locked) VALUES (?, ?, ?, ?, ?)",
					g.kind, key, e.Failures, timeText(e.Until), e.Locked); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (im *importer) remotes() error {
	entries, _, err := im.list(remotesFile)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	pos := 0
	for _, raw := range entries {
		var rc remoteConfig
		if err := json.Unmarshal(raw, &rc); err != nil {
			im.drop(remotesFile, "a remote", err)
			continue
		}
		u, uerr := url.Parse(rc.URL)
		switch {
		case !typeNameRe.MatchString(rc.Name):
			im.drop(remotesFile, fmt.Sprintf("remote %q", rc.Name), "invalid name")
			continue
		case uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			im.drop(remotesFile, fmt.Sprintf("remote %q", rc.Name), "URL is not http(s) with a host")
			continue
		case seen[rc.Name]:
			im.drop(remotesFile, fmt.Sprintf("remote %q", rc.Name), "duplicate name")
			continue
		}
		seen[rc.Name] = true
		if _, err := im.tx.Exec("INSERT INTO remotes (name, url, key, position) VALUES (?, ?, ?, ?)", rc.Name, rc.URL, rc.Key, pos); err != nil {
			return err
		}
		pos++
		seenTypes := map[string]bool{}
		for _, t := range rc.Types {
			if !typeNameRe.MatchString(t) || seenTypes[t] {
				im.drop(remotesFile, fmt.Sprintf("type %q of remote %q", t, rc.Name), "invalid or duplicate")
				continue
			}
			seenTypes[t] = true
			if _, err := im.tx.Exec("INSERT INTO remote_types (remote, type) VALUES (?, ?)", rc.Name, t); err != nil {
				return err
			}
		}
	}
	return nil
}

func (im *importer) remoteSettings() error {
	data, ok, err := im.read(remoteSettingsFile)
	if err != nil || !ok {
		return err
	}
	var rs remoteSettings
	if err := json.Unmarshal(data, &rs); err != nil {
		return fmt.Errorf("Config/%s: %w", remoteSettingsFile, err)
	}
	if err := im.setMeta("accept_all_types", strconv.FormatBool(rs.AcceptAllTypes)); err != nil {
		return err
	}
	switch {
	case rs.MaxProjects == nil:
	case *rs.MaxProjects < 0:
		im.drop(remoteSettingsFile, "max_projects_per_account", "negative")
	default:
		return im.setMeta("max_projects_per_account", strconv.Itoa(*rs.MaxProjects))
	}
	return nil
}

// autospark carries over autospark.json, which only autospark.py read.
func (im *importer) autospark() error {
	obj, ok, err := im.object("autospark.json")
	if err != nil || !ok || obj["every_git_repo"] == nil {
		return err
	}
	var every bool
	if err := json.Unmarshal(obj["every_git_repo"], &every); err != nil {
		im.drop("autospark.json", "every_git_repo", err)
		return nil
	}
	return im.setMeta("every_git_repo", strconv.FormatBool(every))
}

func (im *importer) state() error {
	obj, ok, err := im.object(stateFile)
	if err != nil || !ok {
		return err
	}
	for _, id := range sortedKeys(obj) {
		var e struct {
			Priority    string                     `json:"priority"`
			PrioritySet time.Time                  `json:"priority_set"`
			Archived    bool                       `json:"archived"`
			ArchiveAt   *time.Time                 `json:"archive_at"`
			Sync        map[string]json.RawMessage `json:"sync"`
		}
		err := json.Unmarshal(obj[id], &e)
		if err == nil && (id == "" || priorityNames[e.Priority] == "") {
			err = fmt.Errorf("priority %q is not 1 to 5", e.Priority)
		}
		if err != nil {
			im.drop(stateFile, fmt.Sprintf("entry %q", id), err)
			continue
		}
		var archiveAt any
		if e.ArchiveAt != nil {
			archiveAt = timeText(*e.ArchiveAt)
		}
		if _, err := im.tx.Exec("INSERT INTO file_state (id, priority, priority_set, archived, archive_at) VALUES (?, ?, ?, ?, ?)",
			id, e.Priority, timeText(e.PrioritySet), e.Archived, archiveAt); err != nil {
			return err
		}
		for _, remote := range sortedKeys(e.Sync) {
			var rec syncRecord
			err := json.Unmarshal(e.Sync[remote], &rec)
			if err == nil && remote == "" {
				err = errors.New("no remote name")
			}
			if err != nil {
				im.drop(stateFile, fmt.Sprintf("sync record of %q for %q", id, remote), err)
				continue
			}
			if _, err := im.tx.Exec("INSERT INTO sync_records (id, remote, hash, priority, archived, remote_set) VALUES (?, ?, ?, ?, ?, ?)",
				id, remote, rec.Hash, rec.Priority, rec.Archived, timeText(rec.RemoteSet)); err != nil {
				return err
			}
		}
	}
	return nil
}

// projects stores each Projects/*.md whose name fits the mode, as raw bytes.
// It doesn't validate the content or its size: like today's loader, the
// reader hides what it can't use.
func (im *importer) projects() error {
	dir := filepath.Join(im.root, "Projects")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".md") {
			continue
		}
		id := strings.TrimSuffix(name, ".md")
		owner, ok := legacyOwner(im.mode, id)
		if !ok {
			im.drop("Projects/"+name, "the file", "name does not match this mode's naming scheme")
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			im.drop("Projects/"+name, "the file", err)
			continue
		}
		received := time.Now()
		if info, err := e.Info(); err == nil {
			received = info.ModTime()
		}
		if _, err := im.tx.Exec("INSERT INTO snapshots (id, owner, content, last_updated, received_at) VALUES (?, ?, ?, ?, ?)",
			id, owner, raw, snapshotUpdated(raw), timeText(received)); err != nil {
			return err
		}
	}
	return nil
}

// legacyOwner applies the mode's file name scheme (localMode.fileKey and
// remoteMode.fileKey): local takes any name and has no owner; remote needs
// username__project__type.
func legacyOwner(mode, id string) (owner string, ok bool) {
	if mode != "remote" {
		return "", true
	}
	m := remoteFileRe.FindStringSubmatch(id)
	if m == nil {
		return "", false
	}
	return m[1], true
}
