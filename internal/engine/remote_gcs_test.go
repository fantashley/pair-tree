package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/store"
)

const gcsTestBucket = "pairtree-test"

// useGCSFake points e's GCS remotes at the fake server, with quick
// retries.
func useGCSFake(e *Engine, s *gcsfake.Server) {
	e.gcsOptions = func(o *remote.GCSOptions) {
		o.Endpoint = s.URL
		o.Client = s.Client()
		o.Retry = remote.GCSRetry{Initial: time.Millisecond, Max: 4 * time.Millisecond, Attempt: 5 * time.Second}
	}
}

// twoMachinesGCS is twoMachines with the "shared" remote a GCS prefix
// served by a fake.
func twoMachinesGCS(t *testing.T) (a, b *machine, s *gcsfake.Server) {
	t.Helper()
	s = gcsfake.New(t)
	s.PageSize = 3
	a, b, _ = twoMachines(t)
	for _, m := range []*machine{a, b} {
		ctx := context.Background()
		if err := m.e.RemoteRemove(ctx, "shared"); err != nil {
			t.Fatal(err)
		}
		useGCSFake(m.e, s)
		if _, err := m.e.RemoteAdd(ctx, "shared", "gs://"+gcsTestBucket+"/team/pairdb"); err != nil {
			t.Fatal(err)
		}
	}
	return a, b, s
}

func TestRemoteGCSRoundTrip(t *testing.T) {
	a, b, s := twoMachinesGCS(t)
	wt, thread, coA := a.start(t)
	a.work(t, thread, coA, "src/feature.go", "package main\n\nfunc feature() {}\n")
	// The generation's create loses its answer: the push still succeeds,
	// recognizing its own object.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpUpload, Object: "team/pairdb/gen/", Drop: true})
	if res := a.push(t); res.Gen != 1 {
		t.Fatalf("push: %+v", res)
	}
	if s.Pending() != 0 {
		t.Fatal("the generation's upload never lost its answer")
	}
	if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", "push-pending.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("push intent left: %v", err)
	}
	if again := a.push(t); !again.UpToDate {
		t.Fatalf("second push: %+v", again)
	}
	pr := b.pull(t)
	if !slices.Contains(pr.Imported, threadKey(thread)) || !slices.Contains(pr.Imported, worktreeKey(wt)) {
		t.Fatalf("pull imported %v", pr.Imported)
	}
	sameHistory(t, a, b)
	wantStates(t, b, map[string]string{worktreeKey(wt): RemoteInSync, threadKey(thread): RemoteInSync})
	for _, n := range s.Names(gcsTestBucket) {
		if !strings.HasPrefix(n, "team/pairdb/") {
			t.Errorf("object %s outside the prefix", n)
		}
	}
}

func TestRemoteAddGCS(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
	if err != nil {
		t.Fatal(err)
	}
	e := New(st)
	s := gcsfake.New(t)
	useGCSFake(e, s)
	ctx := context.Background()
	c, err := e.RemoteAdd(ctx, "one", "gs://"+gcsTestBucket+"/a")
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != RemoteKindGCS || c.Location() != "gs://"+gcsTestBucket+"/a" {
		t.Fatalf("config %+v", c)
	}
	if data, _, ok := s.Object(gcsTestBucket, "a/format.json"); !ok || checkFormat(data) != nil {
		t.Fatalf("format.json = %q, %v", data, ok)
	}
	// remote.json names the bucket and prefix, nothing else.
	raw, err := os.ReadFile(filepath.Join(st.Root(), "remotes", "one", "remote.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"name": "one", "kind": "gcs", "bucket": gcsTestBucket, "prefix": "a"}
	if len(fields) != len(want) {
		t.Fatalf("remote.json = %s", raw)
	}
	for k, v := range want {
		if fields[k] != v {
			t.Fatalf("remote.json = %s", raw)
		}
	}
	// Another machine's remote is used as it is; a whole bucket works.
	if _, err := e.RemoteAdd(ctx, "two", "gs://"+gcsTestBucket+"/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RemoteAdd(ctx, "whole", "gs://other-bucket"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Object("other-bucket", "format.json"); !ok {
		t.Fatal("no format.json at the bucket's top")
	}
	// A prefix holding anything else, even names that aren't keys, is
	// refused, and nothing is written there.
	s.Put(gcsTestBucket, "b/Report.txt", []byte("not ours"), nil)
	if _, err := e.RemoteAdd(ctx, "three", "gs://"+gcsTestBucket+"/b"); !errors.Is(err, ErrRemoteOccupied) {
		t.Fatalf("occupied prefix: %v", err)
	}
	if _, _, ok := s.Object(gcsTestBucket, "b/format.json"); ok {
		t.Fatal("format.json written into an occupied prefix")
	}
	if _, err := e.Remote("three"); !errors.Is(err, ErrNoRemote) {
		t.Fatalf("refused remote configured: %v", err)
	}
	// ...unless a remote's format appears there meanwhile.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpList, Before: func(s *gcsfake.Server) {
		s.Put(gcsTestBucket, "b/format.json", formatObject(), nil)
	}})
	if _, err := e.RemoteAdd(ctx, "three", "gs://"+gcsTestBucket+"/b"); err != nil {
		t.Fatalf("prefix made a remote meanwhile: %v", err)
	}
	if s.Pending() != 0 {
		t.Fatal("the format never appeared meanwhile")
	}
	// An unknown format is refused.
	s.Put(gcsTestBucket, "c/format.json", []byte(`{"format":99}`), nil)
	if _, err := e.RemoteAdd(ctx, "four", "gs://"+gcsTestBucket+"/c"); err == nil || !strings.Contains(err.Error(), "unknown remote format") {
		t.Fatalf("unknown format: %v", err)
	}
	// Bad URLs.
	for _, u := range []string{"gs://B", "gs://" + gcsTestBucket + "/A"} {
		if _, err := e.RemoteAdd(ctx, "five", u); err == nil {
			t.Fatalf("RemoteAdd(%s) passed", u)
		}
	}
	all, err := e.Remotes()
	if err != nil || len(all) != 4 {
		t.Fatalf("remotes %v, %v", all, err)
	}
}
