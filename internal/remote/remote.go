// Package remote is the storage interface behind PairDB remotes: a flat
// namespace of immutable objects that are created once and never
// changed; only remote garbage collection removes one, once nothing can
// name it. The replication model on top of it (generations, batch
// objects, receipts) lives in the engine; see docs/DESIGN.md, "Remotes".
//
// A backend implements Remote. Every backend runs the conformance suite
// in package remotetest.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrNotFound is returned by Get for a key that doesn't exist.
var ErrNotFound = errors.New("object not found")

// ErrBadKey is wrapped by the error returned for an invalid key.
var ErrBadKey = errors.New("invalid object key")

// Remote is a store of immutable objects.
//
// Durability: an object PutIfAbsent created or reported existing, and an
// object Get or Exists reports, is complete and durable when the call
// returns, so nothing can depend on an object a crash could take back.
// List promises neither.
type Remote interface {
	// PutIfAbsent stores r's bytes as key unless key exists. It returns
	// created false, and leaves the object as it was, when it does.
	PutIfAbsent(ctx context.Context, key string, r io.Reader) (created bool, err error)
	// Get returns the object's bytes, or an error wrapping ErrNotFound.
	// The caller closes the reader.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// Exists reports whether key exists, without reading it.
	Exists(ctx context.Context, key string) (bool, error)
	// List returns every key equal to prefix or below it (by whole
	// segments: "w/a" lists "w/a/x", not "w/ab/x"), sorted. An empty
	// prefix lists every key.
	List(ctx context.Context, prefix string) ([]string, error)
	// Delete removes the object key, if it exists: a missing key isn't
	// an error, and nothing below key is touched. Once it returns, the
	// removal is durable.
	Delete(ctx context.Context, key string) error
}

// MaxKeyLen bounds a key's length.
const MaxKeyLen = 1024

// CheckKey returns an error wrapping ErrBadKey unless key is a valid
// object key: segments of lowercase ASCII letters, digits, '_', '.' and
// '-', joined by '/', none empty, "." or "..". Each key is checked on its
// own: PairDB never uses both a key and a key below it ("a" and "a/b"),
// and whether a backend accepts the pair is its own (a folder refuses the
// second, GCS accepts it).
func CheckKey(key string) error {
	if key == "" || len(key) > MaxKeyLen {
		return fmt.Errorf("%w: %q", ErrBadKey, key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: %q", ErrBadKey, key)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
				return fmt.Errorf("%w: %q", ErrBadKey, key)
			}
		}
	}
	return nil
}

// checkPrefix validates a List prefix: empty, or a valid key.
func checkPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	return CheckKey(prefix)
}

// under reports whether key is prefix or below it, by whole segments.
func under(key, prefix string) bool {
	return prefix == "" || key == prefix || strings.HasPrefix(key, prefix+"/")
}

// ReadAll reads the whole object at key.
func ReadAll(ctx context.Context, r Remote, key string) ([]byte, error) {
	rc, err := r.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}
