// wnreadersite — serve a library of translated works as styled HTML pages.
//
// A self-contained translation reader:
//
//	routes:  /                           project list (the library home)
//	         /{project}/                  chapter index of one series
//	         /{project}/{folder}/{name}   rendered page ({project}/{dir}/{folder}/{name}{ext})
//	config:  {root}/{project}/wnreader.toml  per-series settings file and serve
//	                                      marker: a project is only served
//	                                      while this file exists (rename it
//	                                      away to take a series offline);
//	                                      missing keys keep their defaults
//	run:     ./wnreadersite [-title "…"] [-port 5500] [-addr 0.0.0.0] [-dir en] [-ext .txt] [-rootdir /path] [-admin 127.0.0.1:5501]
//	reload:  the library is re-scanned on SIGHUP (systemctl reload) or on a
//	        local POST /reload to the loopback-only admin listener
//	        (-admin, default 127.0.0.1:5501, "" disables) — e.g. from a git
//	        post-merge hook after pulling new chapters. A failed rescan
//	        keeps serving the previous snapshot.
//	stop:    SIGINT/SIGTERM shut both listeners down gracefully, draining
//	        in-flight requests for up to shutdownTimeout before exiting,
//	        so a restart never cuts a page load in progress.
//
// The library root is the directory holding the project folders, set with
// -rootdir (default: the folder containing the executable). Every direct
// subdirectory of it that contains a pages folder (default "en") and a
// wnreader.toml is served as a project. The library is scanned at startup;
// added or changed projects, pages, and config files are picked up by the
// reload triggers described above, without a restart.
package main

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
	goldmarkhtml "github.com/yuin/goldmark/v2/renderer/html"
)

type pageRef struct {
	Folder string
	Name   string
	Title  string
}

type chapter struct {
	Folder string
	Pages  []pageRef
}

// project is one translation work discovered under the library root. All of
// its state — config, page list, chapter grouping — is resolved in one scan
// and served read-only until the next scan replaces the whole snapshot.
type project struct {
	Slug        string // directory name under the library root, used in URLs
	Title       string // series title: "series" in wnreader.toml, else the slug
	Author      string // series author shown on the index; "" when unknown (omitted)
	Description string // full series blurb shown on the index; "" when unset (omitted)
	Blurb       string // description capped at blurbMax characters, for the home page listing
	FileExt     string // extension of translated files, including the dot
	BaseDir     string // absolute, symlink-resolved path of the pages folder
	Pages       []pageRef
	Chapters    []chapter
}

type viewData struct {
	Title        string        // full <title> text
	SiteTitle    string        // library title shown in the header
	ProjectSlug  string        // project directory name; "" on the home page
	Author       string        // series author shown on the index; "" omits the byline
	Description  string        // series blurb shown on the index; "" omits it
	H1           string        // card heading (page only)
	Body         template.HTML // rendered markdown (page only)
	Prev         *pageRef
	Next         *pageRef
	Chapters     []chapter  // index only
	LatestFolder string     // index only: newest chapter group, rendered open
	Projects     []*project // home only
}

// webAssets are compiled into the executable at build time, including the
// vendored Pico CSS v2.1.1 stylesheet. Chapter text remains external.
//
//go:embed templates/*.html templates/*.css templates/*.js templates/pico.LICENSE.md
var webAssets embed.FS

var tmplFuncs = template.FuncMap{"esc": url.PathEscape, "pagesLabel": pagesLabel}

// pagesLabel renders a page count with correct pluralization ("1 page",
// "0 pages", "2 pages") for the home and chapter-index listings.
func pagesLabel(n int) string {
	if n == 1 {
		return "1 page"
	}
	return fmt.Sprintf("%d pages", n)
}

var homeTmpl = template.Must(template.New("base.html").Funcs(tmplFuncs).ParseFS(
	webAssets, "templates/base.html", "templates/home.html",
))
var indexTmpl = template.Must(template.New("base.html").Funcs(tmplFuncs).ParseFS(
	webAssets, "templates/base.html", "templates/index.html",
))
var pageTmpl = template.Must(template.New("base.html").Funcs(tmplFuncs).ParseFS(
	webAssets, "templates/base.html", "templates/page.html",
))
var notFoundTmpl = template.Must(template.New("base.html").Funcs(tmplFuncs).ParseFS(
	webAssets, "templates/base.html", "templates/404.html",
))

