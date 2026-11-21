package main

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The local API: how the host's skills and autospark (spark_client.py) talk to
// a local Spark. It is key-only, so it does not depend on login: no cookies, no
// session, no CSRF token. It sits behind the same edge as every page (host
// check, security headers), and it never answers a CORS preflight, so no web
// page can call it from a browser; its JSON bodies need one.
//
//	GET  /api/types                  -> typesResponse
//	POST /api/snapshots              {content, path, keep_newer} -> {id, stored, last_updated}
//	GET  /api/snapshots/by-path?path -> the stored Markdown, or 404
//	GET  /api/autospark              -> {every_git_repo, scan_roots, linked: [{path, id, last_updated}]}
//	POST /api/scan-roots             {path} -> {}
//
// Every call carries "Authorization: Bearer <key>". The key is in
// SparkRoot/connection.json and, as a SHA-256 hash only, in meta.local_key_hash.
// Wrong keys wait on the same per-address schedule as a remote's API keys
// (429 with Retry-After, then 403 once blocked); valid calls share one rate
// limit (SPARK_API_RATE). Folder paths arrive here and stay here: they are not
// in the push to a remote, the remote API or any page.

const (
	// connectionFile is what spark_client.py reads: {"url": ..., "key": ...}.
	connectionFile = "connection.json"
	localKeyPrefix = "spk_"
	// localKeyBucket is the rate limiter's bucket for the local API.
	localKeyBucket = "local"
	// maxPathBytes caps a folder path or scan root sent to the API.
	maxPathBytes = 4096
)

// connection is the content of connection.json.
type connection struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

// localURL is where the host reaches a local: SPARK_LOCAL_URL, or
// http://localhost:<port of SPARK_ADDR>. The container can't see its own
// published address, which is why it can be set.
func localURL(v, addr string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		_, port, err := net.SplitHostPort(addr)
		var n int
		if err == nil {
			n, err = net.LookupPort("tcp", port)
		}
		if err != nil || n == 0 {
			return "", fmt.Errorf("SPARK_ADDR %q: cannot tell which port the host should use; set SPARK_LOCAL_URL, like http://localhost:9140", addr)
		}
		return "http://localhost:" + strconv.Itoa(n), nil
	}
	u, err := url.Parse(strings.TrimRight(v, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("SPARK_LOCAL_URL %q: use the address the host reaches Spark at, like http://localhost:9140", v)
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

// readConnection reads connection.json. ok is false when it is missing,
// unreadable or not the shape Spark writes.
func readConnection(path string) (c connection, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &c) != nil {
		return connection{}, false
	}
	return c, c.URL != "" && c.Key != ""
}

// writeConnection writes connection.json through a temp file that is created
// 0600 and renamed into place, so the key is never readable by others, not
// even briefly.
func writeConnection(path string, c connection) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// keyHash returns meta.local_key_hash, or "" if there is none.
func (l *localMode) keyHash() (string, error) {
	var h string
	err := l.s.store.db.QueryRow("SELECT value FROM meta WHERE key = 'local_key_hash'").Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return h, err
}

// ensureConnection runs at start. It leaves connection.json alone when it
// holds a key that matches the stored hash and the configured URL. When only
// the URL changed it rewrites the file with the same key. In every other case
// (missing, unreadable, a key that doesn't match, no stored hash) it makes a
// new key.
func (l *localMode) ensureConnection() error {
	l.keyMu.Lock()
	defer l.keyMu.Unlock()
	s := l.s
	if s.cfg.LocalURL == "" {
		return errors.New("SPARK_LOCAL_URL is not set")
	}
	path := filepath.Join(s.cfg.Root, connectionFile)
	hash, err := l.keyHash()
	if err != nil {
		return err
	}
	c, ok := readConnection(path)
	switch {
	case ok && hash != "" && subtle.ConstantTimeCompare([]byte(tokenHash(c.Key)), []byte(hash)) == 1:
		if c.URL == s.cfg.LocalURL {
			return nil
		}
		c.URL = s.cfg.LocalURL
		if err := writeConnection(path, c); err != nil {
			return err
		}
		log.Printf("%s now points at %s", connectionFile, c.URL)
		return nil
	case ok || hash != "":
		log.Printf("%s does not match the key Spark has on record: making a new key", connectionFile)
	}
	if err := l.newKey(path); err != nil {
		return err
	}
	log.Printf("created %s with a new key for the host skills", connectionFile)
	return nil
}

// rotateLocalKey replaces the key: the new one goes into connection.json
// first, then its hash into the database, so the old key stops working as the
// new one starts. A crash between the two leaves a mismatch, and the next
// start makes a fresh key.
func (l *localMode) rotateLocalKey() error {
	l.keyMu.Lock()
	defer l.keyMu.Unlock()
	if err := l.newKey(filepath.Join(l.s.cfg.Root, connectionFile)); err != nil {
		return err
	}
	log.Printf("security: local API key replaced")
	return nil
}

// newKey makes a key, writes it to connection.json, then stores its hash. The
// caller holds keyMu. The key is never logged or returned.
func (l *localMode) newKey(path string) error {
	key := localKeyPrefix + randomToken(32)
	if err := writeConnection(path, connection{URL: l.s.cfg.LocalURL, Key: key}); err != nil {
		return err
	}
	return l.s.store.tx(func(tx *sql.Tx) error { return setMeta(tx, "local_key_hash", tokenHash(key)) })
}

func (l *localMode) apiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/types", l.requireLocalKey(l.apiTypes))
	mux.HandleFunc("POST /api/snapshots", l.requireLocalKey(l.apiPostSnapshot))
	mux.HandleFunc("GET /api/snapshots/by-path", l.requireLocalKey(l.apiSnapshotByPath))
	mux.HandleFunc("GET /api/autospark", l.requireLocalKey(l.apiAutospark))
	mux.HandleFunc("POST /api/scan-roots", l.requireLocalKey(l.apiAddScanRoot))
}

