//go:build e2e

// Package e2e runs whole Spark deployments, a remote and the locals that push
// to it, and drives them the way people and the host skills do: HTTP forms,
// the sync API, and spark_client.py posting to a local through SparkRoot's
// connection.json. Each Spark is either a web process or a container from the
// image. It runs only on demand, through run.sh.
package e2e

import (
	"bytes"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite" // the tests read and edit spark.db the way an operator could
)

var (
	webBin = flag.String("web", "", "built web binary: run each Spark as a process")
	image  = flag.String("image", "", "Docker image: run each Spark as a container instead")
)

const (
	clientSrc = "../../collector/spark_client.py" // tests run from web/e2e
	adminPass = "admin-password-long"
	samPass   = "sam-password-long"
	waitLimit = 20 * time.Second
)

// network is the Docker network the containers share, so a local reaches a
// remote by container name.
var network string

func TestMain(m *testing.M) {
	flag.Parse()
	if (*webBin == "") == (*image == "") {
		fmt.Fprintln(os.Stderr, "e2e: pass exactly one of -web or -image (run.sh does this)")
		os.Exit(2)
	}
	if *image != "" {
		network = fmt.Sprintf("spark-e2e-%d", os.Getpid())
		if out, err := exec.Command("docker", "network", "create", network).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: docker network create: %v\n%s", err, out)
			os.Exit(1)
		}
	}
	code := m.Run()
	if network != "" {
		exec.Command("docker", "network", "rm", network).Run()
	}
	os.Exit(code)
}

// spark is one running deployment with its own SparkRoot.
type spark struct {
	t    *testing.T
	name string
	root string // SparkRoot on the host
	url  string // as the test reaches it
	peer string // as other Sparks reach it
	port int
	env  []string

	cmd     *exec.Cmd     // process mode
	out     *bytes.Buffer // process mode
	created bool          // docker mode
}

var sparkCount atomic.Int32

