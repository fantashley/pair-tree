package remote_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
)

const unit = remote.GCSChunkUnit

// smallChunks sends every object over 256 KiB through a session, in
// 256 KiB chunks.
var smallChunks = remote.GCSResumable{Threshold: unit, Chunk: unit}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// sessionScene is a fake with a remote that uploads in small chunks, and
// an object of four full chunks and a short fifth.
func sessionScene(t *testing.T, retry remote.GCSRetry, res remote.GCSResumable) (*gcsfake.Server, *remote.GCS, []byte) {
	t.Helper()
	s := gcsfake.New(t)
	return s, openFakeWith(t, s, "", retry, res), randomBytes(t, 4*unit+13)
}

// wantStored checks the object at key holds data, put by a resumable
// upload (never multipart), in chunks no larger than chunk.
func wantStored(t *testing.T, s *gcsfake.Server, key string, data []byte, chunk int64) {
	t.Helper()
	got, meta, ok := s.Object(testBucket, key)
	if !ok || !bytes.Equal(got, data) {
		t.Fatalf("stored %d bytes (present %v), want %d", len(got), ok, len(data))
	}
	if meta["pairtree-put"] == "" {
		t.Fatalf("no put ID: %v", meta)
	}
	if n := s.Count(gcsfake.OpUpload); n != 0 {
		t.Fatalf("%d multipart uploads", n)
	}
	if c := s.MaxChunk(); c > chunk {
		t.Fatalf("a chunk of %d bytes, over %d", c, chunk)
	}
}

func TestGCSResumableUpload(t *testing.T) {
	retry := fastRetry
	retry.Attempt = 300 * time.Millisecond
	for _, tc := range []struct {
		name    string
		faults  []gcsfake.Fault
		queries bool
	}{
		{name: "clean"},
		{name: "chunk 503", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Status: 503, Times: 2}}, queries: true},
		{name: "chunk 429", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 2, Status: 429}}, queries: true},
		{name: "middle answer lost", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 2, Drop: true}}, queries: true},
		{name: "final answer lost", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 4, Drop: true}}, queries: true},
		{name: "final answer cut", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 4, CutAnswer: true}}, queries: true},
		{name: "final answer and its query cut", faults: []gcsfake.Fault{
			{Op: gcsfake.OpChunk, Skip: 4, CutAnswer: true},
			{Op: gcsfake.OpQuery, CutAnswer: true},
		}, queries: true},
		{name: "final answer lost, query fails", faults: []gcsfake.Fault{
			{Op: gcsfake.OpChunk, Skip: 4, Drop: true},
			{Op: gcsfake.OpQuery, Status: 503},
			{Op: gcsfake.OpQuery, Drop: true},
			{Op: gcsfake.OpQuery, Hang: time.Minute},
		}, queries: true},
		{name: "chunk cut off", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 1, Truncate: true}}, queries: true},
		{name: "chunk hangs", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 1, Hang: time.Minute}}, queries: true},
		{name: "start fails", faults: []gcsfake.Fault{
			{Op: gcsfake.OpResumable, Status: 503},
			{Op: gcsfake.OpResumable, Drop: true},
			{Op: gcsfake.OpResumable, Status: 429},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, g, data := sessionScene(t, retry, smallChunks)
			for _, f := range tc.faults {
				s.Inject(f)
			}
			if created, err := g.PutIfAbsent(context.Background(), "k", bytes.NewReader(data)); err != nil || !created {
				t.Fatalf("put = %v, %v", created, err)
			}
			if n := s.Pending(); n != 0 {
				t.Fatalf("%d faults unused", n)
			}
			wantStored(t, s, "k", data, unit)
			if q := s.Count(gcsfake.OpQuery); (q > 0) != tc.queries {
				t.Fatalf("%d status queries", q)
			}
			got, err := remote.ReadAll(context.Background(), g, "k")
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("read back: %d bytes, %v", len(got), err)
			}
			// The name is taken now: a session's start says so.
			if created, err := g.PutIfAbsent(context.Background(), "k", bytes.NewReader(data)); err != nil || created {
				t.Fatalf("second put = %v, %v", created, err)
			}
		})
	}
}

