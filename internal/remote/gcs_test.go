package remote_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/remote/remotetest"
)

const testBucket = "pairtree-test"

var fastRetry = remote.GCSRetry{Initial: time.Millisecond, Max: 4 * time.Millisecond, Attempts: 5, Attempt: 5 * time.Second}

func openFake(t *testing.T, s *gcsfake.Server, prefix string, retry remote.GCSRetry) *remote.GCS {
	t.Helper()
	g, err := remote.OpenGCS(context.Background(), remote.GCSOptions{
		Bucket: testBucket, Prefix: prefix, Client: s.Client(), Endpoint: s.URL, Retry: retry,
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGCS(t *testing.T) {
	for _, prefix := range []string{"", "team/pairdb"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			remotetest.Run(t, func(t *testing.T) remote.Remote {
				s := gcsfake.New(t)
				s.PageSize = 2
				s.EmptyPages = true
				if prefix != "" {
					// A sibling prefix's objects are never listed.
					s.Put(testBucket, "team/pairdbx/w/a/start", []byte("other"), nil)
					s.Put(testBucket, "team/other", []byte("other"), nil)
				}
				return openFake(t, s, prefix, fastRetry)
			})
		})
	}
}

func TestGCSObjectNames(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "a/b", fastRetry)
	ctx := context.Background()
	if _, err := g.PutIfAbsent(ctx, "w/x", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	data, meta, ok := s.Object(testBucket, "a/b/w/x")
	if !ok || string(data) != "data" || len(meta["pairtree-put"]) != 32 {
		t.Fatalf("object = %q %v %v", data, meta, ok)
	}
	long := strings.Repeat("x", 1022)
	if _, err := g.PutIfAbsent(ctx, long, strings.NewReader("")); !errors.Is(err, remote.ErrBadKey) {
		t.Fatalf("over-long name: %v", err)
	}
	if g.URL() != "gs://"+testBucket+"/a/b" {
		t.Fatalf("URL %s", g.URL())
	}
}

func put(t *testing.T, g remote.Remote, key, data string) (bool, error) {
	t.Helper()
	return g.PutIfAbsent(context.Background(), key, strings.NewReader(data))
}

func TestGCSLostAnswer(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "", fastRetry)
	// The write is applied, the answer lost: the retry's 412 is our own.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Drop: true})
	created, err := put(t, g, "gen/000000000001", "mine")
	if err != nil || !created {
		t.Fatalf("lost answer: created %v, %v", created, err)
	}
	if s.Count(gcsfake.OpUpload) != 2 || s.Count(gcsfake.OpStat) != 1 {
		t.Fatalf("uploads %d, stats %d", s.Count(gcsfake.OpUpload), s.Count(gcsfake.OpStat))
	}
	// A first-attempt 412 is someone else's, without a look.
	created, err = put(t, g, "gen/000000000001", "mine")
	if err != nil || created {
		t.Fatalf("second put: created %v, %v", created, err)
	}
	if s.Count(gcsfake.OpStat) != 1 {
		t.Fatal("a first-attempt 412 read the metadata")
	}
}

func TestGCSCompetingWriterSameBytes(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "", fastRetry)
	// Our first attempt fails with a 5xx (outcome unknown); meanwhile
	// another writer creates the same bytes. Not ours: created false.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Status: http.StatusServiceUnavailable, Before: func(s *gcsfake.Server) {
		s.Put(testBucket, "gen/000000000002", []byte("same"), map[string]string{"pairtree-put": "theirs"})
	}})
	created, err := put(t, g, "gen/000000000002", "same")
	if err != nil || created {
		t.Fatalf("created %v, %v", created, err)
	}
	if _, meta, _ := s.Object(testBucket, "gen/000000000002"); meta["pairtree-put"] != "theirs" {
		t.Fatal("the other writer's object changed")
	}
}

func TestGCSLostAnswerUnverifiable(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "", fastRetry)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Drop: true})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpStat, Status: http.StatusBadRequest})
	if created, err := put(t, g, "k", "x"); err == nil || created {
		t.Fatalf("unverifiable lost answer: created %v, %v", created, err)
	}
}

