package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Login is the same in both modes: accounts in the accounts table with
// bcrypt passwords, and server-side sessions (sessions.go). Local has one account, from
// SPARK_USERNAME/SPARK_PASSWORD. Remote starts with that account as admin
// and adds more by invite (remote_accounts.go).
const (
	sessionCookie = "spark_session"
	loginCookie   = "spark_login"
	sessionLength = 30 * 24 * time.Hour
)

// Usernames tag pushed files on remote (username__project__type.md), so they
// are held to the same shape as type names: no "__", nothing to escape.
var usernameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const usernameRule = "a username uses lowercase letters and digits, with words joined by hyphens"

type account struct {
	Username string   `json:"username"`
	Password string   `json:"password"` // bcrypt hash
	Admin    bool     `json:"admin"`
	Keys     []apiKey `json:"keys,omitempty"`
}

// apiKey is one local deployment's key. Only its SHA-256 is kept: the key is
// 32 random bytes, so a fast hash is enough, and it is shown once.
type apiKey struct {
	Name     string     `json:"name"`
	Hash     string     `json:"hash"`
	Created  time.Time  `json:"created"`
	LastUsed *time.Time `json:"last_used,omitempty"` // written at most every keyUseEvery
}

const (
	keyUseEvery = time.Hour
	// keyUnusedAfter is when the account page marks a key as unused, so
	// keys of machines that are gone get noticed and revoked.
	keyUnusedAfter = 90 * 24 * time.Hour
)

// Unused reports a key not used for keyUnusedAfter (counting from its
// creation if it was never used). The account page calls it.
func (k apiKey) Unused() bool {
	since := k.Created
	if k.LastUsed != nil {
		since = *k.LastUsed
	}
	return time.Since(since) > keyUnusedAfter
}

// invite is a one-time signup link for a username, stored like an API key.
type invite struct {
	Username string    `json:"username"`
	Hash     string    `json:"hash"`
	Expires  time.Time `json:"expires"`
}

// accountsData is the accounts, with their keys, as read from the database.
// Invites is only the shape of the old accounts.json the import reads;
// readInvites reads the invites table.
type accountsData struct {
	Accounts []*account `json:"accounts"`
	Invites  []*invite  `json:"invites,omitempty"`
}

func (d *accountsData) find(username string) *account {
	for _, a := range d.Accounts {
		if a.Username == username {
			return a
		}
	}
	return nil
}

type auth struct {
	store    *store
	key      []byte // derives form tokens
	sessions *sessionStore

	// slots caps how many passwords are checked at once. bcrypt is slow on
	// purpose, so guesses spread over many usernames can't take every CPU.
	slots chan struct{}
}

