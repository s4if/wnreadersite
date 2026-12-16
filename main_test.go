package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeProject creates a minimal project under root: a "{slug}/en" folder
// tree with the given files keyed by "Chapter/name.ext". An empty
// wnreader.toml is written too, because scanProjects only serves folders
// that have one; tests that need a missing config can rename it away.
func writeProject(t *testing.T, root, slug string, files map[string]string) {
	t.Helper()
	for name, contents := range files {
		path := filepath.Join(root, slug, "en", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, slug), 0o755); err != nil {
		t.Fatal(err)
	}
	// An empty wnreader.toml: scanProjects only serves folders that have one.
	if err := os.WriteFile(filepath.Join(root, slug, "wnreader.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// buildServer scans a library root the way main does at startup and returns
// the resulting server.
func buildServer(t *testing.T, root string) *server {
	t.Helper()
	projects, order, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) == 0 {
		t.Fatal("no projects discovered")
	}
	s := &server{
		rootDir:   root,
		siteTitle: "Test Library",
		pagesDir:  "en",
	}
	s.lib.Store(&library{projects: projects, order: order})
	return s
}

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wnreader.toml")

	// A missing file is not an error: zero config, everything falls back.
	if cfg := loadConfig(path); cfg != (config{}) {
		t.Errorf("missing file: loadConfig() = %#v, want zero config", cfg)
	}

	src := `
series = "Re:Monster"
author = "Kanekiru Kogitsu"

ext = ".md"

description = '''
Line one.

Line three with "quotes".
'''
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(path)
	if cfg.Series != "Re:Monster" || cfg.Author != "Kanekiru Kogitsu" || cfg.Ext != ".md" {
		t.Errorf("scalar fields = %#v", cfg)
	}
	if want := "Line one.\n\nLine three with \"quotes\"."; cfg.Description != want {
		t.Errorf("description = %q, want %q", cfg.Description, want)
	}

	// A file that fails to parse is ignored rather than fatal.
	if err := os.WriteFile(path, []byte("series ="), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg := loadConfig(path); cfg != (config{}) {
		t.Errorf("invalid file: loadConfig() = %#v, want zero config", cfg)
	}
}

func TestScanProjectsDiscovery(t *testing.T) {
	root := t.TempDir()

	// Real projects.
	writeProject(t, root, "alpha", map[string]string{"Chapter 1/01.txt": "Alpha One\n"})
	if err := os.WriteFile(filepath.Join(root, "alpha", "wnreader.toml"),
		[]byte("series = \"Alpha Series\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeProject(t, root, "gamma", map[string]string{"c1/01.md": "Gamma One\n"})

	// Not projects: no pages folder, and a plain file in the root.
	if err := os.MkdirAll(filepath.Join(root, "beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A symlinked project folder still counts as a project.
	if err := os.Symlink(filepath.Join(root, "alpha"), filepath.Join(root, "delta")); err != nil {
		t.Skipf("cannot create symlinks on this system: %v", err)
	}

	projects, order, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "delta", "gamma"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if got := projects["alpha"].Title; got != "Alpha Series" {
		t.Errorf("alpha title = %q, want it from wnreader.toml", got)
	}
	if got := projects["gamma"].Title; got != "gamma" {
		t.Errorf("gamma title = %q, want folder-name fallback", got)
	}
	if got := projects["delta"]; got == nil || got.BaseDir != projects["alpha"].BaseDir {
		t.Errorf("delta should resolve to alpha's pages folder, got %#v", got)
	}
}

func TestScanProjectsRequiresConfigFile(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "One\n"})
	configPath := filepath.Join(root, "alpha", "wnreader.toml")

	// With wnreader.toml in place the project is served under its slug.
	_, order, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}

	// Renaming the config away takes the series offline.
	if err := os.Rename(configPath, configPath+".bak"); err != nil {
		t.Fatal(err)
	}
	projects, order, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 0 || len(order) != 0 {
		t.Errorf("projects = %v, order = %v, want none without wnreader.toml", projects, order)
	}

	// Renaming it back brings the series online again, same slug.
	if err := os.Rename(configPath+".bak", configPath); err != nil {
		t.Fatal(err)
	}
	_, order, err = scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestScanProjectsSortsNaturally(t *testing.T) {
	root := t.TempDir()
	for _, slug := range []string{"ch101-ch120", "ch1-ch20", "ch21-ch40"} {
		writeProject(t, root, slug, map[string]string{"c/1.txt": "x\n"})
	}

	_, order, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ch1-ch20", "ch21-ch40", "ch101-ch120"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestScanProjectsSortsBySeriesTitle(t *testing.T) {
	root := t.TempDir()
	// Slugs sort naturally as z < zz < zzz, but series titles reverse that.
	writeProject(t, root, "zzz", map[string]string{"c/1.txt": "x\n"})
	writeProject(t, root, "z", map[string]string{"c/1.txt": "x\n"})
	writeProject(t, root, "zz", map[string]string{"c/1.txt": "x\n"})
	for slug, series := range map[string]string{
		"zzz": "Alpha",
		"z":   "Beta",
		"zz":  "aaa", // case-insensitive: aaa comes before Alpha
	} {
		path := filepath.Join(root, slug, "wnreader.toml")
		if err := os.WriteFile(path, []byte(fmt.Sprintf("series = %q\n", series)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	projects, order, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"zz", "zzz", "z"} // aaa, Alpha, Beta
	if !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
	for _, slug := range want {
		if projects[slug] == nil {
			t.Fatalf("project %q missing", slug)
		}
	}
}

func TestScanProjectsExtPrecedence(t *testing.T) {
	root := t.TempDir()
	// plain uses only .txt files; marked declares ext "md" in its toml.
	writeProject(t, root, "plain", map[string]string{"c/1.txt": "T\n", "c/2.md": "M\n"})
	writeProject(t, root, "marked", map[string]string{"c/1.txt": "T\n", "c/2.md": "M\n"})
	if err := os.WriteFile(filepath.Join(root, "marked", "wnreader.toml"),
		[]byte("ext = \"md\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	projects, _, err := scanProjects(root, "en", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(projects["plain"].Pages); got != 1 {
		t.Errorf("plain pages = %d, want 1 (default .txt)", got)
	}
	if got := len(projects["marked"].Pages); got != 1 {
		t.Errorf("marked pages = %d, want 1 (toml ext .md)", got)
	}

	// A global fallback extension applies only where the toml is silent.
	projects, _, err = scanProjects(root, "en", ".md")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(projects["plain"].Pages); got != 1 {
		t.Errorf("plain pages with .md fallback = %d, want 1", got)
	}
	if got := projects["marked"].FileExt; got != ".md" {
		t.Errorf("marked ext = %q, toml value must beat the global flag", got)
	}
}

// do serves a GET request through the real routing table.
func do(s *server, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
	return rec
}

func TestReloadPicksUpChanges(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "Alpha One\n"})
	s := buildServer(t, root)

	// A series that does not exist yet is not served.
	if body := do(s, "/").Body.String(); strings.Contains(body, "/beta/") {
		t.Error("home lists beta before it exists")
	}

	// Pulling in a new series and a new page in an existing series is
	// picked up by the next reload.
	writeProject(t, root, "beta", map[string]string{"c/1.txt": "Beta One\n"})
	if err := os.WriteFile(filepath.Join(root, "alpha", "en", "c", "2.txt"), []byte("Alpha Two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := s.reload(); err != nil || n != 2 {
		t.Fatalf("reload() = (%d, %v), want (2, nil)", n, err)
	}
	if body := do(s, "/").Body.String(); !strings.Contains(body, `href="/beta/"`) {
		t.Errorf("home does not list the new series after reload:\n%s", body)
	}
	if index := do(s, "/alpha/").Body.String(); !strings.Contains(index, "Alpha Two") {
		t.Errorf("index misses the new page after reload:\n%s", index)
	}
	if response := do(s, "/beta/c/1"); response.Code != 200 {
		t.Errorf("new project page status = %d, want 200", response.Code)
	}

	// Renaming a config away takes the series offline on the next reload.
	if err := os.Rename(filepath.Join(root, "beta", "wnreader.toml"), filepath.Join(root, "beta", "wnreader.toml.bak")); err != nil {
		t.Fatal(err)
	}
	if n, err := s.reload(); err != nil || n != 1 {
		t.Fatalf("reload() after config rename = (%d, %v), want (1, nil)", n, err)
	}
	if body := do(s, "/").Body.String(); strings.Contains(body, "/beta/") {
		t.Errorf("home still lists beta after its config was renamed away:\n%s", body)
	}
}

func TestReloadKeepsStateOnError(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "Alpha One\n"})
	s := buildServer(t, root)

	// Moving the whole root away makes the rescan fail; the server must
	// keep serving the previous snapshot instead of going blank.
	if err := os.Rename(root, root+".gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reload(); err == nil {
		t.Error("reload() with missing root = nil error, want error")
	}
	if code := do(s, "/").Code; code != 200 {
		t.Errorf("home status after failed reload = %d, want 200 (old snapshot kept)", code)
	}

	// Restoring the root makes the same reload succeed again.
	if err := os.Rename(root+".gone", root); err != nil {
		t.Fatal(err)
	}
	if n, err := s.reload(); err != nil || n != 1 {
		t.Errorf("reload() after restore = (%d, %v), want (1, nil)", n, err)
	}
}

func TestAdminReloadEndpoint(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "Alpha One\n"})
	s := buildServer(t, root)
	admin := s.adminRoutes()

	writeProject(t, root, "beta", map[string]string{"c/1.txt": "Beta One\n"})
	rec := httptest.NewRecorder()
	admin.ServeHTTP(rec, httptest.NewRequest("POST", "/reload", nil))
	if rec.Code != 200 {
		t.Fatalf("POST /reload status = %d, want 200", rec.Code)
	}
	if got, want := rec.Body.String(), "reloaded: 2 projects\n"; got != want {
		t.Errorf("POST /reload body = %q, want %q", got, want)
	}

	// The swapped snapshot is immediately visible on the public routes.
	if body := do(s, "/").Body.String(); !strings.Contains(body, `href="/beta/"`) {
		t.Errorf("home does not list beta after POST /reload:\n%s", body)
	}

	// Only POST is accepted.
	rec = httptest.NewRecorder()
	admin.ServeHTTP(rec, httptest.NewRequest("GET", "/reload", nil))
	if rec.Code != 405 {
		t.Errorf("GET /reload status = %d, want 405", rec.Code)
	}
}

// TestLoopbackListenAddr checks that the -admin value is restricted to
// loopback destinations, so the reload endpoint can never be bound to an
// externally reachable interface.
func TestLoopbackListenAddr(t *testing.T) {
	accepted := map[string]string{
		"127.0.0.1:5501": "127.0.0.1:5501",
		"localhost:5501": "127.0.0.1:5501",
		"[::1]:5501":     "[::1]:5501",
		"127.0.0.2:5501": "127.0.0.2:5501",
	}
	for in, want := range accepted {
		got, err := loopbackListenAddr(in)
		if err != nil {
			t.Errorf("loopbackListenAddr(%q) = error %v, want %q", in, err, want)
		} else if got != want {
			t.Errorf("loopbackListenAddr(%q) = %q, want %q", in, got, want)
		}
	}

	rejected := []string{
		"0.0.0.0:5501",        // all interfaces
		"[::]:5501",           // all IPv6 interfaces
		"192.168.1.10:5501",   // LAN address
		"203.0.113.10:5501",   // public address
		"example.com:5501",    // hostname (must not be resolved)
		"wnreader.local:5501", // mDNS hostname
		":5501",               // empty host = all interfaces
		"127.0.0.1",           // missing port
		"",                    // empty
	}
	for _, in := range rejected {
		if got, err := loopbackListenAddr(in); err == nil {
			t.Errorf("loopbackListenAddr(%q) = %q, want error", in, got)
		}
	}
}

// loopbackListener binds an ephemeral loopback port for shutdown tests.
// The cleanup close is a backstop only; serveUntilShutdown owns the listener
// (and closes it) in the tests that use it.
func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// TestGracefulShutdownDrainsInFlightRequest cancels the shutdown context
// while a request is blocked in its handler: shutdown must wait for the
// handler to finish (the client still gets its full response), then close
// both the public and admin listeners and return nil.
func TestGracefulShutdownDrainsInFlightRequest(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		_, _ = w.Write([]byte("done"))
	})}
	ln := loopbackListener(t)
	adminSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("admin"))
	})}
	adminLn := loopbackListener(t)

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- serveUntilShutdown(ctx, srv, ln, adminSrv, adminLn, 5*time.Second) }()

	type result struct {
		status int
		body   string
		err    error
	}
	clientDone := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			clientDone <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		clientDone <- result{status: resp.StatusCode, body: string(b), err: err}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never entered")
	}

	// Trigger shutdown while the handler is blocked: it must not return
	// (or cut the request) until the handler finishes.
	cancel()
	select {
	case err := <-serveDone:
		t.Fatalf("serveUntilShutdown returned %v while a request was in flight", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)

	select {
	case res := <-clientDone:
		if res.err != nil || res.status != http.StatusOK || res.body != "done" {
			t.Errorf("in-flight response = (%d, %q, %v), want (200, \"done\", nil)", res.status, res.body, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request never completed")
	}

	select {
	case err := <-serveDone:
		if err != nil {
			t.Errorf("serveUntilShutdown = %v, want nil after clean drain", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveUntilShutdown never returned after drain")
	}

	for name, addr := range map[string]string{"public": ln.Addr().String(), "admin": adminLn.Addr().String()} {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			t.Errorf("%s listener %s still accepting after shutdown", name, addr)
		}
	}
}

// TestGracefulShutdownWithNoRequests checks the idle path: cancelling with
// nothing in flight (and no admin server) returns nil promptly.
func TestGracefulShutdownWithNoRequests(t *testing.T) {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})}
	ln := loopbackListener(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- serveUntilShutdown(ctx, srv, ln, nil, nil, 5*time.Second) }()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveUntilShutdown = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveUntilShutdown never returned")
	}
}

// TestServeUntilShutdownPublicFailure checks that a public-server failure
// (here: its listener closed before serving starts) is returned to the
// caller and still shuts the admin server down.
func TestServeUntilShutdownPublicFailure(t *testing.T) {
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})}
	ln := loopbackListener(t)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	adminSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})}
	adminLn := loopbackListener(t)

	done := make(chan error, 1)
	go func() {
		done <- serveUntilShutdown(context.Background(), srv, ln, adminSrv, adminLn, 5*time.Second)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serveUntilShutdown = nil, want the public serve error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveUntilShutdown never returned after public failure")
	}

	if conn, err := net.DialTimeout("tcp", adminLn.Addr().String(), time.Second); err == nil {
		_ = conn.Close()
		t.Error("admin listener still accepting after public-server failure")
	}
}

func TestReloadConcurrentWithRequests(t *testing.T) {
	// Run only under -race in CI terms — here it always runs, so the race
	// detector exercises reloads racing with live request handlers.
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "Alpha One\n"})
	s := buildServer(t, root)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			if code := do(s, "/").Code; code != 200 {
				t.Errorf("home status = %d during concurrent reloads, want 200", code)
				return
			}
			if code := do(s, "/alpha/c/1").Code; code != 200 {
				t.Errorf("page status = %d during concurrent reloads, want 200", code)
				return
			}
		}
	}()
	for i := 0; i < 10; i++ {
		writeProject(t, root, fmt.Sprintf("s%d", i), map[string]string{"c/1.txt": "x\n"})
		if n, err := s.reload(); err != nil {
			t.Fatalf("reload() = %v", err)
		} else if n != i+2 {
			t.Fatalf("reload() = %d projects, want %d", n, i+2)
		}
	}
	<-done
}

func TestTruncateDescription(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"short keeps as-is", "Blurb here.", 150, "Blurb here."},
		{"exactly max keeps as-is", strings.Repeat("x", 150), 150, strings.Repeat("x", 150)},
		{"over max gets ellipsis", strings.Repeat("x", 200), 150, strings.Repeat("x", 149) + "…"},
		{"counts runes not bytes", strings.Repeat("あ", 160), 150, strings.Repeat("あ", 149) + "…"},
		{"trims trailing space before ellipsis", "word " + strings.Repeat("x", 200), 150, "word " + strings.Repeat("x", 144) + "…"},
		{"zero max yields empty", "anything", 0, ""},
	}
	for _, c := range cases {
		if got := truncateDescription(c.in, c.max); got != c.want {
			t.Errorf("%s: truncateDescription() = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHandleHomeListsProjects(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"Chapter 1/01.txt": "Alpha One\n"})
	longBlurb := strings.Repeat("a", 300)
	if err := os.WriteFile(filepath.Join(root, "alpha", "wnreader.toml"),
		[]byte("series = \"Alpha Series\"\nauthor = \"Author A\"\ndescription = \""+longBlurb+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeProject(t, root, "gamma", map[string]string{"c1/01.md": "Gamma One\n"})

	s := buildServer(t, root)
	response := do(s, "/")

	if response.Code != 200 {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		`<h1 id="home-title">Test Library</h1>`,
		`href="/alpha/"`, "by Author A",
		`href="/gamma/"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("home missing %q:\n%s", want, body)
		}
	}
	// The home page caps the description; the full text must not appear.
	wantBlurb := strings.Repeat("a", 149) + "…"
	if !strings.Contains(body, wantBlurb) {
		t.Errorf("home missing 150-char blurb")
	}
	if strings.Contains(body, strings.Repeat("a", 150)) {
		t.Error("home shows more than 150 characters of description")
	}
	// The chapter index still shows the full description.
	index := do(s, "/alpha/").Body.String()
	if !strings.Contains(index, longBlurb) {
		t.Error("index should show the full description")
	}
}

