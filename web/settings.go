package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Settings live in spark.db (store.go). The names below are the old
// Config/*.json files, which the first-start import still reads (import.go).
const (
	scanRootsFile      = "scan_roots.json"
	projectTypesFile   = "project_types.json"
	priorityColorsFile = "priority_colors.json"
)

type projectType struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

var defaultProjectTypes = []projectType{
	{"key-project", "#7c3aed"},  // violet
	{"side-project", "#64748b"}, // slate
	{"experiment", "#db2777"},   // magenta
	{"just-for-fun", "#b8a67e"}, // tan
}

var defaultPriorityColors = map[string]string{
	"1": "#dc2626", // red
	"2": "#f59e0b", // amber
	"3": "#16a34a", // green
	"4": "#0d9488", // teal
	"5": "#2563eb", // blue
}

// Names and colors are written into generated CSS, so both are held to a
// strict shape rather than escaped.
var (
	typeNameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	colorRe    = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

// readProjectTypes returns the project_types rows as stored, in order, valid
// or not.
func readProjectTypes(q queryer) ([]projectType, error) {
	rows, err := q.Query("SELECT name, color FROM project_types ORDER BY position, name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var types []projectType
	for rows.Next() {
		var t projectType
		if err := rows.Scan(&t.Name, &t.Color); err != nil {
			return nil, err
		}
		types = append(types, t)
	}
	return types, rows.Err()
}

// loadProjectTypes returns the valid project types. Bad ones are logged once
// and dropped, so one typo doesn't hide every card.
func (s *server) loadProjectTypes() ([]projectType, error) {
	raw, err := readProjectTypes(s.store.db)
	if err != nil {
		return nil, err
	}
	var types []projectType
	var bad []string
	for _, t := range raw {
		if !typeNameRe.MatchString(t.Name) || !colorRe.MatchString(t.Color) {
			bad = append(bad, fmt.Sprintf("%q %q", t.Name, t.Color))
			continue
		}
		types = append(types, t)
	}
	reportInvalid("project type entries", invalidEntries(bad))
	return types, nil
}

// loadPriorityColors returns a color for each priority 1-5, falling back to
// the default for any that are missing or invalid.
func (s *server) loadPriorityColors() (map[string]string, error) {
	raw := map[string]string{}
	rows, err := s.store.db.Query("SELECT priority, color FROM priority_colors")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, c string
		if err := rows.Scan(&p, &c); err != nil {
			return nil, err
		}
		raw[p] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	colors := map[string]string{}
	var bad []string
	for p, def := range defaultPriorityColors {
		c, ok := raw[p]
		if ok && colorRe.MatchString(c) {
			colors[p] = c
			continue
		}
		if ok {
			bad = append(bad, fmt.Sprintf("%s: %q", p, c))
		}
		colors[p] = def
	}
	sort.Strings(bad)
	reportInvalid("priority color entries", invalidEntries(bad))
	return colors, nil
}

// setMeta stores one meta value, replacing the old one.
func setMeta(x execer, key, value string) error {
	_, err := x.Exec("INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

func invalidEntries(bad []string) error {
	if len(bad) == 0 {
		return nil
	}
	return errors.New(strings.Join(bad, ", "))
}

// writeFileAtomic writes data to path through a temp file and a rename, so a
// reader never sees half a file.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