func TestGCSRetries(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "", fastRetry)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Status: http.StatusTooManyRequests})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Status: http.StatusBadGateway})
	if created, err := put(t, g, "a", "x"); err != nil || !created {
		t.Fatalf("after transient errors: %v, %v", created, err)
	}
	if n := s.Count(gcsfake.OpUpload); n != 3 {
		t.Fatalf("%d uploads", n)
	}
	// Retries run out.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Status: http.StatusServiceUnavailable, Times: 5})
	if _, err := put(t, g, "b", "x"); err == nil || !strings.Contains(err.Error(), "giving up after 5 attempts") {
		t.Fatalf("exhausted retries: %v", err)
	}
	// A refusal isn't retried.
	before := s.Count(gcsfake.OpUpload)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Status: http.StatusBadRequest})
	var gerr *remote.GCSError
	if _, err := put(t, g, "c", "x"); !errors.As(err, &gerr) || gerr.Status != http.StatusBadRequest {
		t.Fatalf("400: %v", err)
	}
	if s.Count(gcsfake.OpUpload) != before+1 {
		t.Fatal("a 400 was retried")
	}
	if ok, _ := g.Exists(context.Background(), "c"); ok {
		t.Fatal("a refused put left an object")
	}
	// Reads and lists retry too.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpStat, Status: http.StatusInternalServerError})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Status: http.StatusGatewayTimeout})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpList, Drop: true})
	ctx := context.Background()
	if ok, err := g.Exists(ctx, "a"); err != nil || !ok {
		t.Fatalf("Exists: %v %v", ok, err)
	}
	if data, err := remote.ReadAll(ctx, g, "a"); err != nil || string(data) != "x" {
		t.Fatalf("Get: %q %v", data, err)
	}
	if keys, err := g.List(ctx, ""); err != nil || len(keys) != 1 {
		t.Fatalf("List: %v %v", keys, err)
	}
}

func TestGCSAttemptTimeout(t *testing.T) {
	s := gcsfake.New(t)
	retry := fastRetry
	retry.Attempt = 100 * time.Millisecond
	g := openFake(t, s, "", retry)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Hang: time.Minute})
	start := time.Now()
	if created, err := put(t, g, "k", "x"); err != nil || !created {
		t.Fatalf("after a hung attempt: %v, %v", created, err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the hung attempt wasn't cut short")
	}
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Hang: time.Minute})
	if data, err := remote.ReadAll(context.Background(), g, "k"); err != nil || string(data) != "x" {
		t.Fatalf("Get after a hung attempt: %q %v", data, err)
	}
	// A body that keeps arriving, past the attempt's timeout in all but
	// never idle for that long, is read whole in one attempt.
	if _, err := put(t, g, "slow", strings.Repeat("slow bytes ", 100)); err != nil {
		t.Fatal(err)
	}
	media := s.Count(gcsfake.OpMedia)
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Slow: 40 * time.Millisecond})
	if data, err := remote.ReadAll(context.Background(), g, "slow"); err != nil || len(data) != 1100 {
		t.Fatalf("slow body: %d bytes, %v", len(data), err)
	}
	if s.Count(gcsfake.OpMedia) != media+1 {
		t.Fatal("a slow body was fetched again")
	}
}

func TestGCSForbiddenOverwrite(t *testing.T) {
	s := gcsfake.New(t)
	s.ForbidOverwrite = true
	g := openFake(t, s, "", fastRetry)
	if created, err := put(t, g, "k", "first"); err != nil || !created {
		t.Fatal(created, err)
	}
	if created, err := put(t, g, "k", "second"); err != nil || created {
		t.Fatalf("403 for an existing name: %v, %v", created, err)
	}
	// A 403 with nothing there is an error.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Status: http.StatusForbidden})
	var gerr *remote.GCSError
	if _, err := put(t, g, "j", "x"); !errors.As(err, &gerr) || gerr.Status != http.StatusForbidden {
		t.Fatalf("403 with no object: %v", err)
	}
}