// requireLocalKey lets a request through only with the local API key. It
// behaves as a remote's requireKey does: wrong keys count against the client's
// address (lockout.go), valid calls count against SPARK_API_RATE. Cookies and
// login play no part.
func (l *localMode) requireLocalKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := l.s
		key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		ip := s.clientIP(r)
		v, after, err := s.lock.apiAttempt(s.cfg, ip, func() (bool, error) {
			if key == "" {
				return false, nil
			}
			want, err := l.keyHash()
			if err != nil || want == "" {
				return false, err
			}
			return subtle.ConstantTimeCompare([]byte(tokenHash(key)), []byte(want)) == 1, nil
		})
		// Replies can carry snapshots; none of them should be cached.
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case err != nil:
			log.Printf("check local API key: %v", err)
			http.Error(w, "could not check the API key", http.StatusInternalServerError)
			return
		case v.locked:
			http.Error(w, fmt.Sprintf("this address is blocked after too many wrong API keys; whoever runs this Spark can unblock it with: web unlock --ip %s", ip), http.StatusForbidden)
			return
		case after != nil:
			s.securityEvent(r, "local api key rejected", "", "failures", after.Failures)
			if after.Locked {
				s.securityEvent(r, "api ip blocked", "", "failures", after.Failures)
			}
			if key == "" {
				http.Error(w, "missing API key", http.StatusUnauthorized)
			} else {
				http.Error(w, "unknown API key", http.StatusUnauthorized)
			}
			return
		case !v.ok:
			w.Header().Set("Retry-After", strconv.Itoa(int(v.wait.Seconds())+1))
			http.Error(w, "too many wrong API keys from this address; try again in "+waitText(v.wait), http.StatusTooManyRequests)
			return
		}
		if ok, wait := s.rate.allow(localKeyBucket, s.cfg.APIRate); !ok {
			if s.rate.shouldLog(localKeyBucket) {
				s.securityEvent(r, "local api throttled", "", "rate_per_minute", s.cfg.APIRate)
			}
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, fmt.Sprintf("too many requests: the limit is %d a minute", s.cfg.APIRate), http.StatusTooManyRequests)
			return
		}
		next(w, r)
	}
}

// readBody decodes a JSON body into v, after checking the content type and
// the size (a bit over the snapshot limit, since JSON escaping can double the
// size). It writes the error reply itself and returns false when it fails.
func (l *localMode) readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	max := l.s.cfg.MaxFileBytes
	r.Body = http.MaxBytesReader(w, r.Body, int64(2*max+2*maxPathBytes+4096))
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, fmt.Sprintf("request is larger than the limit of %d KB (SPARK_MAX_FILE_KB)", max>>10), http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "body must be a JSON object with the fields this call takes", http.StatusBadRequest)
		return false
	}
	return true
}