func TestProjectIndexAndRedirect(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{
		"Chapter 1/01.txt": "The First Title\nBody\n",
		"Chapter 1/02.txt": "Second\n",
	})
	if err := os.WriteFile(filepath.Join(root, "alpha", "wnreader.toml"),
		[]byte("series = \"Alpha Series\"\nauthor = \"Author A\"\ndescription = \"Blurb here.\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := buildServer(t, root)

	// /{project} redirects to /{project}/.
	response := do(s, "/alpha")
	if response.Code != 301 || response.Header().Get("Location") != "/alpha/" {
		t.Fatalf("redirect = %d %q, want 301 /alpha/", response.Code, response.Header().Get("Location"))
	}
	// An unknown project does not redirect; it is a plain 404.
	response = do(s, "/nope")
	if response.Code != 404 {
		t.Fatalf("unknown project redirect status = %d, want 404", response.Code)
	}

	response = do(s, "/alpha/")
	if response.Code != 200 {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		`<h1 id="index-title">Alpha Series</h1>`,
		"by Author A",
		"Blurb here.",
		`href="/alpha/Chapter%201/01"`,
		`>The First Title</a>`,
		`href="/">← All series</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index missing %q:\n%s", want, body)
		}
	}
}

func TestHandlePagePrevNextScopedToProject(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "aaa", map[string]string{
		"c/1.txt": "A One\n", "c/2.txt": "A Two\n", "c/3.txt": "A Three\n",
	})
	writeProject(t, root, "bbb", map[string]string{
		"c/1.txt": "B One\n", "c/2.txt": "B Two\n", "c/3.txt": "B Three\n",
	})
	s := buildServer(t, root)

	get := func(target string) string {
		response := do(s, target)
		if response.Code != 200 {
			t.Fatalf("%s: status = %d, want 200", target, response.Code)
		}
		return response.Body.String()
	}

	// Middle page of aaa links to its own neighbours only.
	body := get("/aaa/c/2")
	for _, want := range []string{`href="/aaa/c/1"`, `href="/aaa/c/3"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(body, "/bbb/") {
		t.Error("page of aaa links into bbb; prev/next must stay within the project")
	}

	// First page of bbb has no previous pointing at aaa's last page.
	body = get("/bbb/c/1")
	if strings.Contains(body, "/aaa/") {
		t.Error("first page of bbb links into aaa; prev/next must stay within the project")
	}

	// Rendered content and title are present. The <title> and <h1> use the
	// page's extracted title ("B One", its first line), not the filename.
	if !strings.Contains(body, "B One") ||
		!strings.Contains(body, "<title>c · B One — bbb</title>") ||
		!strings.Contains(body, `<h1 id="page-title">c · B One</h1>`) {
		t.Errorf("page body/title wrong:\n%s", body)
	}
}

// TestHandlePageHeadingUsesExtractedTitle checks that a page whose scan
// found no title in its first lines falls back to the filename in the
// <title> and <h1>, exactly as before.
func TestHandlePageHeadingUsesExtractedTitle(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{
		"Chapter 1/01.txt": "The First Title\nBody\n",
		"Chapter 1/02.txt": "\n\n\n\n\nToo Late\n", // title beyond the scan window
	})
	s := buildServer(t, root)

	body := do(s, "/alpha/Chapter%201/01").Body.String()
	for _, want := range []string{
		"<title>Chapter 1 · The First Title — alpha</title>",
		`<h1 id="page-title">Chapter 1 · The First Title</h1>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q:\n%s", want, body)
		}
	}

	body = do(s, "/alpha/Chapter%201/02").Body.String()
	for _, want := range []string{
		"<title>Chapter 1 · 02 — alpha</title>",
		`<h1 id="page-title">Chapter 1 · 02</h1>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fallback page missing %q:\n%s", want, body)
		}
	}
}

