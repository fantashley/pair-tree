// Package remotetest is the conformance suite every remote.Remote backend
// runs: see docs/DESIGN.md, "Remote storage interface".
package remotetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/fantashley/pair-tree/internal/remote"
)

// Run runs the suite. newRemote returns an empty remote for each subtest.
func Run(t *testing.T, newRemote func(t *testing.T) remote.Remote) {
	ctx := context.Background()

	put := func(t *testing.T, r remote.Remote, key string, data []byte) bool {
		t.Helper()
		created, err := r.PutIfAbsent(ctx, key, bytes.NewReader(data))
		if err != nil {
			t.Fatalf("PutIfAbsent(%q): %v", key, err)
		}
		return created
	}
	get := func(t *testing.T, r remote.Remote, key string) []byte {
		t.Helper()
		data, err := remote.ReadAll(ctx, r, key)
		if err != nil {
			t.Fatalf("Get(%q): %v", key, err)
		}
		return data
	}

	t.Run("PutGet", func(t *testing.T) {
		r := newRemote(t)
		if !put(t, r, "a/b/c", []byte("hello")) {
			t.Fatal("first put not created")
		}
		if got := get(t, r, "a/b/c"); string(got) != "hello" {
			t.Fatalf("got %q", got)
		}
		if !put(t, r, "empty", nil) {
			t.Fatal("empty put not created")
		}
		if got := get(t, r, "empty"); len(got) != 0 {
			t.Fatalf("empty object reads %q", got)
		}
	})

	t.Run("CreateOnly", func(t *testing.T) {
		r := newRemote(t)
		put(t, r, "gen/000000000001", []byte("first"))
		if put(t, r, "gen/000000000001", []byte("second")) {
			t.Fatal("second put of a key created it")
		}
		if got := get(t, r, "gen/000000000001"); string(got) != "first" {
			t.Fatalf("object changed to %q", got)
		}
	})

	t.Run("RetryAfterLostAnswer", func(t *testing.T) {
		// A put that succeeded but whose caller never heard so retries
		// with the same bytes: it must see the object, unchanged.
		r := newRemote(t)
		put(t, r, "w/wt_x/b/b_1", []byte("batch"))
		if put(t, r, "w/wt_x/b/b_1", []byte("batch")) {
			t.Fatal("retry created the object again")
		}
		if got := get(t, r, "w/wt_x/b/b_1"); string(got) != "batch" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("RacingPuts", func(t *testing.T) {
		r := newRemote(t)
		const n = 16
		var wg sync.WaitGroup
		created := make([]bool, n)
		errs := make([]error, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				created[i], errs[i] = r.PutIfAbsent(ctx, "gen/000000000002", bytes.NewReader([]byte(fmt.Sprintf("writer %d", i))))
			}()
		}
		wg.Wait()
		winner := -1
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("writer %d: %v", i, errs[i])
			}
			if created[i] {
				if winner >= 0 {
					t.Fatalf("writers %d and %d both created the key", winner, i)
				}
				winner = i
			}
		}
		if winner < 0 {
			t.Fatal("no writer created the key")
		}
		if got := get(t, r, "gen/000000000002"); string(got) != fmt.Sprintf("writer %d", winner) {
			t.Fatalf("object holds %q, not the winner's", got)
		}
	})

	t.Run("ConcurrentKeys", func(t *testing.T) {
		// A push uploads many objects at once, some in folders none of
		// them has made yet; a pull reads them at once.
		r := newRemote(t)
		const n = 48
		key := func(i int) string { return fmt.Sprintf("w/wt_%d/b/b_%02d", i%3, i) }
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Go(func() {
				created, err := r.PutIfAbsent(ctx, key(i), bytes.NewReader([]byte(key(i))))
				if err == nil && !created {
					err = errors.New("not created")
				}
				errs[i] = err
			})
		}
		wg.Wait()
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("put %s: %v", key(i), errs[i])
			}
		}
		for i := range n {
			wg.Go(func() {
				data, err := remote.ReadAll(ctx, r, key(i))
				if err == nil && string(data) != key(i) {
					err = fmt.Errorf("reads %q", data)
				}
				errs[i] = err
			})
		}
		wg.Wait()
		for i := range n {
			if errs[i] != nil {
				t.Fatalf("get %s: %v", key(i), errs[i])
			}
		}
	})

	t.Run("ExistsNotFound", func(t *testing.T) {
		r := newRemote(t)
		ok, err := r.Exists(ctx, "blobs/x")
		if err != nil || ok {
			t.Fatalf("Exists before put = %v, %v", ok, err)
		}
		if _, err := r.Get(ctx, "blobs/x"); !errors.Is(err, remote.ErrNotFound) {
			t.Fatalf("Get of a missing key: %v", err)
		}
		put(t, r, "blobs/x", []byte("x"))
		ok, err = r.Exists(ctx, "blobs/x")
		if err != nil || !ok {
			t.Fatalf("Exists after put = %v, %v", ok, err)
		}
		// A key with objects below it is not an object itself.
		put(t, r, "dir/child", []byte("c"))
		if ok, err := r.Exists(ctx, "dir"); err != nil || ok {
			t.Fatalf("Exists(dir) = %v, %v", ok, err)
		}
		if _, err := r.Get(ctx, "dir"); !errors.Is(err, remote.ErrNotFound) {
			t.Fatalf("Get(dir): %v", err)
		}
		if _, err := r.Get(ctx, "blobs/x/y"); !errors.Is(err, remote.ErrNotFound) {
			t.Fatalf("Get below an object: %v", err)
		}
	})

	t.Run("List", func(t *testing.T) {
		r := newRemote(t)
		keys := []string{"w/a/b/2", "w/a/b/1", "w/ab/b/1", "w/a/start", "t/x/b/1", "gen/000000000001"}
		for _, k := range keys {
			put(t, r, k, []byte(k))
		}
		check := func(prefix string, want ...string) {
			t.Helper()
			got, err := r.List(ctx, prefix)
			if err != nil {
				t.Fatalf("List(%q): %v", prefix, err)
			}
			if want == nil {
				want = []string{}
			}
			if got == nil {
				got = []string{}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("List(%q) = %q, want %q", prefix, got, want)
			}
		}
		all := slices.Clone(keys)
		slices.Sort(all)
		check("", all...)
		check("w/a", "w/a/b/1", "w/a/b/2", "w/a/start")
		check("w/a/b", "w/a/b/1", "w/a/b/2")
		check("w/a/start", "w/a/start")
		check("w/nothing")
		check("t", "t/x/b/1")
	})

	t.Run("Delete", func(t *testing.T) {
		r := newRemote(t)
		put(t, r, "w/a/b", []byte("b"))
		put(t, r, "w/a/bc", []byte("bc"))
		put(t, r, "w/x/y/z", []byte("z"))
		if err := r.Delete(ctx, "w/a/b"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, err := r.Get(ctx, "w/a/b"); !errors.Is(err, remote.ErrNotFound) {
			t.Fatalf("Get after Delete: %v", err)
		}
		if ok, err := r.Exists(ctx, "w/a/b"); err != nil || ok {
			t.Fatalf("Exists after Delete = %v, %v", ok, err)
		}
		if got, err := r.List(ctx, "w"); err != nil || !slices.Equal(got, []string{"w/a/bc", "w/x/y/z"}) {
			t.Fatalf("List after Delete = %q, %v", got, err)
		}
		// Missing keys, and a key with objects below it, are no objects:
		// deleting them succeeds and removes nothing.
		for _, k := range []string{"w/a/b", "w/nothing", "w/x/y", "w/x", "w/a/bc/under"} {
			if err := r.Delete(ctx, k); err != nil {
				t.Fatalf("Delete(%q): %v", k, err)
			}
		}
		if got := get(t, r, "w/x/y/z"); string(got) != "z" {
			t.Fatalf("w/x/y/z = %q", got)
		}
		if got := get(t, r, "w/a/bc"); string(got) != "bc" {
			t.Fatalf("w/a/bc = %q", got)
		}
		// A put after a delete creates the object again.
		if !put(t, r, "w/a/b", []byte("again")) {
			t.Fatal("put after Delete didn't create")
		}
		if got := get(t, r, "w/a/b"); string(got) != "again" {
			t.Fatalf("w/a/b = %q", got)
		}
		if err := r.Delete(ctx, "A"); !errors.Is(err, remote.ErrBadKey) {
			t.Fatalf("Delete(A): %v", err)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := r.Delete(cctx, "w/a/b"); err == nil {
			t.Fatal("Delete with a cancelled context succeeded")
		}
		// Concurrent deletes of one key all succeed.
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = r.Delete(ctx, "w/a/b")
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("concurrent Delete: %v", err)
			}
		}
		if ok, err := r.Exists(ctx, "w/a/b"); err != nil || ok {
			t.Fatalf("Exists after concurrent deletes = %v, %v", ok, err)
		}
	})

	t.Run("InvalidKeys", func(t *testing.T) {
		r := newRemote(t)
		for _, k := range []string{"", "/a", "a/", "a//b", "A", "a/../b", "./a", "a b", "a\\b", "é"} {
			if _, err := r.PutIfAbsent(ctx, k, bytes.NewReader(nil)); !errors.Is(err, remote.ErrBadKey) {
				t.Errorf("PutIfAbsent(%q): %v", k, err)
			}
			if _, err := r.Get(ctx, k); !errors.Is(err, remote.ErrBadKey) {
				t.Errorf("Get(%q): %v", k, err)
			}
			if _, err := r.Exists(ctx, k); !errors.Is(err, remote.ErrBadKey) {
				t.Errorf("Exists(%q): %v", k, err)
			}
		}
		if _, err := r.List(ctx, "a//b"); !errors.Is(err, remote.ErrBadKey) {
			t.Errorf("List(a//b): %v", err)
		}
	})

	t.Run("Cancelled", func(t *testing.T) {
		r := newRemote(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if created, err := r.PutIfAbsent(cctx, "k", bytes.NewReader([]byte("x"))); err == nil || created {
			t.Fatalf("put with a cancelled context = %v, %v", created, err)
		}
		if ok, err := r.Exists(ctx, "k"); err != nil || ok {
			t.Fatalf("a cancelled put left an object: %v, %v", ok, err)
		}
		// A reader that fails part way leaves no object either.
		if created, err := r.PutIfAbsent(ctx, "k", io.MultiReader(bytes.NewReader([]byte("part")), errReader{})); err == nil || created {
			t.Fatalf("put from a failing reader = %v, %v", created, err)
		}
		if ok, err := r.Exists(ctx, "k"); err != nil || ok {
			t.Fatalf("a failed put left an object: %v, %v", ok, err)
		}
		if _, err := r.Get(cctx, "k"); err == nil {
			t.Fatal("Get with a cancelled context succeeded")
		}
	})

	t.Run("Large", func(t *testing.T) {
		r := newRemote(t)
		data := make([]byte, 8<<20+13)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		put(t, r, "blobs/large", data)
		if got := get(t, r, "blobs/large"); !bytes.Equal(got, data) {
			t.Fatal("large object read back differently")
		}
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("reader failed") }
