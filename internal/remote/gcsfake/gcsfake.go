// Package gcsfake is an in-process fake of the part of the Google Cloud
// Storage JSON API that remote.GCS uses, with injected faults, for
// tests: multipart uploads and resumable upload sessions with
// ifGenerationMatch, checksums and custom metadata; object metadata,
// media (whole or ranged, on the /storage and /download routes) and
// deletes; paginated listing; requester-pays buckets (userProject); over
// HTTP or TLS (NewTLS), recording every request.
package gcsfake

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Op names a kind of request, for faults and counts.
type Op string

const (
	OpUpload Op = "upload" // a multipart upload
	OpStat   Op = "stat"
	OpMedia  Op = "media" // whole or ranged
	OpList   Op = "list"
	OpDelete Op = "delete"
	// A resumable upload session's start, a chunk sent to it, and its
	// status query (a PUT with Content-Range bytes */SIZE).
	OpResumable Op = "resumable"
	OpChunk     Op = "chunk"
	OpQuery     Op = "query"
)

// ChunkUnit is what every chunk of a session but the last must be a
// multiple of.
const ChunkUnit = 256 << 10

// Fault changes how the next matching requests are answered.
type Fault struct {
	Op Op
	// Object, if set, limits it to objects whose names start with it
	// (lists: whose prefix does).
	Object string
	// Times is how many matching requests it applies to (0 means 1).
	Times int
	// Skip lets this many matching requests through before it applies.
	Skip int
	// Status answers with this status (and doesn't apply an upload or a
	// chunk).
	Status int
	// Drop applies the request, then closes the connection unanswered
	// (for a session's last chunk: a lost final answer).
	Drop bool
	// Hang waits this long (or until the client gives up) before
	// answering normally.
	Hang time.Duration
	// Truncate sends a media answer's headers and half its body, then
	// closes the connection. On a chunk, it persists only part of it
	// (the largest multiple of ChunkUnit in half of it), then closes the
	// connection unanswered.
	Truncate bool
	// Short persists only part of a chunk, as Truncate does, and answers
	// 308 for what it kept.
	Short bool
	// CutAnswer sends a finished session's success answer (to a chunk or
	// a status query) with its headers and half its body, then closes the
	// connection.
	CutAnswer bool
	// Range replaces a 308 answer's Range header ("-" leaves it out).
	Range string
	// NoGeneration leaves out a media answer's X-Goog-Generation.
	NoGeneration bool
	// Corrupt flips a byte of a media answer's body.
	Corrupt bool
	// StallError answers with this status, sends part of an error body
	// and then stalls until the client gives up.
	StallError int
	// NoHash leaves out a media answer's X-Goog-Hash; EmptyHash sends
	// an empty crc32c.
	NoHash, EmptyHash bool
	// Slow sends a media answer's body in 8 pieces, waiting this long
	// before each.
	Slow time.Duration
	// Before runs before the request is handled (a competing writer).
	Before func(s *Server)
}

type object struct {
	data []byte
	gen  int64
	meta map[string]string
}

// Server is the fake. Objects live in memory per bucket.
type Server struct {
	*httptest.Server
	// PageSize is the most names a list page returns (default 1000).
	PageSize int
	// EmptyPages makes every list page with a next token come before an
	// extra empty page carrying a token.
	EmptyPages bool
	// ForbidOverwrite answers an upload to an existing name with 403,
	// as GCS may for a principal that may not delete.
	ForbidOverwrite bool
	// Token, if set, is the only bearer token accepted: any other
	// request is answered 401.
	Token string
	// SessionURL, if set, replaces the origin the request came to in a
	// session's Location.
	SessionURL string
	// RefusePlainMedia answers a media read on /storage/v1 with 400, as
	// a regional endpoint does: only /download/storage/v1 serves media.
	RefusePlainMedia bool

	latency  atomic.Int64 // SetLatency
	mu       sync.Mutex
	inFlight int
	maxIn    int
	buckets  map[string]map[string]*object
	gen      int64
	faults   []*Fault
	counts   map[Op]int
	sessions map[string]*session
	maxChunk int64
	ranged   int
	payers   map[string]string // bucket → the userProject it requires
	log      []Request
}