func TestHandlePageUnknownProjectAndTraversal(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "One\n"})
	s := buildServer(t, root)

	response := do(s, "/nope/c/1")
	if response.Code != 404 {
		t.Fatalf("unknown project status = %d, want 404", response.Code)
	}

	// A traversal-style folder segment is rejected by safeSegment. The mux
	// would rewrite such a path before routing, so call the handler with the
	// path values set directly — exactly what the mux would pass on.
	req := httptest.NewRequest("GET", "/alpha/x/y", nil)
	req.SetPathValue("project", "alpha")
	req.SetPathValue("folder", "..")
	req.SetPathValue("name", "1")
	response = httptest.NewRecorder()
	s.handlePage(response, req)
	if response.Code != 404 {
		t.Fatalf("traversal status = %d, want 404", response.Code)
	}
}

func TestHandleStyles(t *testing.T) {
	response := httptest.NewRecorder()
	handleStyles(response, httptest.NewRequest("GET", "/styles.css", nil))

	if response.Code != 200 {
		t.Fatalf("handleStyles status = %d, want 200", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Errorf("Content-Type = %q, want CSS", got)
	}
	if !strings.Contains(response.Body.String(), "@media (max-width: 40rem)") {
		t.Error("embedded stylesheet does not contain the responsive rules")
	}
}

func TestEmbeddedPicoStyles(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "One\n"})
	s := buildServer(t, root)

	home := do(s, "/").Body.String()
	if !strings.Contains(home, `href="/pico.classless.min.css"`) || strings.Contains(home, "cdn.jsdelivr.net") {
		t.Errorf("home does not use the local Pico stylesheet: %s", home)
	}

	response := do(s, "/pico.classless.min.css")
	if response.Code != 200 {
		t.Fatalf("Pico CSS status = %d, want 200", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Errorf("Pico CSS Content-Type = %q", got)
	}
	css, err := webAssets.ReadFile("templates/pico.classless.min.css")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(response.Body.Bytes(), css) {
		t.Error("Pico route does not serve the embedded stylesheet")
	}

	secured := httptest.NewRecorder()
	securityHeaders(s.routes()).ServeHTTP(secured, httptest.NewRequest("GET", "/", nil))
	if got := secured.Header().Get("Content-Security-Policy"); strings.Contains(got, "cdn.jsdelivr.net") || strings.Contains(got, "fonts.googleapis.com") {
		t.Errorf("CSP still allows third-party styles: %q", got)
	}

	script := do(s, "/reader.js")
	if script.Code != 200 {
		t.Fatalf("reader.js status = %d, want 200", script.Code)
	}
	if got := script.Header().Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Errorf("reader.js Content-Type = %q", got)
	}
	js, err := webAssets.ReadFile("templates/reader.js")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(script.Body.Bytes(), js) {
		t.Error("reader.js route does not serve the embedded script")
	}
}