// TestGCSResumableDefaults: the defaults keep objects up to 8 MiB
// multipart and send larger ones in 8 MiB chunks.
func TestGCSResumableDefaults(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "", fastRetry)
	ctx := context.Background()
	if _, err := g.PutIfAbsent(ctx, "small", bytes.NewReader(randomBytes(t, 8<<20))); err != nil {
		t.Fatal(err)
	}
	if s.Count(gcsfake.OpUpload) != 1 || s.Count(gcsfake.OpResumable) != 0 {
		t.Fatalf("8 MiB: %d multipart, %d sessions", s.Count(gcsfake.OpUpload), s.Count(gcsfake.OpResumable))
	}
	data := randomBytes(t, 8<<20+1)
	if _, err := g.PutIfAbsent(ctx, "large", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if s.Count(gcsfake.OpResumable) != 1 || s.Count(gcsfake.OpChunk) != 2 || s.MaxChunk() != 8<<20 {
		t.Fatalf("8 MiB + 1: %d sessions, %d chunks, largest %d", s.Count(gcsfake.OpResumable), s.Count(gcsfake.OpChunk), s.MaxChunk())
	}
	for _, res := range []remote.GCSResumable{{Chunk: unit + 1}, {Chunk: -unit}, {Threshold: -1}} {
		if _, err := remote.OpenGCS(ctx, remote.GCSOptions{Bucket: testBucket, Client: s.Client(), Endpoint: s.URL, Resumable: res}); err == nil {
			t.Fatalf("OpenGCS with %+v succeeded", res)
		}
	}
}

// TestGCSResumableProgress: confirmed progress starts the retries over,
// and a session stuck at an offset gives up.
func TestGCSResumableProgress(t *testing.T) {
	retry := fastRetry
	retry.Attempts = 3
	ctx := context.Background()
	// Half-chunk cuts and short acknowledgements, twice as many as the
	// attempts allowed, each persisting 256 KiB.
	for _, f := range []gcsfake.Fault{{Truncate: true}, {Short: true}} {
		s, g, _ := sessionScene(t, retry, remote.GCSResumable{Threshold: unit, Chunk: 2 * unit})
		data := randomBytes(t, 8*unit+13)
		f.Op, f.Times = gcsfake.OpChunk, 6
		s.Inject(f)
		if created, err := g.PutIfAbsent(ctx, "k", bytes.NewReader(data)); err != nil || !created {
			t.Fatalf("put through %+v = %v, %v", f, created, err)
		}
		wantStored(t, s, "k", data, 2*unit)
	}
	// A failure that never lets the offset move ends the call.
	for _, f := range []gcsfake.Fault{{Status: 503}, {Short: true}} {
		s, g, data := sessionScene(t, retry, smallChunks)
		f.Op, f.Times = gcsfake.OpChunk, 1000
		s.Inject(f)
		created, err := g.PutIfAbsent(ctx, "k", bytes.NewReader(data))
		if err == nil || created || !strings.Contains(err.Error(), "giving up after 3 attempts") {
			t.Fatalf("put through %+v = %v, %v", f, created, err)
		}
		if _, _, ok := s.Object(testBucket, "k"); ok {
			t.Fatal("object stored")
		}
	}
}

// TestGCSResumableQueryNotAFailure: the status query after a failed
// chunk that finds nothing kept counts no failure of its own, so a
// chunk failing as many times as the attempts allow, less one, still
// goes through.
func TestGCSResumableQueryNotAFailure(t *testing.T) {
	retry := fastRetry
	retry.Attempts = 3
	s, g, data := sessionScene(t, retry, smallChunks)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpChunk, Status: 503, Times: 2})
	if created, err := g.PutIfAbsent(context.Background(), "k", bytes.NewReader(data)); err != nil || !created {
		t.Fatalf("put = %v, %v", created, err)
	}
	if q := s.Count(gcsfake.OpQuery); q != 2 {
		t.Fatalf("%d status queries, want 2", q)
	}
	wantStored(t, s, "k", data, unit)
}