// Request is a request the fake received.
type Request struct {
	Method string
	Host   string
	Path   string // escaped
	Query  url.Values
	// Auth is the Authorization header.
	Auth string
}

// session is a resumable upload in progress, or finished.
type session struct {
	bucket, name string
	meta         map[string]string
	crc, md5     string
	match        string // ifGenerationMatch, "" for none
	total        int64
	data         []byte
	status       int // 0 while open; else the finished answer's status
	msg          string
}

// New starts a fake. It is closed when the test ends if t is given.
func New(t interface{ Cleanup(func()) }) *Server {
	return start(t, false)
}

// NewTLS starts a fake over TLS: s.Client() trusts its certificate,
// which is for 127.0.0.1, ::1 and example.com.
func NewTLS(t interface{ Cleanup(func()) }) *Server {
	return start(t, true)
}

func start(t interface{ Cleanup(func()) }, tls bool) *Server {
	s := &Server{buckets: map[string]map[string]*object{}, counts: map[Op]int{}, sessions: map[string]*session{}, payers: map[string]string{}}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	if tls {
		// Connections a closing test leaves mid-handshake aren't news.
		s.Config.ErrorLog = log.New(io.Discard, "", 0)
		s.StartTLS()
	} else {
		s.Start()
	}
	if t != nil {
		t.Cleanup(s.Close)
	}
	return s
}

// RequesterPays makes bucket a requester-pays bucket billed to project:
// a request on it (but a session's chunks and status queries) without
// userProject is answered 400, and with another project 403.
func (s *Server) RequesterPays(bucket, project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.payers[bucket] = project
}

// Requests returns the requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

// Inject adds a fault; faults are matched in the order added.
func (s *Server) Inject(f Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Times == 0 {
		f.Times = 1
	}
	s.faults = append(s.faults, &f)
}

// ClearFaults drops the faults not used up.
func (s *Server) ClearFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = nil
}

// Pending returns how many injected faults haven't been used up.
func (s *Server) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.faults)
}

// Count returns how many requests of op arrived.
func (s *Server) Count(op Op) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[op]
}

// ExpireSessions forgets every upload session: requests to one are
// answered 404 from then on.
func (s *Server) ExpireSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]*session{}
}

// MaxChunk returns the largest chunk a session received, in bytes.
func (s *Server) MaxChunk() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxChunk
}

// Ranged returns how many media requests asked for a range.
func (s *Server) Ranged() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ranged
}

// Delete removes an object directly.
func (s *Server) Delete(bucket, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.buckets[bucket], name)
}

// Put stores an object directly, replacing any.
func (s *Server) Put(bucket, name string, data []byte, meta map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(bucket, name, data, meta)
}

func (s *Server) putLocked(bucket, name string, data []byte, meta map[string]string) {
	b := s.buckets[bucket]
	if b == nil {
		b = map[string]*object{}
		s.buckets[bucket] = b
	}
	s.gen++
	b[name] = &object{data: slices.Clone(data), gen: s.gen, meta: meta}
}

// Object returns a stored object's bytes and custom metadata.
func (s *Server) Object(bucket, name string) ([]byte, map[string]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.buckets[bucket][name]
	if !ok {
		return nil, nil, false
	}
	return slices.Clone(o.data), o.meta, true
}

// Names returns every object name in bucket, sorted.
func (s *Server) Names(bucket string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for n := range s.buckets[bucket] {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func (s *Server) takeFault(op Op, name string) *Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts[op]++
	for i, f := range s.faults {
		if f.Op != op || !strings.HasPrefix(name, f.Object) {
			continue
		}
		if f.Skip > 0 {
			f.Skip--
			continue
		}
		f.Times--
		if f.Times <= 0 {
			s.faults = slices.Delete(s.faults, i, i+1)
		}
		c := *f
		return &c
	}
	return nil
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": msg}})
}

// drop closes the connection without an answer.
func drop(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic("gcsfake: can't hijack")
	}
	conn, _, err := hj.Hijack()
	if err == nil {
		conn.Close()
	}
}

