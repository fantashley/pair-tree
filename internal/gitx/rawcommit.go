package gitx

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RawCommit is a commit object's identity lines and message, as stored.
type RawCommit struct {
	Parents []string
	// Author and Committer are the header lines' values as stored:
	// "Name <email> seconds zone".
	Author    string
	Committer string
	// Message is everything after the headers, byte for byte.
	Message []byte
}

// Ident splits an author or committer value into its name and email and
// its time, or false.
func Ident(v string) (who string, at time.Time, ok bool) {
	i := strings.LastIndexByte(v, '>')
	if i < 0 {
		return "", time.Time{}, false
	}
	f := strings.Fields(v[i+1:])
	if len(f) != 2 {
		return "", time.Time{}, false
	}
	secs, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return "", time.Time{}, false
	}
	return v[:i+1], time.Unix(secs, 0), true
}

// RawCommits reads the commit objects oids with one `git cat-file
// --batch`. Every one must be a commit the repository holds.
func (r *Repo) RawCommits(ctx context.Context, oids []string) (map[string]RawCommit, error) {
	out := map[string]RawCommit{}
	err := r.readObjects(ctx, oids, "commit", func(oid string, data []byte) error {
		head, msg, ok := bytes.Cut(data, []byte("\n\n"))
		if !ok {
			head, msg = bytes.TrimSuffix(data, []byte("\n")), nil
		}
		var c RawCommit
		for _, line := range strings.Split(string(head), "\n") {
			if strings.HasPrefix(line, " ") {
				continue // a continuation of a multi-line header (gpgsig)
			}
			k, v, _ := strings.Cut(line, " ")
			switch k {
			case "parent":
				c.Parents = append(c.Parents, v)
			case "author":
				c.Author = v
			case "committer":
				c.Committer = v
			}
		}
		if c.Author == "" || c.Committer == "" {
			return fmt.Errorf("commit %s has no author or committer", oid)
		}
		c.Message = msg
		out[oid] = c
		return nil
	})
	return out, err
}

// IsPartialClone reports whether the repository is a partial clone: one
// whose Git may fetch a missing object from a promisor remote by itself
// while it reads (extensions.partialClone set, or a remote with promisor
// true).
func (r *Repo) IsPartialClone(ctx context.Context) (bool, error) {
	out, err := run(ctx, r.Dir, "config", "--get-regexp", `^(extensions\.partialclone|remote\..*\.promisor)$`)
	if err != nil {
		if exitCode(err) == 1 {
			return false, nil
		}
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(line, " ")
		switch {
		case k == "":
		case strings.EqualFold(k, "extensions.partialclone"):
			if v != "" {
				return true, nil
			}
		default:
			if b, ok := parseBool(v); !ok || b {
				return true, nil // an unreadable value: assume the worst
			}
		}
	}
	return false, nil
}

// parseBool reads a Git boolean (a key with no value is true).
func parseBool(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "", "true", "yes", "on", "1":
		return true, true
	case "false", "no", "off", "0":
		return false, true
	}
	return false, false
}

// IsAncestor reports whether commit a is an ancestor of commit b (or b
// itself).
func (r *Repo) IsAncestor(ctx context.Context, a, b string) (bool, error) {
	_, err := run(ctx, r.Dir, "merge-base", "--is-ancestor", "--end-of-options", a, b)
	if err == nil {
		return true, nil
	}
	if ctx.Err() == nil && exitCode(err) == 1 {
		return false, nil
	}
	return false, err
}
