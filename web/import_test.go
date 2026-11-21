package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A snapshot in today's format, as the collector copied it.
func snapshotText(project, typ, updated string) string {
	return "---\nproject: " + project + "\ndescription: A test project.\nlast_updated: " + updated + "\nproject_type: " + typ + "\n---\n\n# Overview\n\nHello.\n"
}

func writeLegacyFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The shapes of the old Config files the fixtures write, which the import
// reads.
type (
	// fileState is one entry of the old state.json, keyed by file id.
	fileState struct {
		Priority    string                 `json:"priority"`
		PrioritySet time.Time              `json:"priority_set"`
		Archived    bool                   `json:"archived"`
		ArchiveAt   *time.Time             `json:"archive_at,omitempty"`
		Sync        map[string]*syncRecord `json:"sync,omitempty"`
	}
	sessionsData struct {
		Sessions map[string]*session `json:"sessions"` // by tokenHash of the id
	}
	lockoutsData struct {
		Accounts map[string]*lockEntry `json:"accounts,omitempty"`
		IPs      map[string]*lockEntry `json:"ips,omitempty"`
	}
)

func writeLegacyJSON(t *testing.T, root, name string, v any) {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeLegacyFile(t, root, filepath.Join("Config", name), append(data, '\n'))
}

// captureLog collects log output for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func queryStrings(t *testing.T, st *store, query string, args ...any) []string {
	t.Helper()
	rows, err := st.db.Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			parts[i] = v.String
			if !v.Valid {
				parts[i] = "NULL"
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	return out
}

func sameStrings(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got  %q\n want %q", what, got, want)
	}
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