func (l *localMode) apiTypes(w http.ResponseWriter, r *http.Request) {
	types, err := l.s.loadProjectTypes()
	if err != nil {
		log.Printf("load project types: %v", err)
		http.Error(w, "could not read the project types", http.StatusInternalServerError)
		return
	}
	resp := typesResponse{Types: []string{}, Limits: &apiLimits{
		RatePerMinute: l.s.cfg.APIRate,
		MaxFileBytes:  l.s.cfg.MaxFileBytes,
	}}
	for _, t := range types {
		resp.Types = append(resp.Types, t.Name)
	}
	writeAPI(w, resp)
}

type snapshotPost struct {
	Content   string `json:"content"`
	Path      string `json:"path"`
	KeepNewer bool   `json:"keep_newer"`
}

type snapshotPostResponse struct {
	ID          string `json:"id"`
	Stored      bool   `json:"stored"` // false when keep_newer kept the snapshot already there
	LastUpdated string `json:"last_updated"`
}

// checkFolderPath says what is wrong with a folder path, or "".
func checkFolderPath(path string) string {
	switch {
	case !strings.HasPrefix(path, "/"):
		return "path must be the absolute path of the project folder"
	case len(path) > maxPathBytes:
		return fmt.Sprintf("path is longer than %d bytes", maxPathBytes)
	case strings.ContainsRune(path, 0):
		return "path must not contain a NUL character"
	}
	return ""
}

// apiPostSnapshot stores a snapshot as sent, links the folder it came from to
// it, and starts a new project at the default priority. The snapshot id is
// derived here, from the snapshot, as a remote derives it for a push.
func (l *localMode) apiPostSnapshot(w http.ResponseWriter, r *http.Request) {
	s := l.s
	var req snapshotPost
	if !l.readBody(w, r, &req) {
		return
	}
	max := s.cfg.MaxFileBytes
	if len(req.Content) > max {
		http.Error(w, fmt.Sprintf("snapshot is larger than the limit of %d KB (SPARK_MAX_FILE_KB)", max>>10), http.StatusRequestEntityTooLarge)
		return
	}
	if msg := checkFolderPath(req.Path); msg != "" {
		http.Error(w, msg, http.StatusUnprocessableEntity)
		return
	}

	types, err := s.loadProjectTypes()
	if err != nil {
		log.Printf("load project types: %v", err)
		http.Error(w, "could not read the project types", http.StatusInternalServerError)
		return
	}
	content := []byte(req.Content)
	// The type is checked below, so the reason can list the ones Spark has.
	p, err := parseSnapshot(content, func(string) bool { return true })
	if err != nil {
		http.Error(w, "snapshot rejected: "+err.Error(), http.StatusUnprocessableEntity)
		return
	}
	names := make([]string, 0, len(types))
	for _, t := range types {
		names = append(names, t.Name)
	}
	if !slices.Contains(names, p.Type) {
		http.Error(w, fmt.Sprintf("snapshot rejected: project_type %q is not one of this Spark's project types (%s)", p.Type, strings.Join(names, ", ")), http.StatusUnprocessableEntity)
		return
	}
	id := camelCase(p.Name) + "__" + camelCase(p.Type)
	if !localFileRe.MatchString(id) {
		http.Error(w, fmt.Sprintf("snapshot rejected: project %q needs at least one letter or digit to name its card", p.Name), http.StatusUnprocessableEntity)
		return
	}

	resp := snapshotPostResponse{ID: id}
	incoming := snapshotUpdated(content)
	err = s.store.tx(func(tx *sql.Tx) error {
		var stored string
		err := tx.QueryRow("SELECT last_updated FROM snapshots WHERE id = ?", id).Scan(&stored)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		resp.Stored, resp.LastUpdated = true, incoming
		if exists && req.KeepNewer && !strictlyNewer(incoming, stored) {
			resp.Stored, resp.LastUpdated = false, stored
		}
		now := time.Now().UTC()
		if resp.Stored {
			if _, err := tx.Exec(`INSERT INTO snapshots (id, owner, content, last_updated, received_at) VALUES (?, '', ?, ?, ?)
				ON CONFLICT (id) DO UPDATE SET content = excluded.content, last_updated = excluded.last_updated,
					received_at = excluded.received_at`, id, content, incoming, timeText(now)); err != nil {
				return err
			}
		}
		// A card seen for the first time starts at the default priority; an
		// existing card's priority and archive flag stay as they are.
		e, err := getFileState(tx, id)
		if err != nil {
			return err
		}
		if e == nil {
			if err := putFileState(tx, id, &stateRow{Priority: newPriority, PrioritySet: now}); err != nil {
				return err
			}
		}
		// A folder posted again for another card moves to that card.
		_, err = tx.Exec(`INSERT INTO paths (path, id, linked_at) VALUES (?, ?, ?)
			ON CONFLICT (path) DO UPDATE SET id = excluded.id,
				linked_at = CASE WHEN paths.id = excluded.id THEN paths.linked_at ELSE excluded.linked_at END`,
			req.Path, id, timeText(now))
		return err
	})
	if err != nil {
		log.Printf("save snapshot %s: %v", id, err)
		http.Error(w, "could not save the snapshot", http.StatusInternalServerError)
		return
	}
	if resp.Stored {
		l.stateChanged()
	}
	writeAPI(w, resp)
}