// markdown converter — extensions mirror python-markdown's "extra"
// (tables, fenced code, footnotes, definition lists) plus a few GFM niceties.
// goldmark v2 splits extensions into a parser half and an HTML renderer half;
// WithUnsafe passes raw HTML through, matching python-markdown's behaviour.
// Chapter files are fully trusted operator content (the operator's own
// translations), so raw HTML is rendered as written and deliberately not
// sanitized; never serve files from an untrusted source through this.
var mdParser = parser.New(
	parser.WithExtensions(
		extension.TableParser,
		extension.StrikethroughParser,
		extension.TaskListItemParser,
		extension.LinkifyParser, // parser-only: renders via the ast.AutoLink renderer
		extension.FootnoteParser,
		extension.DefinitionListParser,
	),
)
var mdRenderer = goldmarkhtml.New(
	goldmarkhtml.WithUnsafe(),
	goldmarkhtml.WithExtensions(
		extension.TableHTMLRenderer,
		extension.StrikethroughHTMLRenderer,
		extension.TaskListItemHTMLRenderer,
		extension.FootnoteHTMLRenderer,
		extension.DefinitionListHTMLRenderer,
	),
)

// escapeBoardQuotes replaces every '>' with the HTML entity "&gt;" before the
// text reaches the markdown converter.
//
// Translated board/forum chapters use '>' to mimic the quote symbol of the
// source site (e.g. ">>1" post references), which markdown would otherwise
// turn into <blockquote>s; the entity keeps the '>' visible as literal text.
// The translated files contain no raw HTML, so a global replace is safe.
func escapeBoardQuotes(src []byte) []byte {
	return bytes.ReplaceAll(src, []byte(">"), []byte("&gt;"))
}

// hardBreakAll appends two spaces to the end of every line so that each
// single newline renders as a hard line break (<br>) instead of a soft
// break (which browsers display as a plain space).
//
// The source files are prose, not proper markdown: paragraphs are separated
// by single newlines, so without this every paragraph collapses into one
// <p>. Lines that are blank apart from the injected spaces are still blank
// per CommonMark, so blank-line paragraph breaks are unaffected.
func hardBreakAll(src []byte) []byte {
	return bytes.ReplaceAll(src, []byte("\n"), []byte("  \n"))
}

// library is one immutable snapshot of the whole collection, replaced whole
// on every scan. Handlers load the current pointer once per request, so they
// always see a consistent (projects, order) pair without locking.
type library struct {
	projects map[string]*project
	order    []string // project slugs in sorted order for stable listings
}

// server holds the library state. The initial scan happens at startup;
// afterwards SIGHUP or the loopback reload endpoint swap in fresh snapshots
// (see reload).
type server struct {
	rootDir     string // absolute path of the library root (-rootdir, else the executable's folder)
	siteTitle   string // library title shown on the home page
	pagesDir    string // pages subfolder each project must contain (-dir)
	extFallback string // fallback extension for translated files (-ext)
	lib         atomic.Pointer[library]
	reloadMu    sync.Mutex // serializes rescans so snapshots never publish out of order
}

// config holds the per-project settings from a project's wnreader.toml (the
// file must exist for the project to be served, but may be empty). Fields
// left empty mean "unset"; scanProjects resolves them
// against the global flags and built-in defaults with the precedence
// project toml > global flag > built-in default.
type config struct {
	Series      string `toml:"series"`
	Description string `toml:"description"`
	Author      string `toml:"author"`
	Ext         string `toml:"ext"`
}

