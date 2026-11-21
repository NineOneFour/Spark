package main

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// The admin invites people by a one-time link they copy and send themselves;
// the remote sends no email. The new user sets a password, then makes an API
// key on their account page for each local deployment.

const (
	inviteLength     = 7 * 24 * time.Hour
	maxKeyNameLength = 40
)

// changeInvites creates an invite (and shows its link once) or revokes one.
func (m *remoteMode) changeInvites(w http.ResponseWriter, r *http.Request) {
	s := m.s
	if !s.checkPost(r) {
		http.Error(w, "This form has expired. Reload the settings page and try again.", http.StatusForbidden)
		return
	}
	if !m.canEditSettings(viewer(r)) {
		http.Error(w, "Only an admin can change this.", http.StatusForbidden)
		return
	}
	username := strings.TrimSpace(r.PostFormValue("username"))
	action := r.PostFormValue("action")
	var token string
	err := s.store.tx(func(tx *sql.Tx) error {
		// One invite per username: a new one replaces the old link.
		invites, err := readInvites(tx)
		if err != nil {
			return err
		}
		for _, inv := range invites {
			if inv.Username == username || time.Now().After(inv.Expires) {
				if _, err := tx.Exec("DELETE FROM invites WHERE username = ?", inv.Username); err != nil {
					return err
				}
			}
		}
		switch action {
		case "create":
			if !usernameRe.MatchString(username) {
				return userError("A username uses lowercase letters and digits, with words joined by hyphens, like sam or sam-lee.")
			}
			if strings.HasPrefix(username, removedPrefix) {
				return userError(fmt.Sprintf("Usernames starting with %s are kept for the files of removed people.", removedPrefix))
			}
			if ok, err := accountExists(tx, username); err != nil {
				return err
			} else if ok {
				return userError(fmt.Sprintf("%s already has an account.", username))
			}
			token = randomToken(32)
			_, err = tx.Exec("INSERT INTO invites (username, hash, expires) VALUES (?, ?, ?)", username, tokenHash(token), timeText(time.Now().Add(inviteLength)))
			return err
		case "revoke":
			return nil
		}
		return userError("Unknown action.")
	})
	var userErr userError
	switch {
	case errors.As(err, &userErr):
		s.renderSettings(w, r, http.StatusBadRequest, userErr.Error(), nil)
	case err != nil:
		log.Printf("save invites: %v", err)
		s.renderSettings(w, r, http.StatusInternalServerError, "Could not save the invite. Check the server log.", nil)
	case action == "create":
		s.securityEvent(r, "invite created", username, "by", viewer(r).Username)
		s.renderSettings(w, r, http.StatusOK, "", map[string]any{
			"InviteFor":  username,
			"InviteLink": m.s.externalURL(r) + "/invite/" + token,
		})
	default:
		s.securityEvent(r, "invite revoked", username, "by", viewer(r).Username)
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
	}
}

// changeAccounts removes an account: its login, API keys and sessions go,
// and its files move to a retired name (see retire). The first admin comes
// from the env and would be recreated on the next start, so it can't be
// removed here.
func (m *remoteMode) changeAccounts(r *http.Request) error {
	username := r.PostFormValue("username")
	if r.PostFormValue("action") != "remove" {
		return userError("Unknown action.")
	}
	if username == m.s.cfg.Username {
		return userError(fmt.Sprintf("%s is the admin set by SPARK_USERNAME, so it can't be removed here.", username))
	}
	// Deleting the account takes its API keys and sessions with it (ON DELETE
	// CASCADE).
	removed := false
	err := m.s.store.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM accounts WHERE username = ?", username)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		removed = n > 0
		return err
	})
	if err != nil || !removed {
		return err
	}
	m.s.securityEvent(r, "account removed", username, "by", viewer(r).Username)
	if err := m.s.auth.sessions.endAll(username, ""); err != nil {
		log.Printf("end sessions of %s: %v", username, err)
	}
	if err := m.s.lock.forget(username); err != nil {
		log.Printf("clear lockout of %s: %v", username, err)
	}
	return m.retire(username)
}