// startSpark starts a Spark and stops it when the test ends. env is extra
// SPARK_* settings, such as the mode and login.
func startSpark(t *testing.T, name string, env ...string) *spark {
	t.Helper()
	s := &spark{t: t, name: name, root: t.TempDir(), port: freePort(t), env: env}
	s.url = fmt.Sprintf("http://127.0.0.1:%d", s.port)
	if *image != "" {
		s.name = fmt.Sprintf("%s-%s-%d", network, name, sparkCount.Add(1))
		s.peer = "http://" + s.name + ":9140"
	} else {
		s.peer = s.url
		s.env = append(s.env, "SPARK_ROOT="+s.root, fmt.Sprintf("SPARK_ADDR=127.0.0.1:%d", s.port))
		// The image's entrypoint puts spark_client.py in SparkRoot; do it here.
		data, err := os.ReadFile(clientSrc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.root, "spark_client.py"), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A local writes this URL into connection.json for the host. In a
	// container the published port is not the one it listens on, so it
	// can't guess; a remote ignores it.
	s.env = append(s.env, "SPARK_LOCAL_URL="+s.url)
	t.Cleanup(s.remove) // runs before t.TempDir removes the root
	s.start()
	return s
}

func startRemote(t *testing.T, name string) *spark {
	return startSpark(t, name, "SPARK_MODE=remote", "SPARK_USERNAME=admin", "SPARK_PASSWORD="+adminPass)
}

func (s *spark) start() {
	s.t.Helper()
	if *image == "" {
		s.out = &bytes.Buffer{}
		s.cmd = exec.Command(*webBin)
		s.cmd.Env = append(hostEnv(), s.env...)
		s.cmd.Stdout, s.cmd.Stderr = s.out, s.out
		if err := s.cmd.Start(); err != nil {
			s.t.Fatal(err)
		}
	} else if !s.created {
		args := []string{"run", "-d", "--name", s.name, "--network", network,
			"-p", fmt.Sprintf("127.0.0.1:%d:9140", s.port),
			"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			"-v", s.root + ":/spark"}
		for _, e := range s.env {
			args = append(args, "-e", e)
		}
		docker(s.t, append(args, *image)...)
		s.created = true
	} else {
		docker(s.t, "start", s.name)
	}
	s.waitReady()
}

func (s *spark) stop() {
	s.t.Helper()
	if *image == "" {
		if s.cmd != nil {
			s.cmd.Process.Kill()
			s.cmd.Wait()
			s.cmd = nil
		}
		return
	}
	docker(s.t, "stop", "-t", "1", s.name)
}

// restart also makes a local pull from its remotes at once.
func (s *spark) restart() {
	s.t.Helper()
	s.stop()
	s.start()
}

func (s *spark) remove() {
	if s.t.Failed() {
		s.t.Logf("--- log of %s ---\n%s", s.name, s.logs())
	}
	if *image == "" {
		s.stop()
	} else if s.created {
		exec.Command("docker", "rm", "-f", s.name).Run()
	}
}

// command runs a web subcommand against this Spark's SparkRoot, the way an
// operator would (`docker exec <name> web ...` with the image), and returns
// its output.
func (s *spark) command(args ...string) string {
	s.t.Helper()
	var cmd *exec.Cmd
	if *image == "" {
		cmd = exec.Command(*webBin, args...)
		cmd.Env = append(hostEnv(), s.env...)
	} else {
		cmd = exec.Command("docker", append([]string{"exec", s.name, "web"}, args...)...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("web %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func (s *spark) logs() string {
	if *image == "" {
		if s.out == nil {
			return ""
		}
		return s.out.String()
	}
	out, _ := exec.Command("docker", "logs", s.name).CombinedOutput()
	return string(out)
}

func (s *spark) waitReady() {
	s.t.Helper()
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		resp, err := http.Get(s.url + "/colors.css")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.t.Fatalf("%s did not come up at %s\n%s", s.name, s.url, s.logs())
}

// client is one browser: its own cookies, and redirects left unfollowed so
// a test can check them.
type client struct {
	t    *testing.T
	base string
	hc   *http.Client
}

type reply struct {
	status   int
	body     string
	location string
}

func (s *spark) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{t: s.t, base: s.url, hc: &http.Client{
		Jar:           jar,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *client) do(req *http.Request) reply {
	c.t.Helper()
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, string(body), resp.Header.Get("Location")}
}

func (c *client) get(path string) reply {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.base+path, nil)
	return c.do(req)
}

// post sends a form as-is, with Origin set as a browser would (empty for none).
func (c *client) post(path string, form url.Values, origin string) reply {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return c.do(req)
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// token loads page and returns its form token.
func (c *client) token(page string) string {
	c.t.Helper()
	r := c.get(page)
	m := csrfRe.FindStringSubmatch(r.body)
	if m == nil {
		c.t.Fatalf("no form token on %s (status %d)", page, r.status)
	}
	return m[1]
}

// submit posts a form the way a browser does from page: with page's token,
// from the same origin.
func (c *client) submit(page, action string, form url.Values) reply {
	c.t.Helper()
	form.Set("csrf", c.token(page))
	return c.post(action, form, c.base)
}

func (c *client) login(user, pass string) {
	c.t.Helper()
	expect(c.t, c.submit("/login", "/login", url.Values{"username": {user}, "password": {pass}}), http.StatusSeeOther, "log in as "+user)
}

func expect(t *testing.T, r reply, status int, what string) {
	t.Helper()
	if r.status != status {
		body := r.body
		if len(body) > 600 {
			body = body[:600] + "…"
		}
		t.Fatalf("%s: got %d, want %d (location %q)\n%s", what, r.status, status, r.location, body)
	}
}

func contains(t *testing.T, r reply, want, what string) {
	t.Helper()
	if !strings.Contains(r.body, want) {
		t.Fatalf("%s: page does not contain %q", what, want)
	}
}

// waitFor retries check until it passes, for things that happen in the
// background, such as a push.
func waitFor(t *testing.T, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still not done after %v: %v", what, waitLimit, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

type fileState struct {
	Priority  string
	Archived  bool
	ArchiveAt *time.Time
}

// openDB opens a Spark's spark.db for the test to read or change by hand. It
// works while Spark runs (the rollback journal and a busy timeout make the
// two take turns) and while it is stopped. The caller closes it.
func openDB(t *testing.T, root string) *sql.DB {
	t.Helper()
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(root, "spark.db"), RawQuery: url.Values{"_pragma": {"busy_timeout(10000)"}}.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

// setArchiveAt sets a file's archive date by hand, standing in for the
// passage of time.
func setArchiveAt(t *testing.T, root, id, at string) {
	t.Helper()
	db := openDB(t, root)
	defer db.Close()
	res, err := db.Exec("UPDATE file_state SET archive_at = ? WHERE id = ?", at, id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("no state for %s", id)
	}
}

// readState returns every file_state row by snapshot id.
func readState(t *testing.T, root string) (map[string]fileState, error) {
	t.Helper()
	db := openDB(t, root)
	defer db.Close()
	rows, err := db.Query("SELECT id, priority, archived, archive_at FROM file_state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	st := map[string]fileState{}
	for rows.Next() {
		var id string
		var f fileState
		var at sql.NullString
		if err := rows.Scan(&id, &f.Priority, &f.Archived, &at); err != nil {
			return nil, err
		}
		if at.Valid {
			parsed, err := time.Parse(time.RFC3339Nano, at.String)
			if err != nil {
				return nil, err
			}
			f.ArchiveAt = &parsed
		}
		st[id] = f
	}
	return st, rows.Err()
}

type remoteConfig struct {
	Name  string
	Types []string // local project types pushed to this remote
}

// readRemotes returns a local's remotes with the types ticked for each.
func readRemotes(t *testing.T, root string) ([]remoteConfig, error) {
	t.Helper()
	db := openDB(t, root)
	defer db.Close()
	rows, err := db.Query("SELECT name FROM remotes ORDER BY position")
	if err != nil {
		return nil, err
	}
	var rcs []remoteConfig
	for rows.Next() {
		var rc remoteConfig
		if err := rows.Scan(&rc.Name); err != nil {
			rows.Close()
			return nil, err
		}
		rcs = append(rcs, rc)
	}
	rows.Close()
	for i := range rcs {
		trows, err := db.Query("SELECT type FROM remote_types WHERE remote = ? ORDER BY type", rcs[i].Name)
		if err != nil {
			return nil, err
		}
		for trows.Next() {
			var typ string
			if err := trows.Scan(&typ); err != nil {
				trows.Close()
				return nil, err
			}
			rcs[i].Types = append(rcs[i].Types, typ)
		}
		trows.Close()
	}
	return rcs, nil
}

// snapshotRow returns nil if the snapshot id is stored in root's spark.db,
// and an error saying so if it is not.
func snapshotRow(t *testing.T, root, id string) error {
	t.Helper()
	db := openDB(t, root)
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM snapshots WHERE id = ?", id).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%s is not stored", id)
	}
	return nil
}

// wipe removes a snapshot and its state from a stopped Spark, standing in for
// a remote that lost its data.
func wipe(t *testing.T, root, id string) {
	t.Helper()
	db := openDB(t, root)
	defer db.Close()
	for _, table := range []string{"snapshots", "file_state", "sync_records", "paths"} {
		if _, err := db.Exec("DELETE FROM "+table+" WHERE id = ?", id); err != nil {
			t.Fatal(err)
		}
	}
}

func fileExists(root, rel string) error {
	_, err := os.Stat(filepath.Join(root, rel))
	return err
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// hostEnv is this process's environment without SPARK_* settings, so the
// host's own Spark config can't leak into a test.
func hostEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SPARK_") {
			env = append(env, e)
		}
	}
	return env
}

func docker(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}
