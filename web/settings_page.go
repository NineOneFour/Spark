package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// newCSRFToken returns a random token for this process, the form token when
// login is off and there is no account to tie one to. Every form carries a
// token, so another site can't post to the page.
func newCSRFToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("csrf token: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// checkPost rejects cross-site form posts: by the browser's Sec-Fetch-Site or
// Origin header when present, and always by the form token.
func (s *server) checkPost(r *http.Request) bool {
	if s.crossSite(r) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(s.csrfToken(viewer(r)))) == 1
}

// crossSite reports a post the browser says came from another site.
func (s *server) crossSite(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return true
	}
	origin := r.Header.Get("Origin")
	return origin != "" && !s.sameOrigin(r, origin)
}

// csrfToken is the form token for a viewer. With login on it is derived from
// the account, so one person on a remote can't learn another's token, and a
// password change replaces it. It also survives a restart.
func (s *server) csrfToken(v *account) string {
	if v == nil || s.auth == nil {
		return s.csrf
	}
	mac := hmac.New(sha256.New, s.auth.key)
	mac.Write([]byte("csrf\x00" + v.Username + "\x00" + passwordTag(v)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

type priorityColor struct {
	Priority string
	Color    string
}

func (s *server) settings(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, http.StatusOK, "", nil)
}

// renderSettings shows the settings page. extra carries one-time values to
// show, such as a new invite link.
func (s *server) renderSettings(w http.ResponseWriter, r *http.Request, status int, errMsg string, extra map[string]any) {
	v := viewer(r)
	data := map[string]any{
		"Title": "Settings · Spark",
		"Error": errMsg,
	}
	if msg, ok := settingsNotices[r.URL.Query().Get("notice")]; ok {
		data["Notice"] = msg
	}
	if s.mode.canEditSettings(v) {
		types, err := s.loadProjectTypes()
		if err != nil {
			log.Printf("load project types: %v", err)
		}
		colors, err := s.loadPriorityColors()
		if err != nil {
			log.Printf("load priority colors: %v", err)
			colors = defaultPriorityColors
		}
		var priorities []priorityColor
		for p := 1; p <= 5; p++ {
			priorities = append(priorities, priorityColor{strconv.Itoa(p), colors[strconv.Itoa(p)]})
		}
		data["Types"], data["Priorities"] = types, priorities
		data["EditSettings"] = true
	}

	// Archived files are hidden everywhere else, so this is the only way
	// back to them.
	projects, err := s.loadProjects()
	if err != nil {
		log.Printf("load projects: %v", err)
	}
	var archived []*Project
	for _, p := range projects {
		if p.Archived && s.mode.canEdit(v, p) {
			archived = append(archived, p)
		}
	}
	data["Archived"] = archived

	s.mode.settingsData(r, v, data)
	for k, val := range extra {
		data[k] = val
	}
	s.render(w, r, status, "settings", data)
}

// updateSettings wraps a settings change: it checks the post and the
// viewer's right to change shared settings, and either redirects back to the
// page or shows the error there. A change writes through store.tx, so it
// lands whole or not at all.
func (s *server) updateSettings(change func(r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkPost(r) {
			http.Error(w, "This form has expired. Reload the settings page and try again.", http.StatusForbidden)
			return
		}
		if !s.mode.canEditSettings(viewer(r)) {
			http.Error(w, "Only an admin can change this.", http.StatusForbidden)
			return
		}
		err := change(r)

		var userErr userError
		var notice settingsNotice
		switch {
		case errors.As(err, &notice):
			http.Redirect(w, r, "/settings?notice="+string(notice), http.StatusSeeOther)
		case errors.As(err, &userErr):
			s.renderSettings(w, r, http.StatusBadRequest, userErr.Error(), nil)
		case err != nil:
			log.Printf("save settings: %v", err)
			s.renderSettings(w, r, http.StatusInternalServerError, "Could not save the settings. Check the server log.", nil)
		default:
			http.Redirect(w, r, "/settings", http.StatusSeeOther)
		}
	}
}

// settingsNotice is returned by a settings change that worked and wants the
// page to say so: the redirect carries its code, which names one of the fixed
// messages in settingsNotices. Nothing typed or secret goes in the URL.
type settingsNotice string

func (e settingsNotice) Error() string { return settingsNotices[string(e)] }

const noticeKeyReplaced settingsNotice = "key-replaced"

var settingsNotices = map[string]string{
	string(noticeKeyReplaced): "The skill key was replaced and connection.json was rewritten. The skills read the new key on their next run; the old key no longer works.",
}

// userError is a problem with what was typed into a form, shown on the page.
type userError string

func (e userError) Error() string { return string(e) }

func (s *server) changeProjectTypes(r *http.Request) error {
	name := strings.TrimSpace(r.PostFormValue("name"))
	color := strings.ToLower(r.PostFormValue("color"))
	action := r.PostFormValue("action")

	// Work on the rows as stored, so entries the page can't show (invalid
	// ones) are kept for the user to fix rather than silently lost.
	return s.store.tx(func(tx *sql.Tx) error {
		types, err := readProjectTypes(tx)
		if err != nil {
			return err
		}
		exists := slices.ContainsFunc(types, func(t projectType) bool { return t.Name == name })

		switch action {
		case "add", "save":
			if action == "add" {
				if !typeNameRe.MatchString(name) {
					return userError("A type name uses lowercase letters and digits, with words joined by hyphens, like client-work.")
				}
				if exists {
					return userError(fmt.Sprintf("%s already exists.", name))
				}
			} else if !exists {
				return userError(fmt.Sprintf("%s no longer exists.", name))
			}
			if !colorRe.MatchString(color) {
				return userError("Pick a color.")
			}
			if action == "add" {
				_, err = tx.Exec("INSERT INTO project_types (name, color, position) VALUES (?, ?, (SELECT COALESCE(MAX(position), -1) + 1 FROM project_types))", name, color)
			} else {
				_, err = tx.Exec("UPDATE project_types SET color = ? WHERE name = ?", color, name)
			}
		case "remove":
			_, err = tx.Exec("DELETE FROM project_types WHERE name = ?", name)
		default:
			return userError("Unknown action.")
		}
		return err
	})
}

func (s *server) changePriorityColors(r *http.Request) error {
	colors := map[string]string{}
	for p := range defaultPriorityColors {
		c := strings.ToLower(r.PostFormValue("color-" + p))
		if !colorRe.MatchString(c) {
			return userError(fmt.Sprintf("Pick a color for priority %s.", p))
		}
		colors[p] = c
	}
	return s.store.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM priority_colors"); err != nil {
			return err
		}
		return insertPriorityColors(tx, colors)
	})
}