// SetLatency delays every request d before it is handled, as a distant
// endpoint would.
func (s *Server) SetLatency(d time.Duration) { s.latency.Store(int64(d)) }

// MaxInFlight returns the most requests that were being handled at once.
func (s *Server) MaxInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxIn
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.inFlight++
	s.maxIn = max(s.maxIn, s.inFlight)
	s.log = append(s.log, Request{Method: r.Method, Host: r.Host, Path: r.URL.EscapedPath(), Query: r.URL.Query(), Auth: r.Header.Get("Authorization")})
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()
	if d := time.Duration(s.latency.Load()); d > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(d):
		}
	}
	if s.Token != "" && r.Header.Get("Authorization") != "Bearer "+s.Token {
		writeError(w, http.StatusUnauthorized, "Invalid Credentials")
		return
	}
	path := r.URL.EscapedPath()
	var op Op
	var bucket, name string
	switch {
	case strings.HasPrefix(path, "/upload/storage/v1/b/") && strings.HasSuffix(path, "/o"):
		bucket = strings.TrimSuffix(strings.TrimPrefix(path, "/upload/storage/v1/b/"), "/o")
		if b, err := url.PathUnescape(bucket); err == nil {
			bucket = b
		}
		if r.Method == http.MethodPut && r.URL.Query().Get("upload_id") != "" {
			// A session carries its start's project.
			s.sessionPut(w, r)
			return
		}
		if !s.paid(w, r, bucket) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "resumable":
			s.startSession(w, r, bucket)
			return
		case r.Method == http.MethodPost:
			op = OpUpload
		}
	case strings.HasPrefix(path, "/storage/v1/b/"), strings.HasPrefix(path, "/download/storage/v1/b/"):
		download := strings.HasPrefix(path, "/download/")
		rest := strings.TrimPrefix(strings.TrimPrefix(path, "/download"), "/storage/v1/b/")
		b, o, _ := strings.Cut(rest, "/")
		bucket = b
		media := r.Method == http.MethodGet && r.URL.Query().Get("alt") == "media"
		switch {
		case download && !(media && strings.HasPrefix(o, "o/")):
			// Only media is served there.
		case media && !download && s.RefusePlainMedia:
			writeError(w, http.StatusBadRequest, "media is served on the /download route here")
			return
		case o == "o" && r.Method == http.MethodGet:
			op = OpList
		case strings.HasPrefix(o, "o/"):
			n, err := url.PathUnescape(strings.TrimPrefix(o, "o/"))
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad object name")
				return
			}
			name = n
			switch {
			case r.Method == http.MethodDelete:
				op = OpDelete
			case media:
				op = OpMedia
			case r.Method == http.MethodGet:
				op = OpStat
			}
		}
		if op != "" {
			ub := bucket
			if b, err := url.PathUnescape(bucket); err == nil {
				ub = b
			}
			if !s.paid(w, r, ub) {
				return
			}
		}
	}
	if op == "" {
		writeError(w, http.StatusNotFound, "no such call")
		return
	}
	if b, err := url.PathUnescape(bucket); err == nil {
		bucket = b
	}
	if op == OpUpload {
		s.upload(w, r, bucket)
		return
	}
	if op == OpList {
		name = r.URL.Query().Get("prefix")
	}
	if op == OpMedia && r.Header.Get("Range") != "" {
		s.mu.Lock()
		s.ranged++
		s.mu.Unlock()
	}
	f := s.takeFault(op, name)
	if s.applyFault(w, r, f) {
		return
	}
	switch op {
	case OpStat:
		s.stat(w, bucket, name, f)
	case OpMedia:
		s.media(w, r, bucket, name, f)
	case OpList:
		s.list(w, r, bucket, f)
	case OpDelete:
		s.mu.Lock()
		_, ok := s.buckets[bucket][name]
		delete(s.buckets[bucket], name)
		s.mu.Unlock()
		if !ok {
			writeError(w, http.StatusNotFound, "no such object")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// paid checks a requester-pays bucket's userProject, answering if it
// is missing or wrong: false then.
func (s *Server) paid(w http.ResponseWriter, r *http.Request, bucket string) bool {
	s.mu.Lock()
	want, ok := s.payers[bucket]
	s.mu.Unlock()
	switch got := r.URL.Query().Get("userProject"); {
	case !ok || got == want:
		return true
	case got == "":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": http.StatusBadRequest,
			"message": "Bucket is a requester pays bucket but no user project provided.",
			"errors":  []any{map[string]any{"reason": "userProjectMissing", "domain": "global"}}}})
	default:
		writeError(w, http.StatusForbidden, "The billing project "+got+" may not be used for this bucket.")
	}
	return false
}