func TestScanPagesUsesFirstNonEmptyLineAsTitle(t *testing.T) {
	baseDir := t.TempDir()
	chapterDir := filepath.Join(baseDir, "Chapter 1")
	if err := os.Mkdir(chapterDir, 0o755); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"01.txt":  "\n  \nThe First Title\nBody\n",
		"02.txt":  "\ufeffBOM Title\nBody\n",
		"03.txt":  "\n\n\n\n\nToo Late\n",
		"skip.md": "Not included\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(chapterDir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := scanPages(baseDir, ".txt")
	want := []pageRef{
		{Folder: "Chapter 1", Name: "01", Title: "The First Title"},
		{Folder: "Chapter 1", Name: "02", Title: "BOM Title"},
		{Folder: "Chapter 1", Name: "03", Title: "03"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scanPages() = %#v, want %#v", got, want)
	}
}

func TestScanPagesSortsNaturally(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "series", map[string]string{
		"ch1-ch20/1.txt":    "one\n",
		"ch1-ch20/2.txt":    "two\n",
		"ch1-ch20/10.txt":   "ten\n",
		"ch21-ch40/1.txt":   "twenty one\n",
		"ch101-ch120/1.txt": "hundred one\n",
	})

	got := scanPages(filepath.Join(root, "series", "en"), ".txt")
	var folders []string
	var names []string
	for _, p := range got {
		if len(folders) == 0 || folders[len(folders)-1] != p.Folder {
			folders = append(folders, p.Folder)
		}
		if p.Folder == "ch1-ch20" {
			names = append(names, p.Name)
		}
	}

	wantFolders := []string{"ch1-ch20", "ch21-ch40", "ch101-ch120"}
	if !reflect.DeepEqual(folders, wantFolders) {
		t.Errorf("folder order = %v, want %v", folders, wantFolders)
	}
	wantNames := []string{"1", "2", "10"}
	if !reflect.DeepEqual(names, wantNames) {
		t.Errorf("page order = %v, want %v", names, wantNames)
	}
}