const (
	t0 = "2026-03-01T10:00:00Z"
	t1 = "2026-03-02T11:30:00Z"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// localFixture builds a local SparkRoot as the app lays it out today, with a
// few invalid entries mixed in. It returns the bytes of the one snapshot.
func localFixture(t *testing.T, root string) (snapshot []byte) {
	t.Helper()
	writeLegacyJSON(t, root, projectTypesFile, []any{
		projectType{"key-project", "#7c3aed"},
		projectType{"side-project", "#64748b"},
		projectType{"Bad Name", "#111111"},
		projectType{"experiment", "red"},
		projectType{"key-project", "#222222"},
	})
	writeLegacyJSON(t, root, priorityColorsFile, map[string]string{"1": "#101010", "2": "pink", "9": "#999999"})
	writeLegacyJSON(t, root, scanRootsFile, []string{"/home/a/code", "~/work", "relative/path", "/home/a/code"})
	writeLegacyJSON(t, root, "autospark.json", map[string]any{"every_git_repo": false})
	writeLegacyJSON(t, root, sessionKeyFile, map[string]string{"key": "AAECAwQFBgcICQoLDA0ODw"})

	snapshot = []byte(snapshotText("Alpha", "key-project", t0))
	writeLegacyFile(t, root, "Projects/alpha__keyProject.md", snapshot)
	writeLegacyFile(t, root, "Projects/broken__keyProject.md", []byte("no front matter here\r\n"))
	writeLegacyFile(t, root, "Projects/.hidden__keyProject.md", snapshot)
	writeLegacyFile(t, root, "Projects/notes.txt", []byte("not a snapshot"))
	if err := os.MkdirAll(filepath.Join(root, "Projects", "sub.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	archiveAt := mustTime(t, t1)
	writeLegacyJSON(t, root, stateFile, map[string]*fileState{
		"alpha__keyProject": {
			Priority: "2", PrioritySet: mustTime(t, t0), Archived: true, ArchiveAt: &archiveAt,
			Sync: map[string]*syncRecord{
				"work": {Hash: sha(snapshot), Priority: "2", Archived: true, RemoteSet: mustTime(t, t1)},
				"home": {Archived: false}, // as resetPushes leaves it
			},
		},
		"broken__keyProject": {Priority: "5", PrioritySet: mustTime(t, t0)},
		"odd__keyProject":    {Priority: "7", PrioritySet: mustTime(t, t0)},
	})
	writeLegacyJSON(t, root, remotesFile, []remoteConfig{
		{Name: "work", URL: "https://spark.example.com", Key: "spk_secret", Types: []string{"key-project", "side-project", "key-project", "Bad"}},
		{Name: "bad-url", URL: "ftp://nope", Key: "k"},
		{Name: "Bad Name", URL: "https://x.example.com", Key: "k"},
		{Name: "work", URL: "https://dup.example.com", Key: "k"},
	})

	lastUsed := mustTime(t, t1)
	writeLegacyJSON(t, root, accountsFile, accountsData{
		Accounts: []*account{
			{Username: "Terry", Password: "$2a$10$hash", Admin: true, Keys: []apiKey{
				{Name: "laptop", Hash: "aaaa", Created: mustTime(t, t0), LastUsed: &lastUsed},
				{Name: "no-hash", Hash: "", Created: mustTime(t, t0)},
				{Name: "clash", Hash: "aaaa", Created: mustTime(t, t0)},
			}},
			{Username: "terry", Password: "", Admin: false}, // no hash
			{Username: "Terry", Password: "$2a$10$other"},   // duplicate
		},
		Invites: []*invite{
			{Username: "sam", Hash: "bbbb", Expires: mustTime(t, t1)},
			{Username: "", Hash: "cccc", Expires: mustTime(t, t1)},
		},
	})
	writeLegacyJSON(t, root, sessionsFile, sessionsData{Sessions: map[string]*session{
		"h1": {Username: "Terry", Created: mustTime(t, t0), LastSeen: mustTime(t, t1)},
		"h2": {Username: "ghost", Created: mustTime(t, t0), LastSeen: mustTime(t, t1)},
	}})
	writeLegacyJSON(t, root, lockoutsFile, lockoutsData{
		Accounts: map[string]*lockEntry{"Terry": {Failures: 3, Until: mustTime(t, t1)}},
		IPs:      map[string]*lockEntry{"203.0.113.9": {Failures: 11, Until: mustTime(t, t1), Locked: true}, "": {Failures: 1}},
	})
	return snapshot
}

func TestImportLocal(t *testing.T) {
	root := t.TempDir()
	snapshot := localFixture(t, root)
	logs := captureLog(t)
	st := openTestStore(t, root)

	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}

	sameStrings(t, "project_types", queryStrings(t, st, "SELECT name, color, position FROM project_types ORDER BY position"),
		"key-project|#7c3aed|0", "side-project|#64748b|1")
	sameStrings(t, "priority_colors", queryStrings(t, st, "SELECT priority, color FROM priority_colors ORDER BY priority"),
		"1|#101010", "2|"+defaultPriorityColors["2"], "3|"+defaultPriorityColors["3"], "4|"+defaultPriorityColors["4"], "5|"+defaultPriorityColors["5"])
	sameStrings(t, "scan_roots", queryStrings(t, st, "SELECT path, position FROM scan_roots ORDER BY position"),
		"/home/a/code|0", "~/work|1")
	sameStrings(t, "meta", queryStrings(t, st, "SELECT key, value FROM meta WHERE key != 'imported_at' ORDER BY key"),
		"every_git_repo|false", "session_key|AAECAwQFBgcICQoLDA0ODw")

	// Raw bytes, last_updated from the front matter, '' when it doesn't parse.
	var content []byte
	if err := st.db.QueryRow("SELECT content FROM snapshots WHERE id = 'alpha__keyProject'").Scan(&content); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, snapshot) {
		t.Error("snapshot content is not the file's bytes")
	}
	sameStrings(t, "snapshots", queryStrings(t, st, "SELECT id, owner, last_updated FROM snapshots ORDER BY id"),
		"alpha__keyProject||"+t0, "broken__keyProject||")

	sameStrings(t, "file_state", queryStrings(t, st, "SELECT id, priority, priority_set, archived, archive_at FROM file_state ORDER BY id"),
		"alpha__keyProject|2|"+t0+"|1|"+t1, "broken__keyProject|5|"+t0+"|0|NULL")
	sameStrings(t, "sync_records", queryStrings(t, st, "SELECT id, remote, hash, priority, archived, remote_set FROM sync_records ORDER BY remote"),
		"alpha__keyProject|home|||0|0001-01-01T00:00:00Z",
		"alpha__keyProject|work|"+sha(snapshot)+"|2|1|"+t1)
	sameStrings(t, "paths", queryStrings(t, st, "SELECT path FROM paths"))

	sameStrings(t, "remotes", queryStrings(t, st, "SELECT name, url, key, position FROM remotes"),
		"work|https://spark.example.com|spk_secret|0")
	sameStrings(t, "remote_types", queryStrings(t, st, "SELECT remote, type FROM remote_types ORDER BY type"),
		"work|key-project", "work|side-project")

	sameStrings(t, "accounts", queryStrings(t, st, "SELECT username, password, admin FROM accounts"), "Terry|$2a$10$hash|1")
	sameStrings(t, "api_keys", queryStrings(t, st, "SELECT username, name, hash, created, last_used FROM api_keys"),
		"Terry|laptop|aaaa|"+t0+"|"+t1)
	sameStrings(t, "invites", queryStrings(t, st, "SELECT username, hash, expires FROM invites"), "sam|bbbb|"+t1)
	sameStrings(t, "sessions", queryStrings(t, st, "SELECT hash, username, created, last_seen FROM sessions"), "h1|Terry|"+t0+"|"+t1)
	sameStrings(t, "lockouts", queryStrings(t, st, "SELECT kind, key, failures, until, locked FROM lockouts ORDER BY kind"),
		"account|Terry|3|"+t1+"|0", "ip|203.0.113.9|11|"+t1+"|1")

	// Each dropped entry is named in the log; the valid ones are not.
	out := logs.String()
	for _, want := range []string{
		`project_types.json: dropped "Bad Name" "#111111"`,
		`project_types.json: dropped "experiment" "red"`,
		`project_types.json: dropped "key-project": duplicate name`,
		`priority_colors.json: dropped 2: "pink"`,
		`priority_colors.json: dropped "9"`,
		`scan_roots.json: dropped "relative/path"`,
		`scan_roots.json: dropped "/home/a/code": duplicate`,
		`state.json: dropped entry "odd__keyProject"`,
		`remotes.json: dropped remote "bad-url"`,
		`remotes.json: dropped remote "Bad Name"`,
		`remotes.json: dropped remote "work": duplicate name`,
		`remotes.json: dropped type "Bad" of remote "work"`,
		`accounts.json: dropped account "terry"`,
		`accounts.json: dropped account "Terry": duplicate username`,
		`accounts.json: dropped API key "no-hash"`,
		`accounts.json: dropped API key "clash"`,
		`accounts.json: dropped invite ""`,
		`sessions.json: dropped a session: no account "ghost"`,
		`lockouts.json: dropped ip ""`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q", want)
		}
	}
	if strings.Contains(out, "dropped account \"Terry\"\n") {
		t.Error("the valid account was reported dropped")
	}
	if strings.Contains(out, ".hidden") || strings.Contains(out, "sub.md") || strings.Contains(out, "notes.txt") {
		t.Error("a hidden file, folder or non-.md file was reported")
	}

	// Marker and set-aside.
	if !hasImportMarker(st.db) {
		t.Error("no import marker")
	}
	for _, name := range []string{"Config", "Projects"} {
		if pathExists(filepath.Join(root, name)) {
			t.Errorf("%s/ is still in place", name)
		}
		if !pathExists(filepath.Join(root, name+".imported")) {
			t.Errorf("%s.imported/ is missing", name)
		}
	}
	// Nothing was deleted: the invalid entries are still in the originals.
	if _, err := os.Stat(filepath.Join(root, "Projects.imported", "notes.txt")); err != nil {
		t.Error(err)
	}
}