const (
	// removedPrefix marks the files of removed accounts. No account can
	// have it, so a retired name never belongs to anyone.
	removedPrefix = "deleted-"
	// retiredArchiveAfter is how long a removed account's files stay on
	// the cards before they are archived.
	retiredArchiveAfter = 30 * 24 * time.Hour
)

// retire renames a removed account's snapshots from username__… to
// deleted-username__… (deleted-username-2__… if that was used by an earlier
// removal), so they aren't lost and a new account with the same username
// starts clean. Their state moves with them, set to archive in 30 days. The
// rename is one transaction: all of the account's snapshots move, or none.
func (m *remoteMode) retire(username string) error {
	from := username + "__"
	return m.s.store.tx(func(tx *sql.Tx) error {
		taken := func(owner string) (bool, error) {
			prefix := owner + "__"
			var n int
			err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM snapshots WHERE substr(id, 1, ?1) = ?2)
				+ (SELECT COUNT(*) FROM file_state WHERE substr(id, 1, ?1) = ?2)`, len(prefix), prefix).Scan(&n)
			return n > 0, err
		}
		to := removedPrefix + username
		for n := 2; ; n++ {
			used, err := taken(to)
			if err != nil {
				return err
			}
			if !used {
				break
			}
			to = fmt.Sprintf("%s%s-%d", removedPrefix, username, n)
		}

		rows, err := tx.Query("SELECT id FROM snapshots WHERE substr(id, 1, ?) = ? ORDER BY id", len(from), from)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close() // before the updates: the transaction has one connection
		if err != nil {
			return err
		}

		archiveAt := timeText(time.Now().Add(retiredArchiveAfter))
		for _, id := range ids {
			newID := to + "__" + strings.TrimPrefix(id, from)
			if _, err := tx.Exec("UPDATE snapshots SET id = ?, owner = ? WHERE id = ?", newID, to, id); err != nil {
				return err
			}
			// A file that was not archived yet archives itself in 30 days.
			if _, err := tx.Exec("UPDATE file_state SET id = ?1, archive_at = CASE WHEN archived = 0 THEN ?2 ELSE archive_at END WHERE id = ?3", newID, archiveAt, id); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE sync_records SET id = ? WHERE id = ?", newID, id); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE paths SET id = ? WHERE id = ?", newID, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *remoteMode) account(w http.ResponseWriter, r *http.Request) {
	m.renderAccount(w, r, http.StatusOK, "", nil)
}

func (m *remoteMode) renderAccount(w http.ResponseWriter, r *http.Request, status int, errMsg string, extra map[string]any) {
	v := viewer(r)
	data := map[string]any{
		"Title":   "Account · Spark",
		"Error":   errMsg,
		"Account": v,
		// The env admin's password comes only from SPARK_PASSWORD.
		"CanChangePassword": v.Username != m.s.cfg.Username,
	}
	for k, val := range extra {
		data[k] = val
	}
	m.s.render(w, r, status, "account", data)
}

// changeKeys creates an API key (shown once) or revokes one. Every key on an
// account pushes as that account's username.
func (m *remoteMode) changeKeys(w http.ResponseWriter, r *http.Request) {
	if !m.s.checkPost(r) {
		http.Error(w, "This form has expired. Reload the account page and try again.", http.StatusForbidden)
		return
	}
	v := viewer(r)
	name := strings.TrimSpace(r.PostFormValue("name"))
	action := r.PostFormValue("action")
	var key string
	err := m.s.store.tx(func(tx *sql.Tx) error {
		if ok, err := accountExists(tx, v.Username); err != nil {
			return err
		} else if !ok {
			return userError("Your account no longer exists.")
		}
		var named int
		if err := tx.QueryRow("SELECT COUNT(*) FROM api_keys WHERE username = ? AND name = ?", v.Username, name).Scan(&named); err != nil {
			return err
		}
		switch action {
		case "create":
			if name == "" || utf8.RuneCountInString(name) > maxKeyNameLength {
				return userError(fmt.Sprintf("Name the key after the machine it's for, in up to %d characters.", maxKeyNameLength))
			}
			if named > 0 {
				return userError(fmt.Sprintf("You already have a key named %s.", name))
			}
			key = "spk_" + randomToken(32)
			_, err := tx.Exec("INSERT INTO api_keys (username, name, hash, created) VALUES (?, ?, ?, ?)", v.Username, name, tokenHash(key), timeText(time.Now()))
			return err
		case "revoke":
			_, err := tx.Exec("DELETE FROM api_keys WHERE username = ? AND name = ?", v.Username, name)
			return err
		}
		return userError("Unknown action.")
	})
	// The viewer was loaded before the change; show the account as saved.
	if d, lerr := m.s.auth.load(); lerr == nil {
		if acct := d.find(v.Username); acct != nil {
			r = r.WithContext(withViewer(r.Context(), acct))
		}
	}
	var userErr userError
	switch {
	case errors.As(err, &userErr):
		m.renderAccount(w, r, http.StatusBadRequest, userErr.Error(), nil)
	case err != nil:
		log.Printf("save keys: %v", err)
		m.renderAccount(w, r, http.StatusInternalServerError, "Could not save the key. Check the server log.", nil)
	case action == "create":
		m.s.securityEvent(r, "key created", v.Username, "key", name)
		m.renderAccount(w, r, http.StatusOK, "", map[string]any{"NewKey": key, "NewKeyName": name})
	default:
		m.s.securityEvent(r, "key revoked", v.Username, "key", name)
		http.Redirect(w, r, "/account", http.StatusSeeOther)
	}
}

// changePassword sets a new password for the viewer after checking the
// current one, and logs out their other sessions. The check counts toward
// the account's failed logins, so a stolen session can't guess the password.
func (m *remoteMode) changePassword(w http.ResponseWriter, r *http.Request) {
	s := m.s
	if !s.checkPost(r) {
		http.Error(w, "This form has expired. Reload the account page and try again.", http.StatusForbidden)
		return
	}
	v := viewer(r)
	if v.Username == s.cfg.Username {
		m.renderAccount(w, r, http.StatusForbidden, "Your password is set by SPARK_PASSWORD where Spark runs.", nil)
		return
	}
	current, next := r.PostFormValue("current"), r.PostFormValue("password")
	if msg := s.cfg.passwordProblem(next); msg != "" {
		m.renderAccount(w, r, http.StatusBadRequest, "New password: "+msg+".", nil)
		return
	}
	if next != r.PostFormValue("confirm") {
		m.renderAccount(w, r, http.StatusBadRequest, "The two new passwords don't match.", nil)
		return
	}
	verdict, err := s.lock.begin(v.Username, true)
	if err != nil {
		log.Printf("load lockouts: %v", err)
		m.renderAccount(w, r, http.StatusInternalServerError, "Could not change the password. Check the server log.", nil)
		return
	}
	if !verdict.ok {
		msg := fmt.Sprintf("Too many wrong passwords. Try again in %s.", waitText(verdict.wait))
		if verdict.locked {
			msg = lockedText
		}
		m.renderAccount(w, r, http.StatusTooManyRequests, msg, nil)
		return
	}
	d, err := s.auth.load()
	var acct *account
	if err == nil {
		acct = s.auth.checkCredentials(d, v.Username, current)
	}
	e, lerr := s.lock.end(s.cfg, v.Username, true, acct != nil)
	if lerr != nil {
		log.Printf("save lockouts: %v", lerr)
	}
	if err != nil {
		log.Printf("load accounts: %v", err)
		m.renderAccount(w, r, http.StatusInternalServerError, "Could not change the password. Check the server log.", nil)
		return
	}
	if acct == nil {
		s.securityEvent(r, "password change failed", v.Username)
		msg := "Your current password is wrong."
		if e != nil && e.Locked {
			s.securityEvent(r, "account locked", v.Username, "failures", e.Failures)
			msg += " " + lockedText
		}
		m.renderAccount(w, r, http.StatusUnauthorized, msg, nil)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(next), bcrypt.DefaultCost)
	if err == nil {
		err = s.store.tx(func(tx *sql.Tx) error {
			var err error
			if acct, err = getAccount(tx, v.Username); err != nil {
				return err
			}
			if acct == nil {
				return userError("Your account no longer exists.")
			}
			acct.Password = string(hash)
			_, err = tx.Exec("UPDATE accounts SET password = ? WHERE username = ?", acct.Password, v.Username)
			return err
		})
	}
	if err == nil {
		err = s.auth.sessions.endAll(v.Username, sessionID(r))
	}
	if err != nil {
		log.Printf("change password: %v", err)
		m.renderAccount(w, r, http.StatusInternalServerError, "Could not change the password. Check the server log.", nil)
		return
	}
	s.securityEvent(r, "password changed", v.Username)
	// The form token comes from the password, so render with the new one.
	r = r.WithContext(withViewer(r.Context(), acct))
	m.renderAccount(w, r, http.StatusOK, "", map[string]any{"Notice": "Password changed. Your other sessions are logged out."})
}

// logoutEverywhere ends every session of the viewer's account, this one too.
func (m *remoteMode) logoutEverywhere(w http.ResponseWriter, r *http.Request) {
	if !m.s.checkPost(r) {
		http.Error(w, "This form has expired. Reload the account page and try again.", http.StatusForbidden)
		return
	}
	if err := m.s.auth.sessions.endAll(viewer(r).Username, ""); err != nil {
		log.Printf("end sessions: %v", err)
		m.renderAccount(w, r, http.StatusInternalServerError, "Could not log out everywhere. Check the server log.", nil)
		return
	}
	clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// findInvite returns the unexpired invite for a link's token, or nil.
func (m *remoteMode) findInvite(token string) *invite {
	invites, err := readInvites(m.s.store.db)
	if err != nil {
		log.Printf("load invites: %v", err)
		return nil
	}
	hash := tokenHash(token)
	for _, inv := range invites {
		if subtle.ConstantTimeCompare([]byte(inv.Hash), []byte(hash)) == 1 && time.Now().Before(inv.Expires) {
			return inv
		}
	}
	return nil
}

func (m *remoteMode) invitePage(w http.ResponseWriter, r *http.Request) {
	inv := m.findInvite(r.PathValue("token"))
	status := http.StatusOK
	if inv == nil {
		status = http.StatusNotFound
	}
	m.s.render(w, r, status, "invite", map[string]any{"Title": "Join Spark", "Invite": inv})
}

// acceptInvite sets the new account's password, uses up the invite, and logs
// the new user in. The token in the URL is the proof, so there is no CSRF
// token: nobody else can build this form.
func (m *remoteMode) acceptInvite(w http.ResponseWriter, r *http.Request) {
	inv := m.findInvite(r.PathValue("token"))
	if inv == nil {
		m.s.render(w, r, http.StatusNotFound, "invite", map[string]any{"Title": "Join Spark"})
		return
	}
	password := r.PostFormValue("password")
	fail := func(msg string) {
		m.s.render(w, r, http.StatusBadRequest, "invite", map[string]any{"Title": "Join Spark", "Invite": inv, "Error": msg})
	}
	if msg := m.s.cfg.passwordProblem(password); msg != "" {
		fail(strings.ToUpper(msg[:1]) + msg[1:] + ".")
		return
	}
	if password != r.PostFormValue("confirm") {
		fail("The two passwords don't match.")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		log.Printf("hash password: %v", err)
		fail("Could not create the account. Ask your admin to check the server log.")
		return
	}

	var acct *account
	err = m.s.store.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM invites WHERE hash = ?", inv.Hash).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return userError("This invite was just used or revoked.")
		}
		if ok, err := accountExists(tx, inv.Username); err != nil {
			return err
		} else if ok {
			return userError(fmt.Sprintf("%s already has an account.", inv.Username))
		}
		// The invite is used up in the same transaction that makes the account.
		if _, err := tx.Exec("DELETE FROM invites WHERE hash = ?", inv.Hash); err != nil {
			return err
		}
		acct = &account{Username: inv.Username, Password: string(hash)}
		_, err := tx.Exec("INSERT INTO accounts (username, password, admin) VALUES (?, ?, 0)", acct.Username, acct.Password)
		return err
	})
	var userErr userError
	if errors.As(err, &userErr) {
		fail(userErr.Error())
		return
	}
	if err == nil {
		err = m.s.auth.setSession(w, acct, m.s.isHTTPS(r))
	}
	if err != nil {
		log.Printf("accept invite: %v", err)
		fail("Could not create the account. Ask your admin to check the server log.")
		return
	}
	m.s.securityEvent(r, "invite used", acct.Username)
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}