// strictlyNewer reports whether incoming is a later time than stored. A stored
// value that is not a time counts as older.
func strictlyNewer(incoming, stored string) bool {
	in, err := time.Parse(time.RFC3339, incoming)
	if err != nil {
		return false
	}
	old, err := time.Parse(time.RFC3339, stored)
	return err != nil || in.After(old)
}

// apiSnapshotByPath returns the Markdown stored for a folder, as sent.
func (l *localMode) apiSnapshotByPath(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}
	var content []byte
	err := l.s.store.db.QueryRow(`SELECT s.content FROM paths p JOIN snapshots s ON s.id = p.id WHERE p.path = ?`, path).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "no snapshot is stored for this folder", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("read snapshot by path: %v", err)
		http.Error(w, "could not read the snapshot", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Write(content)
}

type linkedFolder struct {
	Path        string `json:"path"`
	ID          string `json:"id"`
	LastUpdated string `json:"last_updated"` // as stored; "" if the snapshot is gone
}

type autosparkResponse struct {
	EveryGitRepo bool           `json:"every_git_repo"`
	ScanRoots    []string       `json:"scan_roots"`
	Linked       []linkedFolder `json:"linked"`
}

// apiAutospark is what autospark needs: where to look, whether to take every
// git repo, and which folders are linked, with when their snapshot was last
// updated.
func (l *localMode) apiAutospark(w http.ResponseWriter, r *http.Request) {
	db := l.s.store.db
	resp := autosparkResponse{EveryGitRepo: true, ScanRoots: []string{}, Linked: []linkedFolder{}}
	err := func() error {
		every, err := readEveryGitRepo(db)
		if err != nil {
			return err
		}
		resp.EveryGitRepo = every
		roots, err := readScanRoots(db)
		if err != nil {
			return err
		}
		resp.ScanRoots = append(resp.ScanRoots, roots...)
		rows, err := db.Query(`SELECT p.path, p.id, COALESCE(s.last_updated, '') FROM paths p
			LEFT JOIN snapshots s ON s.id = p.id ORDER BY p.path`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f linkedFolder
			if err := rows.Scan(&f.Path, &f.ID, &f.LastUpdated); err != nil {
				return err
			}
			resp.Linked = append(resp.Linked, f)
		}
		return rows.Err()
	}()
	if err != nil {
		log.Printf("read autospark info: %v", err)
		http.Error(w, "could not read the autospark settings", http.StatusInternalServerError)
		return
	}
	writeAPI(w, resp)
}

// apiAddScanRoot adds a scan root under the Settings form's rule. A root that
// is already there is fine.
func (l *localMode) apiAddScanRoot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if !l.readBody(w, r, &req) {
		return
	}
	path := strings.TrimSpace(req.Path)
	if err := checkScanRoot(path); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	if len(path) > maxPathBytes || strings.ContainsRune(path, 0) {
		http.Error(w, fmt.Sprintf("a scan root must be at most %d bytes and hold no NUL character", maxPathBytes), http.StatusUnprocessableEntity)
		return
	}
	added := false
	err := l.s.store.tx(func(tx *sql.Tx) error {
		roots, err := readScanRoots(tx)
		if err != nil {
			return err
		}
		if slices.Contains(roots, path) {
			return nil
		}
		added = true
		return insertScanRoot(tx, path)
	})
	if err != nil {
		log.Printf("save scan root: %v", err)
		http.Error(w, "could not save the scan root", http.StatusInternalServerError)
		return
	}
	if added {
		log.Printf("scan root %q added through the local API", path)
	}
	writeAPI(w, struct{}{})
}