func TestImportRemote(t *testing.T) {
	root := t.TempDir()
	logs := captureLog(t)
	writeLegacyJSON(t, root, projectTypesFile, defaultProjectTypes)
	writeLegacyJSON(t, root, priorityColorsFile, defaultPriorityColors)
	limit := 25
	writeLegacyJSON(t, root, remoteSettingsFile, remoteSettings{AcceptAllTypes: true, MaxProjects: &limit})
	writeLegacyJSON(t, root, accountsFile, accountsData{Accounts: []*account{
		{Username: "admin", Password: "h1", Admin: true},
		{Username: "sam", Password: "h2", Keys: []apiKey{{Name: "laptop", Hash: "k1", Created: mustTime(t, t0)}}},
	}})
	// A remote has no scan_roots.json, no remotes.json and no autospark.json.

	a := []byte(snapshotText("Alpha", "key-project", t0))
	b := []byte(snapshotText("Résumé", "side-project", t1))
	writeLegacyFile(t, root, "Projects/sam__alpha__keyProject.md", a)
	writeLegacyFile(t, root, "Projects/admin__r\u00e9sum\u00e9__sideProject.md", b)
	writeLegacyFile(t, root, "Projects/alpha__keyProject.md", a)        // a local name: no owner
	writeLegacyFile(t, root, "Projects/Sam__alpha__keyProject.md", a)   // not a username
	writeLegacyFile(t, root, "Projects/sam__alpha__key__project.md", a) // too many parts
	writeLegacyJSON(t, root, stateFile, map[string]*fileState{
		"sam__alpha__keyProject": {Priority: "1", PrioritySet: mustTime(t, t1)},
	})

	st := openTestStore(t, root)
	if err := importLegacy(st, root, "remote"); err != nil {
		t.Fatal(err)
	}

	sameStrings(t, "snapshots", queryStrings(t, st, "SELECT id, owner, last_updated FROM snapshots ORDER BY id"),
		"admin__r\u00e9sum\u00e9__sideProject|admin|"+t1, "sam__alpha__keyProject|sam|"+t0)
	sameStrings(t, "meta", queryStrings(t, st, "SELECT key, value FROM meta WHERE key != 'imported_at' ORDER BY key"),
		"accept_all_types|true", "max_projects_per_account|25")
	sameStrings(t, "accounts", queryStrings(t, st, "SELECT username, admin FROM accounts ORDER BY username"), "admin|1", "sam|0")
	sameStrings(t, "api_keys", queryStrings(t, st, "SELECT username, hash FROM api_keys"), "sam|k1")
	sameStrings(t, "file_state", queryStrings(t, st, "SELECT id, priority FROM file_state"), "sam__alpha__keyProject|1")
	sameStrings(t, "scan_roots", queryStrings(t, st, "SELECT path FROM scan_roots"))
	sameStrings(t, "remotes", queryStrings(t, st, "SELECT name FROM remotes"))

	out := logs.String()
	for _, name := range []string{"alpha__keyProject.md", "Sam__alpha__keyProject.md", "sam__alpha__key__project.md"} {
		if !strings.Contains(out, "Projects/"+name+": dropped the file: name does not match this mode's naming scheme") {
			t.Errorf("log lacks the dropped file %s", name)
		}
	}
}