// newAuth loads the key and the sessions, and makes sure the env account
// exists with the env password, as admin. Changing the password in the env
// changes it here, and logs that account out everywhere.
func newAuth(cfg config, st *store) (*auth, error) {
	username, password := cfg.Username, cfg.Password
	key, err := loadSessionKey(st)
	if err != nil {
		return nil, err
	}
	a := &auth{store: st, key: key, sessions: newSessionStore(st, cfg.SessionIdle), slots: make(chan struct{}, runtime.NumCPU())}
	changed := false
	err = st.tx(func(tx *sql.Tx) error {
		acct, err := getAccount(tx, username)
		if err != nil {
			return err
		}
		if acct != nil && bcrypt.CompareHashAndPassword([]byte(acct.Password), []byte(password)) == nil && acct.Admin {
			return nil
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		if acct == nil {
			_, err = tx.Exec("INSERT INTO accounts (username, password, admin) VALUES (?, ?, 1)", username, string(hash))
		} else {
			_, err = tx.Exec("UPDATE accounts SET password = ?, admin = 1 WHERE username = ?", string(hash), username)
		}
		changed = err == nil
		return err
	})
	if err == nil && changed {
		err = a.sessions.endAll(username, "")
	}
	return a, err
}

// loadSessionKey reads the key form tokens are derived from, creating it on
// first start. It is kept in the database so open forms survive a restart.
func loadSessionKey(st *store) ([]byte, error) {
	var key string
	err := st.tx(func(tx *sql.Tx) error {
		err := tx.QueryRow("SELECT value FROM meta WHERE key = 'session_key'").Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			key = randomToken(64)
			if err := setMeta(tx, "session_key", key); err != nil {
				return err
			}
			log.Printf("created the session key in %s", dbFile)
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.DecodeString(key)
}

func (a *auth) load() (*accountsData, error) {
	return readAccounts(a.store.db)
}

// readAccounts returns every account with its API keys. One statement reads
// them, so the keys always belong to the accounts returned. The result is
// never nil.
func readAccounts(q queryer) (*accountsData, error) {
	return queryAccounts(q, "")
}

// getAccount returns one account with its keys, or nil if there is none.
func getAccount(q queryer, username string) (*account, error) {
	d, err := queryAccounts(q, "WHERE a.username = ?", username)
	if err != nil {
		return nil, err
	}
	return d.find(username), nil
}

// queryAccounts runs the account query with a WHERE clause of this file's own
// (never request text; values go in args).
func queryAccounts(q queryer, where string, args ...any) (*accountsData, error) {
	d := &accountsData{}
	rows, err := q.Query(`SELECT a.username, a.password, a.admin, k.name, k.hash, k.created, k.last_used
		FROM accounts a LEFT JOIN api_keys k ON k.username = a.username `+where+`
		ORDER BY a.username, k.rowid`, args...)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	var cur *account
	for rows.Next() {
		var username, password string
		var admin bool
		var name, hash, created, lastUsed sql.NullString
		if err := rows.Scan(&username, &password, &admin, &name, &hash, &created, &lastUsed); err != nil {
			return d, err
		}
		if cur == nil || cur.Username != username {
			cur = &account{Username: username, Password: password, Admin: admin}
			d.Accounts = append(d.Accounts, cur)
		}
		if !hash.Valid {
			continue
		}
		k := apiKey{Name: name.String, Hash: hash.String}
		if k.Created, err = parseTime(created.String); err != nil {
			return d, fmt.Errorf("api_keys %q: created: %w", username, err)
		}
		if lastUsed.Valid {
			at, err := parseTime(lastUsed.String)
			if err != nil {
				return d, fmt.Errorf("api_keys %q: last_used: %w", username, err)
			}
			k.LastUsed = &at
		}
		cur.Keys = append(cur.Keys, k)
	}
	return d, rows.Err()
}

// readInvites returns the invites, the soonest to expire first.
func readInvites(q queryer) ([]*invite, error) {
	rows, err := q.Query("SELECT username, hash, expires FROM invites")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var invites []*invite
	for rows.Next() {
		inv := &invite{}
		var expires string
		if err := rows.Scan(&inv.Username, &inv.Hash, &expires); err != nil {
			return nil, err
		}
		if inv.Expires, err = parseTime(expires); err != nil {
			return nil, fmt.Errorf("invites %q: expires: %w", inv.Username, err)
		}
		invites = append(invites, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(invites, func(a, b *invite) int { return a.Expires.Compare(b.Expires) })
	return invites, nil
}

func accountExists(q queryer, username string) (bool, error) {
	var n int
	err := q.QueryRow("SELECT COUNT(*) FROM accounts WHERE username = ?", username).Scan(&n)
	return n > 0, err
}

// passwordTag ties form tokens to the password, so a password change
// replaces them.
func passwordTag(acct *account) string {
	sum := sha256.Sum256([]byte(acct.Password))
	return hex.EncodeToString(sum[:8])
}

// sessionID is the id in the request's session cookie, or "".
func sessionID(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// sessionAccount returns the logged-in account, or nil.
func (a *auth) sessionAccount(r *http.Request) *account {
	id := sessionID(r)
	if id == "" {
		return nil
	}
	username, ok := a.sessions.lookup(id)
	if !ok {
		return nil
	}
	d, err := a.load()
	if err != nil {
		log.Printf("load accounts: %v", err)
		return nil
	}
	return d.find(username)
}

// setSession starts a session and sets its cookie. The cookie is Secure
// only over HTTPS (see isHTTPS); browsers drop Secure cookies on plain http
// to a LAN address.
func (a *auth) setSession(w http.ResponseWriter, acct *account, secure bool) error {
	id, err := a.sessions.create(acct.Username)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: id, Path: "/", MaxAge: int(sessionLength.Seconds()),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
	return nil
}

// clearSessionCookie tells the browser to drop the session cookie.
func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

// dummyHash is compared against when the username doesn't exist, so a wrong
// username takes as long as a wrong password.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("spark-dummy"), bcrypt.DefaultCost)

func (a *auth) checkCredentials(d *accountsData, username, password string) *account {
	acct := d.find(username)
	hash := dummyHash
	if acct != nil {
		hash = []byte(acct.Password)
	}
	a.slots <- struct{}{}
	err := bcrypt.CompareHashAndPassword(hash, []byte(password))
	<-a.slots
	if err == nil && acct != nil {
		return acct
	}
	return nil
}

type viewerKey struct{}

// viewer returns the logged-in account for a request that passed require,
// or nil when login is off.
func viewer(r *http.Request) *account {
	v, _ := r.Context().Value(viewerKey{}).(*account)
	return v
}

// require redirects to the login page unless the request has a valid session.
// With login off (a == nil) it lets every request through.
func (a *auth) require(next http.HandlerFunc) http.HandlerFunc {
	if a == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		acct := a.sessionAccount(r)
		if acct == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r.WithContext(withViewer(r.Context(), acct)))
	}
}

func withViewer(ctx context.Context, acct *account) context.Context {
	return context.WithValue(ctx, viewerKey{}, acct)
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil || s.auth.sessionAccount(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, "", "")
}

func (s *server) renderLogin(w http.ResponseWriter, r *http.Request, status int, username, errMsg string) {
	s.render(w, r, status, "login", map[string]any{
		"Title":      "Log in to Spark",
		"Error":      errMsg,
		"Username":   username,
		"LoginToken": s.loginToken(w, r),
	})
}

// loginToken ties the login form to a random value in a cookie of its own,
// so another site can't log a visitor in to an account of its choosing
// (login CSRF). There is no session yet to tie it to.
func (s *server) loginToken(w http.ResponseWriter, r *http.Request) string {
	nonce := ""
	if c, err := r.Cookie(loginCookie); err == nil && len(c.Value) == 43 {
		nonce = c.Value
	} else {
		nonce = randomToken(32)
		http.SetCookie(w, &http.Cookie{Name: loginCookie, Value: nonce, Path: "/login", HttpOnly: true, Secure: s.isHTTPS(r), SameSite: http.SameSiteStrictMode})
	}
	mac := hmac.New(sha256.New, s.auth.key)
	mac.Write([]byte("login\x00" + nonce))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *server) checkLoginToken(r *http.Request) bool {
	c, err := r.Cookie(loginCookie)
	if err != nil || s.crossSite(r) {
		return false
	}
	mac := hmac.New(sha256.New, s.auth.key)
	mac.Write([]byte("login\x00" + c.Value))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(want)) == 1
}

// maxLoginBody caps the login form body. Its three short fields fit in a
// few hundred bytes; without a cap, anyone can post up to 10 MB before
// logging in.
const maxLoginBody = 4 << 10

// login checks a password unless the account is waiting out a penalty or is
// locked (lockout.go); refused attempts aren't checked or counted.
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	if err := r.ParseForm(); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Request too large.", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Bad request.", http.StatusBadRequest)
		}
		return
	}
	username, password := r.PostFormValue("username"), r.PostFormValue("password")
	if !s.checkLoginToken(r) {
		s.renderLogin(w, r, http.StatusForbidden, username, "This form has expired. Try again.")
		return
	}
	d, err := s.auth.load()
	if err != nil {
		log.Printf("load accounts: %v", err)
		http.Error(w, "Could not log you in. Check the server log.", http.StatusInternalServerError)
		return
	}
	known := d.find(username) != nil
	v, err := s.lock.begin(username, known)
	if err != nil {
		log.Printf("load lockouts: %v", err)
		http.Error(w, "Could not log you in. Check the server log.", http.StatusInternalServerError)
		return
	}
	if !v.ok {
		msg := fmt.Sprintf("Too many failed logins for this account. Try again in %s.", waitText(v.wait))
		if v.locked {
			msg = lockedText
		}
		s.renderLogin(w, r, http.StatusTooManyRequests, username, msg)
		return
	}
	acct := s.auth.checkCredentials(d, username, password)
	e, err := s.lock.end(s.cfg, username, known, acct != nil)
	if err != nil {
		log.Printf("save lockouts: %v", err)
	}
	if acct == nil {
		msg := "Wrong username or password."
		if e != nil {
			s.securityEvent(r, "login failed", username, "failures", e.Failures)
			if e.Locked {
				s.securityEvent(r, "account locked", username, "failures", e.Failures)
				msg += " " + lockedText
			} else if wait := time.Until(e.Until); wait > 2*time.Second {
				msg += fmt.Sprintf(" Try again in %s.", waitText(wait))
			}
		}
		s.renderLogin(w, r, http.StatusUnauthorized, username, msg)
		return
	}
	s.securityEvent(r, "login", username)
	if err := s.auth.setSession(w, acct, s.isHTTPS(r)); err != nil {
		log.Printf("save session: %v", err)
		http.Error(w, "Could not log you in. Check the server log.", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// logout ends the session on the server and clears the cookie. It is a POST
// with the form token, so another site can't log people out.
func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// Log out isn't behind require, so find the viewer its form token is for.
	if acct := s.auth.sessionAccount(r); acct != nil {
		r = r.WithContext(withViewer(r.Context(), acct))
	}
	if !s.checkPost(r) {
		http.Error(w, "This form has expired. Reload the page and try again.", http.StatusForbidden)
		return
	}
	if err := s.auth.sessions.end(sessionID(r)); err != nil {
		log.Printf("end session: %v", err)
	}
	clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// randomToken returns n random bytes, base64url encoded.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("random: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// tokenHash is how API keys and invite tokens are stored.
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
