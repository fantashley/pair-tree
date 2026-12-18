// Package web is Pairtree's local, read-only web UI: files with an
// agent-blame gutter, the turn behind each run of lines, and threads
// with each turn's edits. See docs/DESIGN.md, "Browsing the history".
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Limits. They are variables so tests can lower them.
var (
	// RequestTimeout bounds one request.
	RequestTimeout = 30 * time.Second
	// GuardWait bounds the wait for the blob guard.
	GuardWait = 2 * time.Second
	// MaxBlames is how many blames run at once.
	MaxBlames = 4
	// MaxBlameBytes is the largest file shown with blame.
	MaxBlameBytes = 1 << 20
	// MaxLines is the most lines of a file or of one file's diff shown.
	MaxLines = 20000
	// MaxMessage is how much of a message the thread page shows.
	MaxMessage = 4000
)

// Server serves the UI for one PairDB. Its engine's store must be a
// read-only handle (store.OpenReadOnly).
type Server struct {
	eng    *engine.Engine
	hist   *engine.History
	token  string
	hosts  map[string]bool
	addr   string
	pages  map[string]*template.Template
	blames chan struct{}
	// kept holds the blames last made (see kept).
	kept kept
	// blamed, in tests, runs before a state's blame is made.
	blamed func()
	// polls lets one poll for new history at a time read the index;
	// its holder owns pollSig and pollView, the last poll's view and
	// the signature PairDB had before it was made (see polled).
	polls    chan struct{}
	pollSig  string
	pollView *engine.HistoryView
	// checked, in tests, runs after a state's link was checked against
	// the history and before the state is read.
	checked func()
	// Now returns the current time. Tests may replace it.
	Now func() time.Time
}

// NewToken returns a new random token: 32 bytes, URL-safe.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Listen opens the UI's listener: tcp4, on a loopback address only.
func Listen(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("--addr %q: %w (give HOST:PORT, like 127.0.0.1:0)", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("--addr %q: the host must be a loopback IPv4 address (127.0.0.1): the UI is served to this machine only", addr)
	}
	return net.Listen("tcp4", addr)
}

// New returns a server for the engine's PairDB that answers on the
// listener address addr (as net.Listener.Addr gives it) to requests
// carrying token.
func New(eng *engine.Engine, addr net.Addr, token string) (*Server, error) {
	if !eng.Store().ReadOnly() {
		return nil, errors.New("the web UI needs a read-only PairDB handle")
	}
	if len(token) < 16 {
		return nil, errors.New("the web UI needs a token")
	}
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp.IP.To4() == nil || !tcp.IP.IsLoopback() {
		return nil, fmt.Errorf("the web UI listens on a loopback IPv4 address only, not %v", addr)
	}
	s := &Server{eng: eng, hist: eng.NewHistory(), token: token, addr: tcp.String(), hosts: map[string]bool{tcp.String(): true},
		blames: make(chan struct{}, MaxBlames), polls: make(chan struct{}, 1), Now: time.Now}
	if tcp.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		s.hosts["localhost:"+strconv.Itoa(tcp.Port)] = true
	}
	if err := s.parseTemplates(); err != nil {
		return nil, err
	}
	return s, nil
}

// URL returns the UI's address, token included.
func (s *Server) URL() string { return "http://" + s.addr + "/" + s.token + "/" }

// HTTPServer returns an http.Server for the UI, which logs nothing.
func (s *Server) HTTPServer() *http.Server {
	return &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 64 << 10,
		ErrorLog: log.New(io.Discard, "", 0)}
}

const csp = "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// ServeHTTP checks a request (method, Host, Origin, token) before it
// routes it. See docs/DESIGN.md, "Access".
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed)
		return
	}
	if !s.hosts[r.Host] {
		plain(w, http.StatusMisdirectedRequest)
		return
	}
	// The same origin: the host this request named, not another name
	// of the listener.
	// (Every Origin header: an empty one first doesn't hide another.)
	for _, o := range r.Header.Values("Origin") {
		if o != "" && o != "http://"+r.Host {
			plain(w, http.StatusForbidden)
			return
		}
	}
	// The raw path: no cleaning, so nothing is redirected before the
	// token is checked.
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/")
	seg, rest, slash := strings.Cut(rest, "/")
	if !ok || !slash || subtle.ConstantTimeCompare([]byte(seg), []byte(s.token)) != 1 {
		plain(w, http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), RequestTimeout)
	defer cancel()
	rq := &request{s: s, w: w, r: r.WithContext(ctx), ctx: ctx, q: r.URL.Query()}
	defer func() {
		if p := recover(); p != nil {
			rq.fail(http.StatusInternalServerError, "Something went wrong", fmt.Sprintf("an internal error: %v", p))
		}
	}()
	path, err := url.PathUnescape(rest)
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", "")
		return
	}
	s.route(rq, path)
}