// loadConfig reads a project's TOML file. A missing file is not an error: the
// zero config is returned so every setting falls back to its default.
// (Existence of the file decides service in scanProjects, not here.) A file
// that fails to parse is reported (with the offending line and column) and
// likewise ignored, so a broken config never prevents the app from starting.
func loadConfig(path string) config {
	var cfg config
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("wnreadersite: reading %s: %v", path, err)
		}
		return cfg
	}
	if err := toml.Unmarshal(raw, &cfg); err != nil {
		var perr toml.ParseError
		if errors.As(err, &perr) {
			log.Printf("wnreadersite: parsing %s:\n%s\n(ignoring the file, using defaults)", path, perr.ErrorWithPosition())
		} else {
			log.Printf("wnreadersite: parsing %s: %v (ignoring the file, using defaults)", path, err)
		}
		return config{}
	}
	cfg.Series = strings.TrimSpace(cfg.Series)
	cfg.Description = strings.TrimSpace(cfg.Description)
	cfg.Author = strings.TrimSpace(cfg.Author)
	cfg.Ext = strings.TrimSpace(cfg.Ext)
	log.Printf("wnreadersite: loaded %s", path)
	return cfg
}

const titleScanLines = 5

// blurbMax is the character cap for series descriptions on the home page.
const blurbMax = 150

// truncateDescription caps a blurb at max characters for compact listings.
// It counts runes, not bytes, so multi-byte text is never cut mid-character;
// when it shortens, the last character becomes an ellipsis, so the result
// never exceeds max characters.
func truncateDescription(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max-1])) + "…"
}

// fileTitle returns the first non-empty line among the first titleScanLines
// lines. An empty result tells the caller to fall back to the filename.
func fileTitle(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for line := 0; line < titleScanLines && scanner.Scan(); line++ {
		text := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if text != "" {
			return text
		}
	}
	if err := scanner.Err(); err != nil {
		return ""
	}
	return ""
}

// naturalLess reports whether a sorts before b in human order: runs of
// digits compare by numeric value (so "ch21" comes before "ch101") while
// everything else compares bytewise. Equal numeric runs fall back to a plain
// string comparison, keeping the order deterministic when names differ only
// in leading zeros ("01" vs "1").
func naturalLess(a, b string) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isASCIIDigit(a[i]) && isASCIIDigit(b[j]) {
			startA, startB := i, j
			for i < len(a) && isASCIIDigit(a[i]) {
				i++
			}
			for j < len(b) && isASCIIDigit(b[j]) {
				j++
			}
			numA := strings.TrimLeft(a[startA:i], "0")
			numB := strings.TrimLeft(b[startB:j], "0")
			if len(numA) != len(numB) {
				return len(numA) < len(numB)
			}
			if numA != numB {
				return numA < numB
			}
			continue
		}
		if a[i] != b[j] {
			return a[i] < b[j]
		}
		i++
		j++
	}
	if i < len(a) || j < len(b) {
		return i == len(a)
	}
	return a < b
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// scanPages returns every (folder, name, title) tuple for files with the
// given extension under baseDir, sorted in natural (numeric-aware) order so
// chapter folders like ch21-ch40 come before ch101-ch120. Titles come from
// the first non-empty line in the first five lines and fall back to the
// filename.
func scanPages(baseDir, fileExt string) []pageRef {
	var pages []pageRef
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return pages
	}
	sort.Slice(entries, func(i, j int) bool { return naturalLess(entries[i].Name(), entries[j].Name()) })
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(baseDir, e.Name()))
		if err != nil {
			continue
		}
		names := make([]string, 0, len(files))
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(f.Name(), fileExt) {
				names = append(names, strings.TrimSuffix(f.Name(), fileExt))
			}
		}
		sort.Slice(names, func(i, j int) bool { return naturalLess(names[i], names[j]) })
		for _, n := range names {
			title := fileTitle(filepath.Join(baseDir, e.Name(), n+fileExt))
			if title == "" {
				title = n
			}
			pages = append(pages, pageRef{Folder: e.Name(), Name: n, Title: title})
		}
	}
	return pages
}

// groupChapters groups a sorted page list into chapters by folder, keeping
// first-appearance order (the input is sorted by folder, then name).
func groupChapters(pages []pageRef) []chapter {
	byFolder := map[string]*chapter{}
	var order []string
	for _, p := range pages {
		c, ok := byFolder[p.Folder]
		if !ok {
			c = &chapter{Folder: p.Folder}
			byFolder[p.Folder] = c
			order = append(order, p.Folder)
		}
		c.Pages = append(c.Pages, p)
	}
	chapters := make([]chapter, len(order))
	for i, f := range order {
		chapters[i] = *byFolder[f]
	}
	return chapters
}