// TestGCSResumableSettle: how a session's outcome is settled when it
// isn't plainly created.
func TestGCSResumableSettle(t *testing.T) {
	ctx := context.Background()
	other := []byte("someone else's")
	otherMeta := map[string]string{"pairtree-put": "other"}
	competitor := func(s *gcsfake.Server) { s.Put(testBucket, "k", other, otherMeta) }
	isOthers := func(t *testing.T, s *gcsfake.Server) {
		t.Helper()
		if got, _, ok := s.Object(testBucket, "k"); !ok || !bytes.Equal(got, other) {
			t.Fatalf("the other object isn't intact: %q", got)
		}
	}
	for _, tc := range []struct {
		name    string
		setup   func(s *gcsfake.Server)
		faults  []gcsfake.Fault
		created bool
		err     string
		after   func(t *testing.T, s *gcsfake.Server)
	}{
		{name: "taken before the start", setup: competitor, after: func(t *testing.T, s *gcsfake.Server) {
			isOthers(t, s)
			if n := s.Count(gcsfake.OpChunk); n != 0 {
				t.Fatalf("%d chunks sent", n)
			}
		}},
		{name: "taken before the start, 403", setup: func(s *gcsfake.Server) {
			competitor(s)
			s.ForbidOverwrite = true
		}, after: isOthers},
		{name: "taken during the upload", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Before: competitor}}, after: isOthers},
		{name: "taken before the end", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 4, Before: competitor}}, after: isOthers},
		{name: "taken before the end, 403", setup: func(s *gcsfake.Server) { s.ForbidOverwrite = true },
			faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 4, Before: competitor}}, after: isOthers},
		{name: "taken before the end, answer lost", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 4, Before: competitor, Drop: true}}, after: isOthers},
		{name: "final answer lost, session gone", faults: []gcsfake.Fault{
			{Op: gcsfake.OpChunk, Skip: 4, Drop: true},
			{Op: gcsfake.OpQuery, Status: 404},
		}, created: true},
		{name: "final answer lost, session expired", faults: []gcsfake.Fault{
			{Op: gcsfake.OpChunk, Skip: 4, Drop: true},
			{Op: gcsfake.OpQuery, Before: func(s *gcsfake.Server) { s.ExpireSessions() }},
		}, created: true},
		{name: "final chunk failed, session gone", faults: []gcsfake.Fault{
			{Op: gcsfake.OpChunk, Skip: 4, Status: 503},
			{Op: gcsfake.OpQuery, Status: 410},
		}, err: "no object is there"},
		{name: "final chunk failed, session gone, another object", faults: []gcsfake.Fault{
			{Op: gcsfake.OpChunk, Skip: 4, Status: 503, Before: competitor},
			{Op: gcsfake.OpQuery, Status: 404},
		}, err: "isn't this call's", after: isOthers},
		{name: "session gone mid-way", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 2, Status: 404}}, err: "no object is there"},
		{name: "chunk refused", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 1, Status: 400}}, err: "400"},
		{name: "malformed range", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Range: "bytes=0-x"}}, err: "malformed range"},
		{name: "range past the bytes sent", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Range: "bytes=0-999999"}}, err: "past the"},
		{name: "range going back", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Skip: 1, Range: "bytes=0-9"}}, err: "went back"},
		{name: "range not from 0", faults: []gcsfake.Fault{{Op: gcsfake.OpChunk, Range: "bytes=5-9"}}, err: "malformed range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, g, data := sessionScene(t, fastRetry, smallChunks)
			if tc.setup != nil {
				tc.setup(s)
			}
			for _, f := range tc.faults {
				s.Inject(f)
			}
			created, err := g.PutIfAbsent(ctx, "k", bytes.NewReader(data))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("put = %v, %v; want an error with %q", created, err, tc.err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if created != tc.created {
				t.Fatalf("created = %v", created)
			}
			if tc.created {
				wantStored(t, s, "k", data, unit)
			}
			if tc.after != nil {
				tc.after(t, s)
			}
		})
	}
}

// TestGCSSessionElsewhere: a session at another host is refused before
// anything is sent there.
func TestGCSSessionElsewhere(t *testing.T) {
	var hit atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Add(1) }))
	defer elsewhere.Close()
	s, g, data := sessionScene(t, fastRetry, smallChunks)
	s.SessionURL = elsewhere.URL
	if created, err := g.PutIfAbsent(context.Background(), "k", bytes.NewReader(data)); err == nil || created || !strings.Contains(err.Error(), "isn't on the endpoint") || strings.Contains(err.Error(), elsewhere.URL) {
		t.Fatalf("put = %v, %v", created, err)
	}
	if hit.Load() != 0 {
		t.Fatal("a request went to the other host")
	}
}

// TestGCSNoRedirects: no request follows a redirect, which would carry
// the token along.
func TestGCSNoRedirects(t *testing.T) {
	var hit atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	g, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Client: redirect.Client(), Endpoint: redirect.URL, Retry: fastRetry})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Exists(context.Background(), "k"); err == nil {
		t.Fatal("a redirect was an answer")
	}
	if _, err := g.Get(context.Background(), "k"); err == nil {
		t.Fatal("a redirect was an answer")
	}
	if hit.Load() != 0 {
		t.Fatal("a redirect was followed")
	}
}

// TestGCSSessionNotInErrors: an upload that gives up on transport errors
// doesn't name its session.
func TestGCSSessionNotInErrors(t *testing.T) {
	retry := fastRetry
	retry.Attempt = 100 * time.Millisecond
	retry.Attempts = 3
	s, g, data := sessionScene(t, retry, smallChunks)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpChunk, Hang: time.Minute, Times: 1000})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpQuery, Hang: time.Minute, Times: 1000})
	_, err := g.PutIfAbsent(context.Background(), "k", bytes.NewReader(data))
	if err == nil || strings.Contains(err.Error(), "upload_id") || strings.Contains(err.Error(), s.URL) {
		t.Fatalf("put: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("put lost its cause: %v", err)
	}
}