func TestGCSGetDamage(t *testing.T) {
	s := gcsfake.New(t)
	g := openFake(t, s, "", fastRetry)
	ctx := context.Background()
	if _, err := put(t, g, "k", "some bytes to read"); err != nil {
		t.Fatal(err)
	}
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Corrupt: true})
	if _, err := remote.ReadAll(ctx, g, "k"); err == nil || !strings.Contains(err.Error(), "CRC32C") {
		t.Fatalf("corrupt body: %v", err)
	}
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Truncate: true})
	if _, err := remote.ReadAll(ctx, g, "k"); err == nil {
		t.Fatal("truncated body read without an error")
	}
	// A body nothing can check isn't accepted.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, NoHash: true})
	if _, err := remote.ReadAll(ctx, g, "k"); err == nil || !strings.Contains(err.Error(), "no CRC32C") {
		t.Fatalf("no hash: %v", err)
	}
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, EmptyHash: true})
	if _, err := remote.ReadAll(ctx, g, "k"); err == nil || !strings.Contains(err.Error(), "no CRC32C") {
		t.Fatalf("empty hash: %v", err)
	}
}

func TestGCSPausedReader(t *testing.T) {
	s := gcsfake.New(t)
	retry := fastRetry
	retry.Attempt = 100 * time.Millisecond
	g := openFake(t, s, "", retry)
	ctx := context.Background()
	data := strings.Repeat("0123456789", 1000)
	if _, err := put(t, g, "k", data); err != nil {
		t.Fatal(err)
	}
	// A caller that holds the body without reading, longer than the
	// timeout, after the answer and between reads, loses nothing.
	rc, err := g.Get(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	time.Sleep(300 * time.Millisecond)
	head := make([]byte, 10)
	if _, err := io.ReadFull(rc, head); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	rest, err := io.ReadAll(rc)
	if err != nil || string(head)+string(rest) != data {
		t.Fatalf("paused read: %d bytes, %v", len(head)+len(rest), err)
	}
}

func TestGCSTokenTimeout(t *testing.T) {
	// A token endpoint that accepts the request and never answers is cut
	// off by the attempt's timeout, so a call gives up instead of hanging.
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // so the server sees the client leave
		<-r.Context().Done()
	}))
	defer stall.Close()
	creds := filepath.Join(t.TempDir(), "adc.json")
	os.WriteFile(creds, []byte(`{"type":"authorized_user","client_id":"id","client_secret":"secret","refresh_token":"token","token_uri":"`+stall.URL+`"}`), 0o600)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", creds)
	s := gcsfake.New(t)
	retry := fastRetry
	retry.Attempt = 100 * time.Millisecond
	retry.Attempts = 2
	g, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Endpoint: s.URL, Retry: retry})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := g.Exists(context.Background(), "k"); err == nil {
		t.Fatal("Exists succeeded without a token")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("a stalled token request took %v", d)
	}
	if s.Count(gcsfake.OpStat) != 0 {
		t.Fatal("a request went out without a token")
	}
	// A call's context ending stops it waiting for the token at once,
	// well before the token request's own timeout.
	retry.Attempt = 3 * time.Second
	g, err = remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Endpoint: s.URL, Retry: retry})
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := g.Exists(cctx, "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Exists past its deadline: %v", err)
	}
	// Waiting for the token request would take its whole timeout: half
	// of it still leaves the 200ms deadline plenty of room.
	if d := time.Since(start); d >= retry.Attempt/2 {
		t.Fatalf("a cancelled call waited %v for its token", d)
	}
}

func TestGCSErrorBodyStall(t *testing.T) {
	// An error answer whose body stalls is cut off by the watchdog, then
	// retried.
	s := gcsfake.New(t)
	retry := fastRetry
	retry.Attempt = 100 * time.Millisecond
	g := openFake(t, s, "", retry)
	if _, err := put(t, g, "k", "x"); err != nil {
		t.Fatal(err)
	}
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, StallError: http.StatusServiceUnavailable})
	start := time.Now()
	if data, err := remote.ReadAll(context.Background(), g, "k"); err != nil || string(data) != "x" {
		t.Fatalf("after a stalled error body: %q %v", data, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("a stalled error body took %v", d)
	}
}

func TestGCSOccupied(t *testing.T) {
	s := gcsfake.New(t)
	s.EmptyPages = true
	g := openFake(t, s, "p", fastRetry)
	ctx := context.Background()
	if ok, err := g.Occupied(ctx); err != nil || ok {
		t.Fatalf("empty: %v %v", ok, err)
	}
	s.Put(testBucket, "px/a", nil, nil)
	if ok, err := g.Occupied(ctx); err != nil || ok {
		t.Fatalf("sibling counted: %v %v", ok, err)
	}
	s.Put(testBucket, "p/NOT A KEY", nil, nil)
	if ok, err := g.Occupied(ctx); err != nil || !ok {
		t.Fatalf("occupied: %v %v", ok, err)
	}
}