// scanProjects walks the library root once at startup and loads every direct
// subdirectory that contains a pages folder and a wnreader.toml as a
// project. Symlinked project folders are followed; entries that are not
// projects (plain files, or directories without a pages folder) are skipped
// silently so the root can also hold the executable and unrelated files.
// The wnreader.toml file is the serve switch: a folder without one is
// logged and skipped, so renaming the file away takes a series offline.
// Per-project problems are
// logged and skipped; only a broken root is an error.
func scanProjects(root, pagesDir, extFallback string) (map[string]*project, []string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, err
	}
	projects := make(map[string]*project)
	var order []string
	for _, e := range entries {
		dirPath := filepath.Join(root, e.Name())
		// os.Stat follows symlinks, so a linked project folder still counts
		// and plain files (the binary, notes, …) fail the directory check.
		if st, err := os.Stat(dirPath); err != nil || !st.IsDir() {
			continue
		}
		baseDir := filepath.Join(dirPath, pagesDir)
		if st, err := os.Stat(baseDir); err != nil || !st.IsDir() {
			continue // no pages folder: not a project
		}
		// Resolve once so per-request symlink checks can compare prefixes.
		if resolved, err := filepath.EvalSymlinks(baseDir); err == nil {
			baseDir = resolved
		} else {
			log.Printf("wnreadersite: resolving %s: %v (skipping project)", baseDir, err)
			continue
		}

		slug := e.Name()
		configPath := filepath.Join(dirPath, "wnreader.toml")
		if _, err := os.Stat(configPath); err != nil {
			log.Printf("wnreadersite: %s: no wnreader.toml (not serving)", slug)
			continue
		}
		cfg := loadConfig(configPath)
		fileExt, err := normalizeExtension(firstNonEmpty(cfg.Ext, extFallback, ".txt"))
		if err != nil {
			log.Printf("wnreadersite: %s: %v (skipping project)", slug, err)
			continue
		}
		pages := scanPages(baseDir, fileExt)
		// Author and description stay empty when unset so the templates
		// omit the byline/blurb instead of showing a placeholder.
		projects[slug] = &project{
			Slug:        slug,
			Title:       firstNonEmpty(cfg.Series, slug),
			Author:      cfg.Author,
			Description: cfg.Description,
			Blurb:       truncateDescription(cfg.Description, blurbMax),
			FileExt:     fileExt,
			BaseDir:     baseDir,
			Pages:       pages,
			Chapters:    groupChapters(pages),
		}
		order = append(order, slug)
	}
	// Home page order follows the series title shown there, not the raw
	// directory name. Titles compare case-insensitively in natural order;
	// raw titles then slugs break ties so the listing stays deterministic.
	sort.Slice(order, func(i, j int) bool {
		ti, tj := projects[order[i]].Title, projects[order[j]].Title
		if li, lj := strings.ToLower(ti), strings.ToLower(tj); li != lj {
			return naturalLess(li, lj)
		}
		if ti != tj {
			return ti < tj
		}
		return naturalLess(order[i], order[j])
	})
	return projects, order, nil
}

// reload re-scans the library root and atomically swaps in the resulting
// snapshot. Rescans are serialized: a slow scan overlapped by a newer one
// can never publish an out-of-order library. A failed scan returns an error
// and keeps the current snapshot (the site keeps serving the old content
// instead of going blank); an empty scan is accepted, matching the
// documented rule that a series without a wnreader.toml is offline.
// Returns the number of projects now served.
func (s *server) reload() (int, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	projects, order, err := scanProjects(s.rootDir, s.pagesDir, s.extFallback)
	if err != nil {
		return 0, fmt.Errorf("re-scanning %s: %w (keeping the previous library)", s.rootDir, err)
	}
	s.lib.Store(&library{projects: projects, order: order})
	return len(projects), nil
}