// plain answers with a bare status: what a request that fails the
// checks gets.
func plain(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintln(w, http.StatusText(status))
}

// request is one request being answered.
type request struct {
	s   *Server
	w   http.ResponseWriter
	r   *http.Request
	ctx context.Context
	q   url.Values
	// scope is where the page's search box starts a search: the
	// handler sets it.
	scope scope
	// watch, if set, is what the page's script polls for new history.
	watch *watch
}

func (s *Server) route(rq *request, path string) {
	parts := strings.Split(path, "/")
	n := len(parts)
	switch {
	case path == "":
		rq.projects()
	case path == "threads":
		rq.threads()
	case path == "search":
		rq.search()
	case path == "mark":
		rq.mark()
	case n == 2 && parts[0] == "static":
		rq.static(parts[1])
	case n == 2 && parts[0] == "p":
		rq.project(parts[1])
	case n == 4 && parts[0] == "p" && parts[2] == "commit":
		rq.commit(parts[1], parts[3])
	case n == 5 && parts[0] == "p" && parts[2] == "commit" && parts[4] == "tree":
		rq.commitTree(parts[1], parts[3])
	case n == 5 && parts[0] == "p" && parts[2] == "commit" && parts[4] == "file":
		rq.commitFile(parts[1], parts[3])
	case n == 5 && parts[0] == "p" && parts[2] == "commit" && parts[4] == "diff":
		rq.commitDiff(parts[1], parts[3])
	case n == 3 && parts[0] == "w" && parts[2] == "tree":
		rq.guarded(func() { rq.tree(parts[1]) })
	case n == 3 && parts[0] == "w" && parts[2] == "file":
		rq.guarded(func() { rq.file(parts[1]) })
	case n == 3 && parts[0] == "w" && parts[2] == "diff":
		rq.guarded(func() { rq.compare(parts[1]) })
	case n == 4 && parts[0] == "w" && parts[2] == "diff" && parts[3] == "file":
		rq.guarded(func() { rq.compareFile(parts[1]) })
	case n == 3 && parts[0] == "w" && parts[2] == "merge":
		rq.guarded(func() { rq.mergePreview(parts[1]) })
	case n == 4 && parts[0] == "w" && parts[2] == "merge" && parts[3] == "file":
		rq.guarded(func() { rq.mergeFile(parts[1]) })
	case n == 3 && parts[0] == "w" && parts[2] == "history":
		rq.timeline(parts[1])
	case n == 4 && parts[0] == "w" && parts[2] == "edit":
		rq.edit(parts[1], parts[3])
	case n == 2 && parts[0] == "t":
		rq.thread(parts[1])
	case n == 4 && parts[0] == "t" && parts[2] == "turn":
		rq.turn(parts[1], parts[3])
	case n == 5 && parts[0] == "t" && parts[2] == "turn" && parts[4] == "diff":
		rq.turnDiff(parts[1], parts[3])
	default:
		rq.fail(http.StatusNotFound, "Not found", "")
	}
}

func (rq *request) static(name string) {
	var ctype string
	switch name {
	case "app.css":
		ctype = "text/css; charset=utf-8"
	case "app.js":
		ctype = "text/javascript; charset=utf-8"
	default:
		rq.fail(http.StatusNotFound, "Not found", "")
		return
	}
	data, err := fs.ReadFile(assets, "static/"+name)
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", "")
		return
	}
	rq.w.Header().Set("Content-Type", ctype)
	rq.w.Write(data)
}

// u returns the URL of a page of the UI: path below the token, with
// query pairs (key, value, ...); pairs with an empty value are left
// out.
func (s *Server) u(path string, kv ...string) string {
	u := "/" + s.token + "/" + path
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			q.Set(kv[i], kv[i+1])
		}
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// errBusy is the guard not had in time.
var errBusy = errors.New("PairDB is busy")

// withGuard runs fn holding the blob guard, shared, after waiting at
// most GuardWait for it. The engine's own guard holds inside fn nest in
// it, so none of them waits.
func (rq *request) withGuard(fn func() error) error {
	ctx, cancel := context.WithTimeout(rq.ctx, GuardWait)
	held, err := rq.s.eng.Store().Lock(ctx)
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && rq.ctx.Err() == nil {
			return errBusy
		}
		return err
	}
	defer held.Release()
	return fn()
}

