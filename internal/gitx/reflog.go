package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// ReflogEntry is an entry of a reflog: the ref's old and new values, the
// message saying what moved it, and the entry's whole line.
type ReflogEntry struct {
	Old, New, Message string
	// Time is when the entry was written (zero if unreadable).
	Time time.Time
	Line string
}

// maxReflogTail is how much of the end of a reflog HeadReflog reads at
// most.
const maxReflogTail = 1 << 20

// HeadReflog returns up to n of the newest entries of HEAD's reflog in
// the working tree (a linked worktree has its own), newest first, read
// from at most the last MiB. A missing reflog gives none. Lines that
// don't parse are returned with empty values, so a caller walking the
// entries sees the gap.
func (r *Repo) HeadReflog(ctx context.Context, n int) ([]ReflogEntry, error) {
	p, err := r.GitPath(ctx, "logs/HEAD")
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	for want := int64(4096) * int64(n+1); ; want *= 4 {
		want = min(want, maxReflogTail, size)
		off := size - want
		data := make([]byte, want)
		if _, err := f.ReadAt(data, off); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if off > 0 {
			// The first line read may be cut.
			if i := bytes.IndexByte(data, '\n'); i >= 0 {
				data = data[i+1:]
			} else {
				data = nil
			}
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		var out []ReflogEntry
		for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
			if lines[i] != "" {
				out = append(out, parseReflogLine(lines[i]))
			}
		}
		if len(out) == n || off == 0 || want == maxReflogTail {
			return out, nil
		}
	}
}

// parseReflogLine reads "<old> <new> <ident> <time> <tz>\t<message>".
func parseReflogLine(l string) ReflogEntry {
	head, msg, _ := strings.Cut(l, "\t")
	f := strings.Fields(head)
	if len(f) < 2 || !isOID(f[0]) || !isOID(f[1]) {
		return ReflogEntry{Line: l}
	}
	ent := ReflogEntry{Old: f[0], New: f[1], Message: msg, Line: l}
	if len(f) >= 4 {
		if ts, err := strconv.ParseInt(f[len(f)-2], 10, 64); err == nil {
			ent.Time = time.Unix(ts, 0).UTC()
		}
	}
	return ent
}

// IsZeroOID reports whether s is the all-zero object name (no object).
func IsZeroOID(s string) bool { return isZeroOID(s) }

// ReflogExpiry returns the time before which `git gc` may have expired
// HEAD's reflog entries: the latest cutoff among gc.reflogExpire and
// gc.reflogExpireUnreachable (by default 90 and 30 days ago) and their
// gc.<pattern>.* forms whose pattern matches HEAD (or can't be read), as
// of now. The zero time means never.
//
// A pattern counts unless it can't match HEAD whatever its wildcards
// mean: its literal start (up to a wildcard or escape) isn't a start of
// "HEAD", or it has none and isn't "HEAD".
func (r *Repo) ReflogExpiry(ctx context.Context, now time.Time) (time.Time, error) {
	defaults := map[string]time.Time{
		"reflogexpire":            now.AddDate(0, 0, -90),
		"reflogexpireunreachable": now.AddDate(0, 0, -30),
	}
	var cut time.Time
	out, err := run(ctx, r.Dir, "config", "-z", "--type=expiry-date", "--get-regexp", `^gc\.(.*\.)?reflogexpire(unreachable)?$`)
	if err != nil && exitCode(err) != 1 {
		return time.Time{}, err
	}
	for _, item := range strings.Split(string(out), "\x00") {
		if item == "" {
			continue
		}
		key, val, ok := strings.Cut(item, "\n")
		if !ok {
			return time.Time{}, fmt.Errorf("git config: unexpected entry %q", item)
		}
		rest := strings.TrimPrefix(key, "gc.")
		name := strings.ToLower(rest[strings.LastIndexByte(rest, '.')+1:])
		v, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("git config %s: unexpected value %q", key, val)
		}
		var t time.Time
		switch {
		case v == 0:
			// never
		case v > uint64(now.Unix()):
			t = now // now, or later
		default:
			t = time.Unix(int64(v), 0).UTC()
		}
		if j := strings.LastIndexByte(rest, '.'); j < 0 {
			defaults[name] = t // the last setting wins
			continue
		} else if !mayMatchHEAD(rest[:j]) {
			continue
		}
		if t.After(cut) {
			cut = t
		}
	}
	for _, t := range defaults {
		if t.After(cut) {
			cut = t
		}
	}
	return cut, nil
}

// mayMatchHEAD reports whether a Git ref pattern might match HEAD: only
// its literal start is read, so it errs towards yes.
func mayMatchHEAD(pattern string) bool {
	lit, _, wild := strings.Cut(strings.Map(func(r rune) rune {
		if strings.ContainsRune("*?[\\", r) {
			return 0
		}
		return r
	}, pattern), "\x00")
	if !wild {
		return strings.EqualFold(pattern, "HEAD")
	}
	return len(lit) <= len("HEAD") && strings.EqualFold(lit, "HEAD"[:len(lit)])
}