// watchSIGHUP re-scans the library on every SIGHUP, so `systemctl reload`
// (ExecReload sends SIGHUP to the main process) picks up pulled content
// without a restart. signal.Notify coalesces bursts while the loop body is
// running, and reload serializes the rest, so overlapping signals collapse
// into at most one queued rescan.
func (s *server) watchSIGHUP() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	for range ch {
		if n, err := s.reload(); err != nil {
			log.Printf("wnreadersite: SIGHUP: %v", err)
		} else {
			log.Printf("wnreadersite: SIGHUP: serving %d projects", n)
		}
	}
}

// loopbackListenAddr validates an -admin value and returns the address to
// bind. Only loopback destinations are accepted — an IP literal for which
// IsLoopback reports true (127.0.0.1, ::1, …) or "localhost" (normalized to
// 127.0.0.1) — so the unauthenticated reload endpoint can never be bound to
// a reachable interface by configuration mistake. Hostnames other than
// localhost are rejected rather than resolved: resolution could return a
// non-loopback address, and there is no local-only reason to allow them.
func loopbackListenAddr(admin string) (string, error) {
	host, port, err := net.SplitHostPort(admin)
	if err != nil {
		return "", fmt.Errorf("invalid -admin address %q: %w", admin, err)
	}
	if strings.EqualFold(host, "localhost") {
		return net.JoinHostPort("127.0.0.1", port), nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", fmt.Errorf("-admin %q: only loopback addresses are allowed (use 127.0.0.1:%s)", admin, port)
	}
	if !ip.IsLoopback() {
		return "", fmt.Errorf("-admin %q: %s is not a loopback address; the reload endpoint is local-only (use 127.0.0.1:%s)", admin, ip, port)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

// adminRoutes builds the routing table for the loopback-only admin
// listener. It is a separate listener from the public one so the reload
// route can never be reached through a reverse proxy: a proxy on the same
// host connects from 127.0.0.1, which would make an address check on the
// main listener meaningless. Binding is restricted to loopback by
// loopbackListenAddr, so no other device can reach it. A local user poking
// /reload is harmless — rescans are read-only, cheap, and serialized.
func (s *server) adminRoutes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, _ *http.Request) {
		n, err := s.reload()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "reloaded: %d projects\n", n)
	})
	return mux
}

func handleStyles(w http.ResponseWriter, _ *http.Request) {
	serveEmbeddedCSS(w, "templates/styles.css")
}

func handlePicoStyles(w http.ResponseWriter, _ *http.Request) {
	serveEmbeddedCSS(w, "templates/pico.classless.min.css")
}

func serveEmbeddedCSS(w http.ResponseWriter, name string) {
	css, err := webAssets.ReadFile(name)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(css)
}

func handleScript(w http.ResponseWriter, _ *http.Request) {
	js, err := webAssets.ReadFile("templates/reader.js")
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(js)
}

// handleNotFound renders the styled 404 page used for unknown projects,
// pages, and (via the catch-all route) any other unmatched GET path, so a
// dead link still lands inside the site chrome with a way home.
func (s *server) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	data := viewData{
		Title:     fmt.Sprintf("Not found — %s", s.siteTitle),
		SiteTitle: s.siteTitle,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	if err := notFoundTmpl.Execute(w, data); err != nil {
		log.Printf("not found render: %v", err)
	}
}