// applyFault runs a fault's Before and Hang, and answers with its Status:
// true if it answered.
func (s *Server) applyFault(w http.ResponseWriter, r *http.Request, f *Fault) bool {
	if f != nil {
		if f.Before != nil {
			f.Before(s)
		}
		if f.Hang > 0 {
			// Read the body first, so the server notices the client
			// going away.
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			select {
			case <-r.Context().Done():
				return true
			case <-time.After(f.Hang):
			}
		}
		if f.Status != 0 {
			io.Copy(io.Discard, r.Body)
			writeError(w, f.Status, "injected")
			return true
		}
		if f.StallError != 0 {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(f.StallError)
			w.Write([]byte(`{"error":`))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
			return true
		}
	}
	return false
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func crcOf(data []byte) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], crc32.Checksum(data, castagnoli))
	return base64.StdEncoding.EncodeToString(b[:])
}

func md5Of(data []byte) string {
	h := md5.Sum(data)
	return base64.StdEncoding.EncodeToString(h[:])
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	if q.Get("uploadType") != "multipart" {
		writeError(w, http.StatusBadRequest, "only multipart uploads")
		return
	}
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/related" {
		writeError(w, http.StatusBadRequest, "not multipart/related")
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	part, err := mr.NextPart()
	if err != nil {
		writeError(w, http.StatusBadRequest, "no metadata part")
		return
	}
	var meta struct {
		Name     string            `json:"name"`
		CRC32C   string            `json:"crc32c"`
		MD5Hash  string            `json:"md5Hash"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.NewDecoder(part).Decode(&meta); err != nil || meta.Name == "" {
		writeError(w, http.StatusBadRequest, "bad metadata")
		return
	}
	part, err = mr.NextPart()
	if err != nil {
		writeError(w, http.StatusBadRequest, "no media part")
		return
	}
	data, err := io.ReadAll(part)
	if err != nil {
		writeError(w, http.StatusBadRequest, "short media part")
		return
	}
	if _, err := mr.NextPart(); err != io.EOF {
		writeError(w, http.StatusBadRequest, "unterminated multipart body")
		return
	}
	if meta.CRC32C != "" && meta.CRC32C != crcOf(data) {
		writeError(w, http.StatusBadRequest, "crc32c mismatch")
		return
	}
	if meta.MD5Hash != "" && meta.MD5Hash != md5Of(data) {
		writeError(w, http.StatusBadRequest, "md5 mismatch")
		return
	}
	// Faults are matched once the name is known.
	f := s.takeFault(OpUpload, meta.Name)
	if s.applyFault(w, r, f) {
		return
	}
	s.mu.Lock()
	cur, exists := s.buckets[bucket][meta.Name]
	if m := q.Get("ifGenerationMatch"); m != "" {
		want, _ := strconv.ParseInt(m, 10, 64)
		var have int64
		if exists {
			have = cur.gen
		}
		if have != want {
			s.mu.Unlock()
			if exists && s.ForbidOverwrite {
				writeError(w, http.StatusForbidden, "does not have storage.objects.delete access")
				return
			}
			writeError(w, http.StatusPreconditionFailed, "conditionNotMet")
			return
		}
	}
	s.putLocked(bucket, meta.Name, data, meta.Metadata)
	s.mu.Unlock()
	if f != nil && f.Drop {
		drop(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"name": meta.Name})
}

func (s *Server) lookup(bucket, name string) (*object, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.buckets[bucket][name]
	return o, ok
}

func (s *Server) stat(w http.ResponseWriter, bucket, name string, f *Fault) {
	o, ok := s.lookup(bucket, name)
	if !ok {
		writeError(w, http.StatusNotFound, "no such object")
		return
	}
	if f != nil && f.Drop {
		drop(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"name": name, "metadata": o.meta})
}

func (s *Server) media(w http.ResponseWriter, r *http.Request, bucket, name string, f *Fault) {
	o, ok := s.lookup(bucket, name)
	if !ok {
		writeError(w, http.StatusNotFound, "no such object")
		return
	}
	if m := r.URL.Query().Get("ifGenerationMatch"); m != "" && m != strconv.FormatInt(o.gen, 10) {
		writeError(w, http.StatusPreconditionFailed, "conditionNotMet")
		return
	}
	data := o.data
	status := http.StatusOK
	if rh := r.Header.Get("Range"); rh != "" {
		from, ok := strings.CutPrefix(rh, "bytes=")
		from, ok2 := strings.CutSuffix(from, "-")
		n, err := strconv.Atoi(from)
		if !ok || !ok2 || err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "only bytes=N- ranges")
			return
		}
		if n >= len(data) {
			writeError(w, http.StatusRequestedRangeNotSatisfiable, "range not satisfiable")
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", n, len(data)-1, len(data)))
		status = http.StatusPartialContent
		data = data[n:]
	}
	if f != nil && f.Drop {
		drop(w)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if f == nil || !f.NoGeneration {
		w.Header().Set("X-Goog-Generation", strconv.FormatInt(o.gen, 10))
	}
	switch {
	case f != nil && f.NoHash:
	case f != nil && f.EmptyHash:
		w.Header().Add("X-Goog-Hash", "crc32c=")
	default:
		// The whole object's, also for a range.
		w.Header().Add("X-Goog-Hash", "crc32c="+crcOf(o.data))
		w.Header().Add("X-Goog-Hash", "md5="+md5Of(o.data))
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	if f != nil && f.Corrupt && len(data) > 0 {
		data = slices.Clone(data)
		data[len(data)/2] ^= 0xff
	}
	if f != nil && f.Truncate {
		w.WriteHeader(status)
		w.Write(data[:len(data)/2])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		drop(w)
		return
	}
	if f != nil && f.Slow > 0 {
		w.WriteHeader(status)
		step := (len(data) + 7) / 8
		for off := 0; off < len(data); off += step {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(f.Slow):
			}
			w.Write(data[off:min(off+step, len(data))])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
		return
	}
	w.WriteHeader(status)
	w.Write(data)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, bucket string, f *Fault) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	size := s.PageSize
	if size <= 0 {
		size = 1000
	}
	if m, err := strconv.Atoi(q.Get("maxResults")); err == nil && m > 0 && m < size {
		size = m
	}
	// Tokens: "" or "r:X" for the names after X; "e:X" for an empty
	// page whose token leads on to "r:X".
	token := q.Get("pageToken")
	page := map[string]any{}
	after, emptyNext := "", ""
	switch {
	case token == "" && s.EmptyPages:
		emptyNext = "r:"
	case strings.HasPrefix(token, "e:"):
		emptyNext = "r:" + token[2:]
	case strings.HasPrefix(token, "r:"):
		after = token[2:]
	default:
		after = token
	}
	if emptyNext != "" {
		page["nextPageToken"] = emptyNext
	} else {
		s.mu.Lock()
		var names []string
		for n := range s.buckets[bucket] {
			if strings.HasPrefix(n, prefix) && n > after {
				names = append(names, n)
			}
		}
		s.mu.Unlock()
		slices.Sort(names)
		if len(names) > size {
			names = names[:size]
			next := "r:" + names[len(names)-1]
			if s.EmptyPages {
				next = "e:" + names[len(names)-1]
			}
			page["nextPageToken"] = next
		}
		items := []map[string]string{}
		for _, n := range names {
			items = append(items, map[string]string{"name": n})
		}
		if len(items) > 0 {
			page["items"] = items
		}
	}
	if f != nil && f.Drop {
		drop(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(page)
}

// startSession starts a resumable upload: the precondition is checked
// now and again when the session finishes.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	var meta struct {
		Name     string            `json:"name"`
		CRC32C   string            `json:"crc32c"`
		MD5Hash  string            `json:"md5Hash"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.NewDecoder(r.Body).Decode(&meta); err != nil || meta.Name == "" {
		writeError(w, http.StatusBadRequest, "bad metadata")
		return
	}
	total, err := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
	if err != nil || total < 0 {
		writeError(w, http.StatusBadRequest, "no X-Upload-Content-Length")
		return
	}
	f := s.takeFault(OpResumable, meta.Name)
	if s.applyFault(w, r, f) {
		return
	}
	var b [16]byte
	rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	s.mu.Lock()
	if status, msg := s.preconditionLocked(bucket, meta.Name, q.Get("ifGenerationMatch")); status != 0 {
		s.mu.Unlock()
		writeError(w, status, msg)
		return
	}
	s.sessions[id] = &session{
		bucket: bucket, name: meta.Name, meta: meta.Metadata, crc: meta.CRC32C, md5: meta.MD5Hash,
		match: q.Get("ifGenerationMatch"), total: total,
	}
	s.mu.Unlock()
	if f != nil && f.Drop {
		drop(w)
		return
	}
	base := s.SessionURL
	if base == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	w.Header().Set("Location", base+"/upload/storage/v1/b/"+url.PathEscape(bucket)+"/o?uploadType=resumable&name="+url.QueryEscape(meta.Name)+"&upload_id="+id)
	w.WriteHeader(http.StatusOK)
}

// preconditionLocked checks ifGenerationMatch m against the object at
// name: 0 if it holds, else the status and message to answer.
func (s *Server) preconditionLocked(bucket, name, m string) (int, string) {
	if m == "" {
		return 0, ""
	}
	want, _ := strconv.ParseInt(m, 10, 64)
	cur, exists := s.buckets[bucket][name]
	var have int64
	if exists {
		have = cur.gen
	}
	if have == want {
		return 0, ""
	}
	if exists && s.ForbidOverwrite {
		return http.StatusForbidden, "does not have storage.objects.delete access"
	}
	return http.StatusPreconditionFailed, "conditionNotMet"
}

// sessionPut handles a chunk sent to a session, or its status query.
func (s *Server) sessionPut(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("upload_id")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(nil))
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		writeError(w, http.StatusNotFound, "no such upload session")
		return
	}
	cr := r.Header.Get("Content-Range")
	if total, ok := strings.CutPrefix(cr, "bytes */"); ok {
		if total != strconv.FormatInt(ss.total, 10) || len(body) != 0 {
			writeError(w, http.StatusBadRequest, "bad status query")
			return
		}
		f := s.takeFault(OpQuery, ss.name)
		if s.applyFault(w, r, f) || s.expired(w, id) {
			return
		}
		if f != nil && f.Drop {
			drop(w)
			return
		}
		s.answerSession(w, ss, f)
		return
	}
	var a, b, t int64
	if n, err := fmt.Sscanf(cr, "bytes %d-%d/%d", &a, &b, &t); n != 3 || err != nil || cr != fmt.Sprintf("bytes %d-%d/%d", a, b, t) {
		writeError(w, http.StatusBadRequest, "bad Content-Range")
		return
	}
	if t != ss.total || b < a || int64(len(body)) != b-a+1 {
		writeError(w, http.StatusBadRequest, "the chunk doesn't match its Content-Range")
		return
	}
	f := s.takeFault(OpChunk, ss.name)
	if s.applyFault(w, r, f) || s.expired(w, id) {
		return
	}
	s.mu.Lock()
	s.maxChunk = max(s.maxChunk, int64(len(body)))
	switch {
	case ss.status != 0:
		// A finished session answers with its outcome.
	case a != int64(len(ss.data)):
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, fmt.Sprintf("the chunk starts at %d, not at the %d bytes persisted", a, len(ss.data)))
		return
	case len(body)%ChunkUnit != 0 && b+1 != t:
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, "a chunk but the last must be a multiple of 256 KiB")
		return
	default:
		keep := len(body)
		if f != nil && (f.Truncate || f.Short) {
			keep = len(body) / 2 / ChunkUnit * ChunkUnit
		}
		ss.data = append(ss.data, body[:keep]...)
		if int64(len(ss.data)) == ss.total {
			s.finishLocked(ss, r.Header.Get("X-Goog-Hash"))
		}
	}
	s.mu.Unlock()
	if f != nil && (f.Drop || f.Truncate) {
		drop(w)
		return
	}
	s.answerSession(w, ss, f)
}