func TestImportFreshInstall(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)
	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "project_types", queryStrings(t, st, "SELECT name, color FROM project_types ORDER BY position"),
		"key-project|#7c3aed", "side-project|#64748b", "experiment|#db2777", "just-for-fun|#b8a67e")
	if n := scanInt(t, st, "SELECT COUNT(*) FROM priority_colors"); n != 5 {
		t.Errorf("%d priority colors", n)
	}
	if !hasImportMarker(st.db) {
		t.Error("no import marker on a fresh install")
	}
	for _, name := range []string{"Config", "Projects", "Config.imported", "Projects.imported"} {
		if pathExists(filepath.Join(root, name)) {
			t.Errorf("a fresh install made %s", name)
		}
	}
}

// An old SparkRoot with only empty Config/ and Projects/ folders: defaults.
func TestImportEmptyFolders(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "Config"), 0o755)
	os.MkdirAll(filepath.Join(root, "Projects"), 0o755)
	st := openTestStore(t, root)
	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	if n := scanInt(t, st, "SELECT COUNT(*) FROM project_types"); n != 4 {
		t.Errorf("%d project types, want the 4 defaults", n)
	}
	if n := scanInt(t, st, "SELECT COUNT(*) FROM priority_colors"); n != 5 {
		t.Errorf("%d priority colors", n)
	}
	if !pathExists(filepath.Join(root, "Config.imported")) || !pathExists(filepath.Join(root, "Projects.imported")) {
		t.Error("the empty folders were not set aside")
	}
}

// Sync decides what to push by the SHA-256 of the file's bytes, so the stored
// bytes must hash to what state.json recorded: no push storm after upgrading.
func TestImportKeepsSyncHashes(t *testing.T) {
	root := t.TempDir()
	// CRLF and a missing final newline: nothing may be normalized.
	original := []byte("---\r\nproject: Alpha\r\ndescription: d\r\nlast_updated: " + t0 + "\r\nproject_type: key-project\r\n---\r\n\r\n# Overview\r\n\r\nno newline")
	writeLegacyFile(t, root, "Projects/alpha__keyProject.md", original)
	writeLegacyJSON(t, root, stateFile, map[string]*fileState{
		"alpha__keyProject": {Priority: "3", PrioritySet: mustTime(t, t0), Sync: map[string]*syncRecord{"work": {Hash: sha(original), Priority: "3"}}},
	})
	st := openTestStore(t, root)
	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	var content []byte
	var recorded string
	if err := st.db.QueryRow("SELECT content FROM snapshots WHERE id = 'alpha__keyProject'").Scan(&content); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow("SELECT hash FROM sync_records WHERE id = 'alpha__keyProject' AND remote = 'work'").Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if got := sha(content); got != sha(original) || got != recorded {
		t.Errorf("sha256 of stored content = %s, file = %s, recorded = %s", got, sha(original), recorded)
	}
	if snapshotUpdatedFrom(t, st) != t0 {
		t.Error("last_updated not read from CRLF front matter")
	}
}