func (s *server) handleHome(w http.ResponseWriter, _ *http.Request) {
	lib := s.lib.Load()
	list := make([]*project, len(lib.order))
	for i, slug := range lib.order {
		list[i] = lib.projects[slug]
	}
	data := viewData{
		Title:     s.siteTitle,
		SiteTitle: s.siteTitle,
		Projects:  list,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := homeTmpl.Execute(w, data); err != nil {
		log.Printf("home render: %v", err)
	}
}

// handleProjectRedirect sends /{project} to /{project}/ so the pager and
// other absolute links resolve consistently.
func (s *server) handleProjectRedirect(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("project")
	if s.lib.Load().projects[slug] == nil {
		s.handleNotFound(w, r)
		return
	}
	http.Redirect(w, r, "/"+url.PathEscape(slug)+"/", http.StatusMovedPermanently)
}

func (s *server) handleProjectIndex(w http.ResponseWriter, r *http.Request) {
	p := s.lib.Load().projects[r.PathValue("project")]
	if p == nil {
		s.handleNotFound(w, r)
		return
	}
	// The newest chapter group is the last one in reading order; the index
	// renders it expanded while older groups start folded.
	latest := ""
	if len(p.Chapters) > 0 {
		latest = p.Chapters[len(p.Chapters)-1].Folder
	}
	data := viewData{
		Title:        p.Title,
		SiteTitle:    s.siteTitle,
		ProjectSlug:  p.Slug,
		Author:       p.Author,
		Description:  p.Description,
		Chapters:     p.Chapters,
		LatestFolder: latest,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := indexTmpl.Execute(w, data); err != nil {
		log.Printf("index render: %v", err)
	}
}

func (s *server) handlePage(w http.ResponseWriter, r *http.Request) {
	p := s.lib.Load().projects[r.PathValue("project")]
	if p == nil {
		s.handleNotFound(w, r)
		return
	}
	folder := r.PathValue("folder")
	name := r.PathValue("name")
	if !safeSegment(folder) || !safeSegment(name) {
		s.handleNotFound(w, r)
		return
	}

	// Reject symlinks pointing outside the project's pages folder (defense
	// in depth: the startup scan never lists them, but they could still be
	// requested directly).
	path := filepath.Join(p.BaseDir, folder, name+p.FileExt)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !strings.HasPrefix(resolved, p.BaseDir+string(os.PathSeparator)) {
		s.handleNotFound(w, r)
		return
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		s.handleNotFound(w, r)
		return
	}
	src := hardBreakAll(escapeBoardQuotes(raw))
	doc := mdParser.Parse(src)
	var buf bytes.Buffer
	if err := mdRenderer.Render(&buf, src, doc); err != nil {
		log.Printf("markdown convert %s/%s/%s: %v", p.Slug, folder, name, err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	// Heading uses the page's extracted title (its first non-empty line,
	// resolved at scan time) rather than the bare filename; pages scanned
	// without a title already fall back to the filename there. A page
	// added after the last scan is not in p.Pages and keeps the filename.
	pageTitle := name
	data := viewData{
		SiteTitle:   s.siteTitle,
		ProjectSlug: p.Slug,
		Body:        template.HTML(buf.String()),
	}
	// Prev/next navigation is scoped to this project's own pages.
	for i := range p.Pages {
		if p.Pages[i].Folder == folder && p.Pages[i].Name == name {
			if p.Pages[i].Title != "" {
				pageTitle = p.Pages[i].Title
			}
			if i > 0 {
				data.Prev = &p.Pages[i-1]
			}
			if i < len(p.Pages)-1 {
				data.Next = &p.Pages[i+1]
			}
			break
		}
	}
	data.Title = fmt.Sprintf("%s · %s — %s", folder, pageTitle, p.Title)
	data.H1 = fmt.Sprintf("%s · %s", folder, pageTitle)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pageTmpl.Execute(w, data); err != nil {
		log.Printf("page render: %v", err)
	}
}

// firstNonEmpty returns the first argument that is not "" (or "" if all are).
// Callers use it to apply the "most specific setting wins" precedence
// (project wnreader.toml > global flag > built-in default).
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// normalizeExtension makes both "txt" and ".txt" usable as extensions and
// rejects values that could escape the requested folder when appended to a name.
func normalizeExtension(ext string) (string, error) {
	if ext == "" {
		return "", fmt.Errorf("extension must not be empty")
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	if ext == "." || strings.ContainsAny(ext, "/\\\x00") {
		return "", fmt.Errorf("invalid extension %q", ext)
	}
	return ext, nil
}

// safeSegment rejects path traversal in a single URL segment.
func safeSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\\x00") {
		return false
	}
	return true
}

// routes builds the routing table. It is split out of main so tests can
// exercise the full request path, exactly as requests arrive at runtime.
func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /styles.css", handleStyles)
	mux.HandleFunc("GET /pico.classless.min.css", handlePicoStyles)
	mux.HandleFunc("GET /reader.js", handleScript)
	mux.HandleFunc("GET /{$}", s.handleHome)
	mux.HandleFunc("GET /{project}", s.handleProjectRedirect)
	mux.HandleFunc("GET /{project}/{$}", s.handleProjectIndex)
	mux.HandleFunc("GET /{project}/{folder}/{name}", s.handlePage)
	// Catch-all for any other GET path (extra segments, unknown files):
	// the least-specific pattern, so the routes above still win.
	mux.HandleFunc("GET /", s.handleNotFound)
	return mux
}

// securityHeaders sets response hardening headers on every response.
// CSP allows only same-origin styles, the reader script, and chapter images —
// chapter files are trusted, and this is defense in depth if one is ever swapped.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src * data:")
		next.ServeHTTP(w, r)
	})
}