func TestGCSResumedRead(t *testing.T) {
	ctx := context.Background()
	retry := fastRetry
	retry.Attempt = 200 * time.Millisecond
	other := []byte("a replacement")
	for _, tc := range []struct {
		name   string
		faults []gcsfake.Fault
		noGen  bool
		ranged int
		err    string
		notFnd bool
	}{
		{name: "cut once", faults: []gcsfake.Fault{{Op: gcsfake.OpMedia, Truncate: true}}, ranged: 1},
		{name: "cut twice", faults: []gcsfake.Fault{{Op: gcsfake.OpMedia, Truncate: true, Times: 2}}, ranged: 2},
		{name: "cut, then the resume fails", faults: []gcsfake.Fault{
			{Op: gcsfake.OpMedia, Truncate: true},
			{Op: gcsfake.OpMedia, Status: 503},
			{Op: gcsfake.OpMedia, Drop: true},
		}, ranged: 3},
		{name: "stalled before the first byte", faults: []gcsfake.Fault{{Op: gcsfake.OpMedia, Slow: time.Second}}, ranged: 0},
		{name: "cut, then the resume stalls", faults: []gcsfake.Fault{
			{Op: gcsfake.OpMedia, Truncate: true},
			{Op: gcsfake.OpMedia, Slow: time.Second},
		}, ranged: 2},
		{name: "cut, then corrupt", faults: []gcsfake.Fault{
			{Op: gcsfake.OpMedia, Truncate: true},
			{Op: gcsfake.OpMedia, Corrupt: true},
		}, err: "CRC32C"},
		{name: "cut, then replaced", faults: []gcsfake.Fault{
			{Op: gcsfake.OpMedia, Truncate: true},
			{Op: gcsfake.OpMedia, Before: func(s *gcsfake.Server) { s.Put(testBucket, "k", other, nil) }},
		}, err: "replaced"},
		{name: "cut, then deleted", faults: []gcsfake.Fault{
			{Op: gcsfake.OpMedia, Truncate: true},
			{Op: gcsfake.OpMedia, Before: func(s *gcsfake.Server) { s.Delete(testBucket, "k") }},
		}, notFnd: true},
		{name: "cut, no generation", faults: []gcsfake.Fault{{Op: gcsfake.OpMedia, Truncate: true, NoGeneration: true}}, err: "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := gcsfake.New(t)
			g := openFake(t, s, "", retry)
			data := randomBytes(t, 4*unit+13)
			s.Put(testBucket, "k", data, nil)
			for _, f := range tc.faults {
				s.Inject(f)
			}
			got, err := remote.ReadAll(ctx, g, "k")
			switch {
			case tc.notFnd:
				if !errors.Is(err, remote.ErrNotFound) {
					t.Fatalf("read: %v", err)
				}
			case tc.err != "":
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("read: %d bytes, %v; want an error with %q", len(got), err, tc.err)
				}
			default:
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("read: %d bytes, %v", len(got), err)
				}
				if n := s.Ranged(); n != tc.ranged {
					t.Fatalf("%d ranged reads, want %d", n, tc.ranged)
				}
			}
		})
	}
}

// TestGCSResumedReadProgress: each resume that follows 256 KiB of
// progress starts the retries over; cuts with less between them give up.
func TestGCSResumedReadProgress(t *testing.T) {
	ctx := context.Background()
	retry := fastRetry
	retry.Attempts = 3
	s := gcsfake.New(t)
	g := openFake(t, s, "", retry)
	data := randomBytes(t, 16*unit)
	s.Put(testBucket, "k", data, nil)
	// Each cut delivers half of what is left: 2 MiB, 1 MiB, 512 KiB and
	// 256 KiB before the four failures.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Truncate: true, Times: 4})
	if got, err := remote.ReadAll(ctx, g, "k"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read: %d bytes, %v", len(got), err)
	}
	// Small objects make little progress per cut.
	s.Put(testBucket, "small", data[:1000], nil)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Truncate: true, Times: 4})
	if _, err := remote.ReadAll(ctx, g, "small"); err == nil || !strings.Contains(err.Error(), "giving up after 3 attempts") {
		t.Fatalf("read: %v", err)
	}
}

// TestGCSResumedReadRejectedStalls: a resumed answer refused for its
// headers isn't read, so a body that would stall can't hang the read.
func TestGCSResumedReadRejectedStalls(t *testing.T) {
	data := randomBytes(t, 4096)
	var calls atomic.Int32
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Goog-Generation", "7")
		w.Header().Set("X-Goog-Hash", "crc32c=AAAAAA==")
		if calls.Add(1) == 1 {
			// Half the body, then the connection closes.
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data[:len(data)/2])
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		// A range that isn't the one asked for, and a body that never
		// comes.
		w.Header().Set("Content-Range", "bytes 0-9/4096")
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	defer srv.Close()
	defer close(stop)
	g, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Client: srv.Client(), Endpoint: srv.URL, Retry: fastRetry})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := remote.ReadAll(context.Background(), g, "k")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "covers") {
			t.Fatalf("read: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read hung on a refused answer")
	}
}