func TestGCSNames(t *testing.T) {
	for _, b := range []string{"abc", "my-bucket_1", "a.b.c", strings.Repeat("a", 63)} {
		if err := remote.CheckBucket(b); err != nil {
			t.Errorf("CheckBucket(%q): %v", b, err)
		}
	}
	for _, b := range []string{"", "ab", "Abc", "-abc", "abc-", strings.Repeat("a", 64), "a..b", "a b", "a/b"} {
		if err := remote.CheckBucket(b); err == nil {
			t.Errorf("CheckBucket(%q) passed", b)
		}
	}
	for in, want := range map[string][2]string{
		"gs://bkt":         {"bkt", ""},
		"gs://bkt/":        {"bkt", ""},
		"gs://bkt/a/b":     {"bkt", "a/b"},
		"gs://bkt/a/b/":    {"bkt", "a/b"},
		"gs://my.bkt/team": {"my.bkt", "team"},
	} {
		b, p, err := remote.ParseGCSURL(in)
		if err != nil || b != want[0] || p != want[1] {
			t.Errorf("ParseGCSURL(%q) = %q, %q, %v", in, b, p, err)
		}
	}
	for _, in := range []string{"bkt", "s3://bkt", "gs://", "gs://B", "gs://bkt//a", "gs://bkt/A", "gs://bkt/a/../b", "gs://bkt//", "gs://bkt/a//", "gs://bkt/" + strings.Repeat("p", 257)} {
		if _, _, err := remote.ParseGCSURL(in); err == nil {
			t.Errorf("ParseGCSURL(%q) passed", in)
		}
	}
}

func TestGCSNoCredentials(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", t.TempDir()+"/missing.json")
	if _, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket}); !errors.Is(err, remote.ErrNoCredentials) {
		t.Fatalf("OpenGCS without credentials: %v", err)
	}
}

// TestGCSLive runs the conformance suite against a real bucket, with
// Application Default Credentials, when PAIRTREE_TEST_GCS_BUCKET is
// BUCKET[/PREFIX]. Each subtest works under a fresh random prefix below
// it and deletes its objects afterwards (if the principal may delete).
func TestGCSLive(t *testing.T) {
	target := os.Getenv("PAIRTREE_TEST_GCS_BUCKET")
	if target == "" {
		t.Skip("set PAIRTREE_TEST_GCS_BUCKET=BUCKET[/PREFIX] to run against a real bucket")
	}
	bucket, base, err := remote.ParseGCSURL("gs://" + strings.TrimPrefix(target, "gs://"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	open := func(t *testing.T) *remote.GCS {
		var b [6]byte
		rand.Read(b[:])
		prefix := "pairtree-test-" + hex.EncodeToString(b[:])
		if base != "" {
			prefix = base + "/" + prefix
		}
		g, err := remote.OpenGCS(ctx, remote.GCSOptions{Bucket: bucket, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("using %s", g.URL())
		t.Cleanup(func() {
			keys, err := g.List(ctx, "")
			if err != nil {
				t.Logf("cleanup: %v", err)
				return
			}
			for _, k := range keys {
				if err := remote.DeleteGCSObject(ctx, g, k); err != nil {
					t.Logf("cleanup (objects are left under %s): %v", g.URL(), err)
					return
				}
			}
		})
		return g
	}
	remotetest.Run(t, func(t *testing.T) remote.Remote { return open(t) })
	t.Run("Occupied", func(t *testing.T) {
		g := open(t)
		if ok, err := g.Occupied(ctx); err != nil || ok {
			t.Fatalf("fresh prefix occupied: %v %v", ok, err)
		}
		if _, err := g.PutIfAbsent(ctx, "x", bytes.NewReader([]byte("x"))); err != nil {
			t.Fatal(err)
		}
		if ok, err := g.Occupied(ctx); err != nil || !ok {
			t.Fatalf("occupied: %v %v", ok, err)
		}
		rc, err := g.Get(ctx, "x")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, rc)
		rc.Close()
	})
}