// shutdownTimeout bounds how long graceful shutdown waits for in-flight
// requests to finish after SIGINT/SIGTERM. Page renders take milliseconds,
// but an admin POST /reload arriving just before the signal may be
// mid-rescan; 15s lets that finish while staying well under systemd's
// default TimeoutStopSec (90s) before it escalates to SIGKILL.
const shutdownTimeout = 15 * time.Second

// serveUntilShutdown serves srv on srvLn — and adminSrv on adminLn when both
// are non-nil — until ctx is cancelled (SIGINT/SIGTERM in main) or the
// public server fails on its own.
//
// On ctx cancellation both servers are shut down concurrently (each gets
// the full drain timeout): listeners close immediately, in-flight requests
// are allowed to complete, and the public server's Serve error
// (ErrServerClosed) is drained before returning. A public-server failure
// is returned as-is after shutting the admin server down; a clean drain
// returns nil, a drain that exceeds drainTimeout returns the shutdown
// error wrapped for context. An admin-server runtime error is only logged
// — as before, it never takes the public site down.
func serveUntilShutdown(ctx context.Context, srv *http.Server, srvLn net.Listener, adminSrv *http.Server, adminLn net.Listener, drainTimeout time.Duration) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(srvLn) }()

	var adminDone chan struct{}
	if adminSrv != nil && adminLn != nil {
		adminDone = make(chan struct{})
		go func() {
			defer close(adminDone)
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("wnreadersite: admin listener: %v", err)
			}
		}()
	}

	// shutdownAll closes both listeners and waits for in-flight handlers
	// to drain, concurrently so one slow server cannot starve the other's
	// timeout. It also waits for the admin Serve goroutine to exit.
	shutdownAll := func() error {
		servers := []*http.Server{srv}
		if adminSrv != nil {
			servers = append(servers, adminSrv)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		errCh := make(chan error, len(servers))
		for _, s := range servers {
			go func(s *http.Server) { errCh <- s.Shutdown(shutdownCtx) }(s)
		}
		var firstErr error
		for range servers {
			if err := <-errCh; err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if adminDone != nil {
			<-adminDone
		}
		return firstErr
	}

	select {
	case <-ctx.Done():
		log.Printf("wnreadersite: shutdown signal received, draining in-flight requests (up to %s)", drainTimeout)
		err := shutdownAll()
		<-serveErr // public Serve returns once its listener is closed
		if err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		log.Printf("wnreadersite: shut down cleanly")
		return nil
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			// Serve ended without ctx cancellation (only possible if a
			// listener was closed externally); treat as a clean stop
			// after shutting the admin server down.
			_ = shutdownAll()
			return nil
		}
		_ = shutdownAll()
		return err
	}
}

