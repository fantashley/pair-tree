package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// TrackingRefs returns the remote-tracking refs of the named Git
// remotes (every remote's when remotes is empty), by full name, with the
// objects they point at. Symbolic refs (refs/remotes/R/HEAD) are left
// out.
func (r *Repo) TrackingRefs(ctx context.Context, remotes []string) (map[string]string, error) {
	args := []string{"for-each-ref", "--format=%(refname)%00%(symref)%00%(objectname)"}
	if len(remotes) == 0 {
		args = append(args, "refs/remotes/")
	}
	for _, rem := range remotes {
		args = append(args, "refs/remotes/"+rem+"/")
	}
	out, err := run(ctx, r.Dir, args...)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\x00")
		if len(f) != 3 {
			return nil, fmt.Errorf("git for-each-ref: unexpected line %q", line)
		}
		if f[1] != "" {
			continue
		}
		refs[f[0]] = f[2]
	}
	return refs, nil
}

// RefLogEntry is an entry of a ref's reflog: the value it replaced (Old,
// all zeros for a creation; known only from a reflog file, see
// ReadReflogFile), the value it set, when, and the message saying what
// moved it.
type RefLogEntry struct {
	Old     string    `json:"old,omitempty"`
	New     string    `json:"new"`
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

// Same reports whether two entries are the same: values, time and
// message.
func (e RefLogEntry) Same(o RefLogEntry) bool {
	return e.Old == o.Old && e.New == o.New && e.Time.Equal(o.Time) && e.Message == o.Message
}

// ReadReflogFile reads a reflog file of the files ref storage
// (COMMONDIR/logs/REF), newest first, with each entry's old value. A
// missing file is an error wrapping fs.ErrNotExist.
func ReadReflogFile(path string) ([]RefLogEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []RefLogEntry
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		head, msg, _ := strings.Cut(line, "\t")
		f := strings.Fields(head)
		// OLD NEW NAME <EMAIL> TIME ZONE: the name may hold spaces.
		if len(f) < 4 {
			return nil, fmt.Errorf("reflog %s: unexpected line %q", path, line)
		}
		ts, err := strconv.ParseInt(f[len(f)-2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("reflog %s: unexpected line %q", path, line)
		}
		out = append(out, RefLogEntry{Old: f[0], New: f[1], Time: time.Unix(ts, 0).UTC(), Message: msg})
	}
	slices.Reverse(out)
	return out, nil
}

// RefReflog returns the reflog of ref (a full ref name), newest first,
// whatever the repository's ref storage. A ref without a reflog, or
// that doesn't exist, gives none.
func (r *Repo) RefReflog(ctx context.Context, ref string) ([]RefLogEntry, error) {
	stdout, err := run(ctx, r.Dir, "reflog", "show", "--date=unix", "--format=%H%x00%gd%x00%gs", ref, "--")
	if err != nil {
		if ok, xerr := r.refExists(ctx, ref); xerr == nil && !ok {
			return nil, nil
		}
		return nil, err
	}
	var out []RefLogEntry
	for _, line := range strings.Split(string(stdout), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\x00", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("git reflog show %s: unexpected line %q", ref, line)
		}
		ent := RefLogEntry{New: f[0], Message: f[2]}
		// The selector is NAME@{UNIXTIME}.
		if i := strings.LastIndex(f[1], "@{"); i >= 0 && strings.HasSuffix(f[1], "}") {
			if ts, err := strconv.ParseInt(f[1][i+2:len(f[1])-1], 10, 64); err == nil {
				ent.Time = time.Unix(ts, 0).UTC()
			}
		}
		out = append(out, ent)
	}
	return out, nil
}

func (r *Repo) refExists(ctx context.Context, ref string) (bool, error) {
	_, err := run(ctx, r.Dir, "show-ref", "--verify", "--quiet", ref)
	if err == nil {
		return true, nil
	}
	var ge *Error
	if errors.As(err, &ge) && exitCode(ge.Err) == 1 {
		return false, nil
	}
	return false, err
}