func snapshotUpdatedFrom(t *testing.T, st *store) string {
	t.Helper()
	var s string
	if err := st.db.QueryRow("SELECT last_updated FROM snapshots").Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// Crash mid-import: the rollback leaves no marker and no rows, the old files
// stay where they are, and the next start imports again.
func TestImportRollsBackWholeImport(t *testing.T) {
	root := t.TempDir()
	localFixture(t, root)
	// state.json is read after the types, accounts and remotes were inserted.
	writeLegacyFile(t, root, "Config/state.json", []byte("{not json"))
	st := openTestStore(t, root)

	if err := importLegacy(st, root, "local"); err == nil {
		t.Fatal("a Config file that is not JSON was imported")
	}
	if hasImportMarker(st.db) {
		t.Error("marker set after a failed import")
	}
	for _, table := range []string{"project_types", "accounts", "remotes", "snapshots", "meta"} {
		if n := scanInt(t, st, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("%s has %d rows after a rollback", table, n)
		}
	}
	if !pathExists(filepath.Join(root, "Config")) || !pathExists(filepath.Join(root, "Projects")) {
		t.Fatal("the old folders were touched by a failed import")
	}

	writeLegacyJSON(t, root, stateFile, map[string]*fileState{})
	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	if !hasImportMarker(st.db) || scanInt(t, st, "SELECT COUNT(*) FROM snapshots") != 2 {
		t.Error("the retry did not import")
	}
}

// A leftover empty spark.db (an interrupted first start) has no marker, so the
// import runs into it. The marker, not the file, is the guard.
func TestImportIntoLeftoverEmptyDatabase(t *testing.T) {
	for _, name := range []string{"zero-byte file", "migrated but empty"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			localFixture(t, root)
			if name == "zero-byte file" {
				if err := os.WriteFile(filepath.Join(root, dbFile), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				empty, err := openStore(root) // crashed after migrating, before importing
				if err != nil {
					t.Fatal(err)
				}
				empty.close()
			}
			st := openTestStore(t, root)
			if err := importLegacy(st, root, "local"); err != nil {
				t.Fatal(err)
			}
			if n := scanInt(t, st, "SELECT COUNT(*) FROM snapshots"); n != 2 {
				t.Errorf("%d snapshots imported, want 2", n)
			}
		})
	}
}

// Crash after the commit, before the rename: the next start renames and does
// not import a second time over newer data.
func TestImportMarkerPreventsSecondImport(t *testing.T) {
	root := t.TempDir()
	localFixture(t, root)
	st := openTestStore(t, root)

	if err := importOnce(st, root, "local"); err != nil { // commit, then "crash"
		t.Fatal(err)
	}
	if !pathExists(filepath.Join(root, "Config")) {
		t.Fatal("importOnce renamed")
	}
	// Newer data arrives before the next start.
	if _, err := st.db.Exec("DELETE FROM snapshots WHERE id = 'broken__keyProject'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE file_state SET priority = '1' WHERE id = 'alpha__keyProject'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE snapshots SET content = x'6e6577' WHERE id = 'alpha__keyProject'"); err != nil {
		t.Fatal(err)
	}

	// The next start, with Config/ and Projects/ still there.
	st.close()
	st = openTestStore(t, root)
	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "snapshots", queryStrings(t, st, "SELECT id, hex(content) FROM snapshots"), "alpha__keyProject|6E6577")
	sameStrings(t, "priority", queryStrings(t, st, "SELECT priority FROM file_state WHERE id = 'alpha__keyProject'"), "1")
	for _, name := range []string{"Config", "Projects"} {
		if pathExists(filepath.Join(root, name)) || !pathExists(filepath.Join(root, name+".imported")) {
			t.Errorf("%s was not set aside on the next start", name)
		}
	}
}