// expired answers 404 if the session is gone (a fault's Before may have
// expired it): true if it answered.
func (s *Server) expired(w http.ResponseWriter, id string) bool {
	s.mu.Lock()
	_, ok := s.sessions[id]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "no such upload session")
	}
	return !ok
}

// finishLocked finishes a session that holds every byte: its checksums
// and precondition are checked, and the object stored, at once.
func (s *Server) finishLocked(ss *session, hashes string) {
	for _, part := range strings.Split(hashes, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch {
		case k == "crc32c" && v != crcOf(ss.data), k == "md5" && v != md5Of(ss.data):
			ss.status, ss.msg = http.StatusBadRequest, k+" mismatch (X-Goog-Hash)"
			return
		}
	}
	switch {
	case ss.crc != "" && ss.crc != crcOf(ss.data):
		ss.status, ss.msg = http.StatusBadRequest, "crc32c mismatch"
		return
	case ss.md5 != "" && ss.md5 != md5Of(ss.data):
		ss.status, ss.msg = http.StatusBadRequest, "md5 mismatch"
		return
	}
	if status, msg := s.preconditionLocked(ss.bucket, ss.name, ss.match); status != 0 {
		ss.status, ss.msg = status, msg
		return
	}
	s.putLocked(ss.bucket, ss.name, ss.data, ss.meta)
	ss.status = http.StatusOK
	ss.data = nil
}

// answerSession answers with a session's state: 308 and the persisted
// range while open, else its outcome.
func (s *Server) answerSession(w http.ResponseWriter, ss *session, f *Fault) {
	s.mu.Lock()
	status, msg, n, name, meta := ss.status, ss.msg, len(ss.data), ss.name, ss.meta
	s.mu.Unlock()
	switch status {
	case 0:
		rng := ""
		if n > 0 {
			rng = fmt.Sprintf("bytes=0-%d", n-1)
		}
		if f != nil && f.Range != "" {
			rng = f.Range
			if rng == "-" {
				rng = ""
			}
		}
		if rng != "" {
			w.Header().Set("Range", rng)
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(308)
	case http.StatusOK:
		body, _ := json.Marshal(map[string]any{"name": name, "metadata": meta})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if f != nil && f.CutAnswer {
			w.WriteHeader(http.StatusOK)
			w.Write(body[:len(body)/2])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			drop(w)
			return
		}
		w.Write(body)
	default:
		writeError(w, status, msg)
	}
}
