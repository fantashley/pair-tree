// Package gcsfake is an in-process fake of the part of the Google Cloud
// Storage JSON API that remote.GCS uses, with injected faults, for
// tests: multipart uploads with ifGenerationMatch, checksums and custom
// metadata; object metadata, media and deletes; and paginated listing.
package gcsfake

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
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
	OpUpload Op = "upload"
	OpStat   Op = "stat"
	OpMedia  Op = "media"
	OpList   Op = "list"
	OpDelete Op = "delete"
)

// Fault changes how the next matching requests are answered.
type Fault struct {
	Op Op
	// Object, if set, limits it to objects whose names start with it
	// (lists: whose prefix does).
	Object string
	// Times is how many matching requests it applies to (0 means 1).
	Times int
	// Status answers with this status (and doesn't apply an upload).
	Status int
	// Drop applies the request, then closes the connection unanswered.
	Drop bool
	// Hang waits this long (or until the client gives up) before
	// answering normally.
	Hang time.Duration
	// Truncate sends a media answer's headers and half its body, then
	// closes the connection.
	Truncate bool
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

	latency  atomic.Int64 // SetLatency
	mu       sync.Mutex
	inFlight int
	maxIn    int
	buckets  map[string]map[string]*object
	gen      int64
	faults   []*Fault
	counts   map[Op]int
}

// New starts a fake. It is closed when the test ends if t is given.
func New(t interface{ Cleanup(func()) }) *Server {
	s := &Server{buckets: map[string]map[string]*object{}, counts: map[Op]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	if t != nil {
		t.Cleanup(s.Close)
	}
	return s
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
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/upload/storage/v1/b/") && strings.HasSuffix(path, "/o"):
		op = OpUpload
		bucket = strings.TrimSuffix(strings.TrimPrefix(path, "/upload/storage/v1/b/"), "/o")
	case strings.HasPrefix(path, "/storage/v1/b/"):
		rest := strings.TrimPrefix(path, "/storage/v1/b/")
		b, o, _ := strings.Cut(rest, "/")
		bucket = b
		switch {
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
			case r.Method == http.MethodGet && r.URL.Query().Get("alt") == "media":
				op = OpMedia
			case r.Method == http.MethodGet:
				op = OpStat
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
	f := s.takeFault(op, name)
	if s.applyFault(w, r, f) {
		return
	}
	switch op {
	case OpStat:
		s.stat(w, bucket, name, f)
	case OpMedia:
		s.media(w, bucket, name, f)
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

func (s *Server) media(w http.ResponseWriter, bucket, name string, f *Fault) {
	o, ok := s.lookup(bucket, name)
	if !ok {
		writeError(w, http.StatusNotFound, "no such object")
		return
	}
	if f != nil && f.Drop {
		drop(w)
		return
	}
	data := o.data
	w.Header().Set("Content-Type", "application/octet-stream")
	switch {
	case f != nil && f.NoHash:
	case f != nil && f.EmptyHash:
		w.Header().Add("X-Goog-Hash", "crc32c=")
	default:
		w.Header().Add("X-Goog-Hash", "crc32c="+crcOf(data))
		w.Header().Add("X-Goog-Hash", "md5="+md5Of(data))
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	if f != nil && f.Corrupt && len(data) > 0 {
		data = slices.Clone(data)
		data[len(data)/2] ^= 0xff
	}
	if f != nil && f.Truncate {
		w.WriteHeader(http.StatusOK)
		w.Write(data[:len(data)/2])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		drop(w)
		return
	}
	if f != nil && f.Slow > 0 {
		w.WriteHeader(http.StatusOK)
		step := (len(data) + 7) / 8
		for off := 0; off < len(data); off += step {
			time.Sleep(f.Slow)
			w.Write(data[off:min(off+step, len(data))])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
		return
	}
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