// With the marker set, a Config/ that appears later (a restored backup, an old
// version run by mistake) is set aside, never imported.
func TestImportNeverImportsAfterMarker(t *testing.T) {
	root := t.TempDir()
	st := openTestStore(t, root)
	if err := importLegacy(st, root, "local"); err != nil { // fresh install
		t.Fatal(err)
	}
	writeLegacyFile(t, root, "Projects/alpha__keyProject.md", []byte(snapshotText("Alpha", "key-project", t0)))
	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	if n := scanInt(t, st, "SELECT COUNT(*) FROM snapshots"); n != 0 {
		t.Errorf("%d snapshots imported after the marker was set", n)
	}
	if !pathExists(filepath.Join(root, "Projects.imported", "alpha__keyProject.md")) {
		t.Error("the late Projects/ was not set aside")
	}
}

func TestSetAsideSuffixes(t *testing.T) {
	root := t.TempDir()
	logs := captureLog(t)
	st := openTestStore(t, root)
	for _, name := range []string{"Config", "Projects"} {
		os.MkdirAll(filepath.Join(root, name), 0o755)
		os.MkdirAll(filepath.Join(root, name+".imported"), 0o755)
	}
	os.MkdirAll(filepath.Join(root, "Projects.imported-2"), 0o755)
	writeLegacyFile(t, root, "Config/marker.txt", []byte("third"))
	writeLegacyFile(t, root, "Projects/marker.txt", []byte("third"))

	if err := importLegacy(st, root, "local"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"Config": "Config.imported-2", "Projects": "Projects.imported-3"} {
		if pathExists(filepath.Join(root, name)) {
			t.Errorf("%s still in place", name)
		}
		if _, err := os.Stat(filepath.Join(root, want, "marker.txt")); err != nil {
			t.Errorf("%s: %v", want, err)
		}
	}
	if !strings.Contains(logs.String(), "Config.imported-2") {
		t.Error("the set-aside was not logged")
	}
}

// A rename that fails is logged and not fatal; Spark serves from spark.db and
// the next start renames.
func TestRenameFailureIsNotFatalAndRetries(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can rename inside a read-only directory")
	}
	// The database sits elsewhere, so only the rename sees the read-only
	// directory.
	dbRoot, legacyRoot := t.TempDir(), t.TempDir()
	localFixture(t, legacyRoot)
	logs := captureLog(t)
	st := openTestStore(t, dbRoot)

	if err := os.Chmod(legacyRoot, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(legacyRoot, 0o755)

	if err := importLegacy(st, legacyRoot, "local"); err != nil {
		t.Fatalf("a failed rename was fatal: %v", err)
	}
	if !hasImportMarker(st.db) || scanInt(t, st, "SELECT COUNT(*) FROM snapshots") != 2 {
		t.Error("the import did not commit")
	}
	if !pathExists(filepath.Join(legacyRoot, "Config")) {
		t.Fatal("Config/ moved despite the read-only directory")
	}
	if !strings.Contains(logs.String(), "could not set") || !strings.Contains(logs.String(), "the next start tries again") {
		t.Errorf("the failed rename was not logged: %s", logs)
	}

	// Next start, with the directory writable again: renamed, not re-imported.
	os.Chmod(legacyRoot, 0o755)
	if _, err := st.db.Exec("DELETE FROM snapshots"); err != nil {
		t.Fatal(err)
	}
	if err := importLegacy(st, legacyRoot, "local"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Config", "Projects"} {
		if pathExists(filepath.Join(legacyRoot, name)) || !pathExists(filepath.Join(legacyRoot, name+".imported")) {
			t.Errorf("%s was not set aside on the retry", name)
		}
	}
	if scanInt(t, st, "SELECT COUNT(*) FROM snapshots") != 0 {
		t.Error("the retry imported again")
	}
}

// Two Sparks (or a Spark and a restart) opening the same SparkRoot at once:
// the second finds the marker inside its own transaction and imports nothing.
func TestConcurrentImportsCommitOnce(t *testing.T) {
	root := t.TempDir()
	localFixture(t, root)
	captureLog(t)
	first, second := openTestStore(t, root), openTestStore(t, root)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, st := range []*store{first, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- importOnce(st, root, "local")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := scanInt(t, first, "SELECT COUNT(*) FROM meta WHERE key = 'imported_at'"); n != 1 {
		t.Errorf("%d markers", n)
	}
	if n := scanInt(t, first, "SELECT COUNT(*) FROM snapshots"); n != 2 {
		t.Errorf("%d snapshots, want 2 from one import", n)
	}
}