// guarded answers a request that reads a recorded state: the whole
// handler runs under the blob guard, so the history it checks a link
// against (its batch) is the history it then reads. Whatever replaces
// records (a pull's split) holds the guard exclusive. The response is
// kept and written after the guard is released.
func (rq *request) guarded(handler func()) {
	w := rq.w
	buf := &buffered{header: http.Header{}}
	err := rq.withGuard(func() error {
		rq.w = buf
		defer func() { rq.w = w }()
		handler()
		return nil
	})
	if err != nil {
		rq.failErr(err)
		return
	}
	for k, v := range buf.header {
		w.Header()[k] = v
	}
	if buf.status != 0 {
		w.WriteHeader(buf.status)
	}
	w.Write(buf.body.Bytes())
}

// buffered is a response kept in memory.
type buffered struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *buffered) Header() http.Header         { return b.header }
func (b *buffered) WriteHeader(status int)      { b.status = status }
func (b *buffered) Write(p []byte) (int, error) { return b.body.Write(p) }

// page is what the layout shows around a page's body.
type page struct {
	Title    string
	Crumbs   []link
	Home     string
	Threads  string
	CSS, JS  string
	Warnings []string
	// Search is the header's search box; the search page has its own.
	Search *searchBox
	// Watch is what the script polls for new history (nil: nothing).
	Watch *watch
	Body  any
}

type link struct {
	Text, URL string
	// Note is said after the link, muted.
	Note string
}

// render writes a page, rendered whole first: nothing is held while the
// response is written.
func (rq *request) render(status int, name, title string, crumbs []link, warnings []string, body any) {
	s := rq.s
	var buf bytes.Buffer
	var err error
	if rq.q.Get("fragment") != "" && s.pages[name].Lookup("fragment") != nil {
		err = s.pages[name].ExecuteTemplate(&buf, "fragment", body)
	} else {
		p := page{Title: title, Crumbs: crumbs, Home: s.u(""), Threads: s.u("threads"), CSS: s.u("static/app.css"), JS: s.u("static/app.js"), Warnings: warnings, Body: body}
		if status == http.StatusOK {
			p.Watch = rq.watch
		}
		if name != "search" {
			p.Search = s.searchBox(rq.scope)
		}
		err = s.pages[name].ExecuteTemplate(&buf, "layout", p)
	}
	if err != nil {
		buf.Reset()
		status = http.StatusInternalServerError
		fmt.Fprintf(&buf, "rendering the page failed: %s\n", template.HTMLEscapeString(err.Error()))
	}
	rq.w.Header().Set("Content-Type", "text/html; charset=utf-8")
	rq.w.WriteHeader(status)
	if rq.r.Method != http.MethodHead {
		rq.w.Write(buf.Bytes())
	}
}

type messageBody struct {
	Heading string
	Text    string
	Links   []link
}

// fail writes a page that says what went wrong.
func (rq *request) fail(status int, heading, text string, links ...link) {
	if text == "" {
		text = "There is no such page."
	}
	rq.render(status, "message", heading, nil, nil, messageBody{Heading: heading, Text: text, Links: links})
}

// failErr writes the page for an error from the engine or the store.
func (rq *request) failErr(err error) {
	switch {
	case errors.Is(err, errBusy):
		rq.w.Header().Set("Retry-After", "2")
		rq.fail(http.StatusServiceUnavailable, "PairDB is busy", "Another command (a garbage collection, or a push or pull taking its snapshot) holds PairDB for a moment. Reload the page to try again.")
	case errors.Is(err, store.ErrPullPending), errors.Is(err, store.ErrJoinPending):
		rq.w.Header().Set("Retry-After", "5")
		rq.fail(http.StatusServiceUnavailable, "PairDB is waiting for a command", err.Error()+". Until then, files and diffs can't be read; reload the page afterwards.")
	case errors.Is(err, store.ErrNeverWritten):
		rq.fail(http.StatusNotFound, "Nothing recorded yet", "This PairDB holds no history yet.")
	case errors.Is(err, engine.ErrNotFound):
		rq.fail(http.StatusNotFound, "Not found", err.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		rq.fail(http.StatusServiceUnavailable, "That took too long", "The request ran out of time. Reload the page to try again.")
	default:
		rq.fail(http.StatusInternalServerError, "Something went wrong", err.Error())
	}
}

// stale writes the page for a link whose record isn't in the batch the
// link names any more.
func (rq *request) stale(what string, links ...link) {
	rq.fail(http.StatusGone, "This history was replaced", "The "+what+" this link was made for is no longer there: a pull that split a diverged history moved it since. The links below show what is there now.", links...)
}