func main() {
	var (
		addr    = flag.String("addr", "0.0.0.0", "address to listen on (0.0.0.0 = all interfaces)")
		port    = flag.Int("port", 5500, "port to listen on")
		title   = flag.String("title", "", `library title shown on the home page (default: the library folder's name)`)
		dir     = flag.String("dir", "en", `pages subfolder each project must contain ("{project}/{dir}" structure)`)
		ext     = flag.String("ext", "", `fallback translated file extension, e.g. ".txt" or ".md" (default: "ext" in a project's wnreader.toml, else .txt)`)
		rootdir = flag.String("rootdir", "", `library root directory containing the project folders (default: the folder containing the executable)`)
		admin   = flag.String("admin", "127.0.0.1:5501", `loopback address of the reload endpoint ("addr:port", loopback only — non-loopback values are refused; POST /reload re-scans the library; "" disables it)`)
	)
	flag.Parse()

	var rootDir string
	if *rootdir != "" {
		// Resolve once so per-request symlink checks can compare prefixes;
		// EvalSymlinks also fails when the path does not exist, giving a
		// clear error for a mistyped -rootdir.
		resolved, err := filepath.EvalSymlinks(*rootdir)
		if err != nil {
			log.Fatalf("wnreadersite: resolving -rootdir %s: %v", *rootdir, err)
		}
		rootDir = resolved
	} else {
		exe, err := os.Executable()
		if err != nil {
			log.Fatalf("wnreadersite: cannot locate executable: %v", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		rootDir = filepath.Dir(exe)
	}

	projects, order, err := scanProjects(rootDir, *dir, *ext)
	if err != nil {
		log.Fatalf("wnreadersite: scanning %s: %v", rootDir, err)
	}
	if len(projects) == 0 {
		log.Fatalf("wnreadersite: no projects found under %s\n(each direct subdirectory containing a %q folder is served as a project)", rootDir, *dir)
	}

	s := &server{
		rootDir:     rootDir,
		siteTitle:   firstNonEmpty(*title, filepath.Base(rootDir)),
		pagesDir:    *dir,
		extFallback: *ext,
	}
	s.lib.Store(&library{projects: projects, order: order})
	for _, slug := range order {
		p := projects[slug]
		log.Printf("wnreadersite: project %q [%s] — %d pages", p.Title, slug, len(p.Pages))
	}

	mux := s.routes()

	// Reload triggers: SIGHUP (systemctl reload) and the loopback-only
	// admin listener. The admin listener binds synchronously so a port
	// clash is reported at startup, but a failure never takes the public
	// site down — a git hook's curl just fails visibly instead.
	go s.watchSIGHUP()

	// The admin listener binds synchronously (so a port clash or a refused
	// non-loopback value is reported at startup) but is served by
	// serveUntilShutdown below, which owns its lifecycle alongside the
	// public server. Serving here would leave no handle to shut it down.
	var adminSrv *http.Server
	var adminLn net.Listener
	if *admin != "" {
		// Enforce loopback before binding: a non-loopback -admin value is
		// refused (and logged) rather than listened on, so the endpoint
		// stays reachable only from this host. Like a port clash, this
		// never takes the public site down.
		listenAdmin, err := loopbackListenAddr(*admin)
		if err != nil {
			log.Printf("wnreadersite: %v (continuing without the reload endpoint)", err)
		} else if ln, err := net.Listen("tcp", listenAdmin); err != nil {
			log.Printf("wnreadersite: admin listener on %s: %v (continuing without the reload endpoint)", listenAdmin, err)
		} else {
			adminLn = ln
			adminSrv = &http.Server{Handler: s.adminRoutes(), ReadHeaderTimeout: 10 * time.Second}
			log.Printf("wnreadersite: reload endpoint on http://%s/reload (POST)", ln.Addr())
		}
	}

	listenAddr := fmt.Sprintf("%s:%d", *addr, *port)
	log.Printf("wnreadersite: %d projects in %s", len(projects), rootDir)
	// Bind the public listener synchronously too, so a port clash is fatal
	// at startup exactly as ListenAndServe reported it before; serving
	// itself happens in serveUntilShutdown.
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatalf("wnreadersite: %v", err)
	}
	log.Printf("wnreadersite: \"%s\" listening on http://%s", s.siteTitle, ln.Addr())
	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// SIGINT/SIGTERM (Ctrl-C, `systemctl stop`) trigger a graceful drain;
	// SIGHUP is handled separately by watchSIGHUP and is not in this list.
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serveUntilShutdown(sigCtx, srv, ln, adminSrv, adminLn, shutdownTimeout); err != nil {
		log.Fatalf("wnreadersite: %v", err)
	}
}