// renderMarkdown runs the same preprocessing + conversion pipeline as
// handlePage: quote escaping, hard-break injection, then parse and render.
func renderMarkdown(t *testing.T, src string) string {
	t.Helper()
	cooked := hardBreakAll(escapeBoardQuotes([]byte(src)))
	doc := mdParser.Parse(cooked)
	var buf bytes.Buffer
	if err := mdRenderer.Render(&buf, cooked, doc); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// TestMarkdownPreprocessing checks the preprocessing passes applied before
// markdown conversion: single newlines must become hard breaks so prose
// without blank lines keeps its line structure, blank lines must still
// separate paragraphs, and '>' must stay literal text instead of becoming
// a blockquote.
func TestMarkdownPreprocessing(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "single newlines become br",
			src:  "line one\nline two\nline three\n",
			want: "<p>line one<br>\nline two<br>\nline three</p>\n",
		},
		{
			name: "blank lines still separate paragraphs",
			src:  "para A line1\npara A line2\n\npara B line1\npara B line2\n",
			want: "<p>para A line1<br>\npara A line2</p>\n<p>para B line1<br>\npara B line2</p>\n",
		},
		{
			name: "board quotes stay literal text",
			src:  ">>1 quoted line\nnext line\n",
			want: "<p>&gt;&gt;1 quoted line<br>\nnext line</p>\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := renderMarkdown(t, tt.src); got != tt.want {
				t.Errorf("render = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestProjectIndexAccordionState checks that chapter groups render as
// native <details> accordions and that only the newest group (last in
// reading order) starts expanded.
func TestProjectIndexAccordionState(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{
		"Chapter 1/01.txt": "One\n",
		"Chapter 2/01.txt": "Two\n",
	})
	s := buildServer(t, root)

	response := do(s, "/alpha/")
	if response.Code != 200 {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	body := response.Body.String()

	const closedTag = `<details class="chapter-group">`
	const openTag = `<details class="chapter-group" open>`
	if n := strings.Count(body, closedTag); n != 1 {
		t.Errorf("folded groups = %d, want 1:\n%s", n, body)
	}
	if n := strings.Count(body, openTag); n != 1 {
		t.Errorf("expanded groups = %d, want 1:\n%s", n, body)
	}

	// The expanded group must be the latest one, not the first.
	open := strings.Index(body, openTag)
	first := strings.Index(body, "Chapter 1")
	latest := strings.Index(body, "Chapter 2")
	if open < 0 || open < first || open > latest {
		t.Errorf("expanded accordion is not the latest group (open at %d, Chapter 1 at %d, Chapter 2 at %d)", open, first, latest)
	}
}

func TestPagesLabel(t *testing.T) {
	cases := map[int]string{0: "0 pages", 1: "1 page", 2: "2 pages", 21: "21 pages"}
	for n, want := range cases {
		if got := pagesLabel(n); got != want {
			t.Errorf("pagesLabel(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestUnsetAuthorDescriptionOmitted checks that a series without author or
// description shows neither a byline nor a blurb (no "-" placeholders), and
// that a single page is counted as "1 page" on both listings.
func TestUnsetAuthorDescriptionOmitted(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "One\n"})
	s := buildServer(t, root)

	for name, target := range map[string]string{"home": "/", "index": "/alpha/"} {
		body := do(s, target).Body.String()
		if strings.Contains(body, "series-byline") || strings.Contains(body, "series-description") {
			t.Errorf("%s shows a byline/blurb for unset author/description:\n%s", name, body)
		}
		if !strings.Contains(body, "1 page") || strings.Contains(body, "1 pages") {
			t.Errorf("%s does not use singular \"1 page\":\n%s", name, body)
		}
	}
}

// TestNotFoundIsStyled checks that unknown projects/pages and unmatched
// paths render the styled 404 page (site chrome, way home, HTML) instead of
// net/http's plain-text default, and that pages carry an inline favicon so
// browsers stop requesting /favicon.ico.
func TestNotFoundIsStyled(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "One\n"})
	s := buildServer(t, root)

	for _, target := range []string{"/nope", "/nope/c/1", "/alpha/c/missing", "/alpha/c/1/extra"} {
		response := do(s, target)
		if response.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", target, response.Code)
			continue
		}
		body := response.Body.String()
		for _, want := range []string{"Page not found", `class="site-header"`, `href="/"`, `rel="icon"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: styled 404 missing %q:\n%s", target, want, body)
			}
		}
		if got := response.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("%s: Content-Type = %q, want HTML", target, got)
		}
	}
}

// TestReaderScriptOnlyOnPages checks the keyboard-navigation script is
// loaded on chapter pages only, not on the home or chapter index.
func TestReaderScriptOnlyOnPages(t *testing.T) {
	root := t.TempDir()
	writeProject(t, root, "alpha", map[string]string{"c/1.txt": "One\n"})
	s := buildServer(t, root)

	for _, target := range []string{"/", "/alpha/"} {
		if body := do(s, target).Body.String(); strings.Contains(body, "/reader.js") {
			t.Errorf("%s loads reader.js but has no chapter navigation:\n%s", target, body)
		}
	}
	if body := do(s, "/alpha/c/1").Body.String(); !strings.Contains(body, `<script src="/reader.js" defer></script>`) {
		t.Errorf("chapter page does not load reader.js:\n%s", body)
	}
}
