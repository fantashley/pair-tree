package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrNoHead is returned by SubmoduleHead for a folder that holds no
// repository of its own, or one whose HEAD names no commit.
var ErrNoHead = errors.New("no repository with a commit checked out")

// SubmoduleHead returns the commit checked out in the repository whose
// top level is dir: a submodule's folder, say. Git's search for a
// repository stops at dir (GIT_CEILING_DIRECTORIES is its parent), so a
// folder without a repository of its own is ErrNoHead, never the
// repository around it; so is a repository whose HEAD names no commit.
func SubmoduleHead(ctx context.Context, dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("submodule %s: path must be absolute", dir)
	}
	cmd := command(ctx, dir, "rev-parse", "--show-toplevel", "--verify", "--quiet", "HEAD^{commit}")
	cmd.Env = append(cmd.Env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var ee interface{ ExitCode() int }
		if errors.As(err, &ee) {
			return "", fmt.Errorf("%s: %w", dir, ErrNoHead)
		}
		return "", &Error{Args: []string{"rev-parse"}, Stderr: stderr.String(), Err: err}
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 2 || !isOID(lines[1]) {
		return "", fmt.Errorf("%s: %w", dir, ErrNoHead)
	}
	if !sameDir(lines[0], dir) {
		return "", fmt.Errorf("%s: %w", dir, ErrNoHead)
	}
	return lines[1], nil
}

// IndexGitlink is a gitlink to stage in the index: the submodule at Path
// at commit OID, or, with OID "", no entry at Path.
type IndexGitlink struct {
	Path string
	OID  string
}

// SetIndexGitlinks stages gitlinks in the index: each at its commit,
// replacing a file there or the entries of a folder there, or, for one
// with no OID, removing the entry. The working tree isn't touched.
func (r *Repo) SetIndexGitlinks(ctx context.Context, links []IndexGitlink) error {
	if len(links) == 0 {
		return nil
	}
	for _, l := range links {
		var err error
		if l.OID == "" {
			_, err = run(ctx, r.Dir, "update-index", "--force-remove", "--", l.Path)
		} else {
			if !isOID(l.OID) {
				return fmt.Errorf("gitlink %s: bad commit %q", l.Path, l.OID)
			}
			// Entries of a folder at the path go first: --replace only
			// replaces a file at the path itself or above it.
			if _, err = run(ctx, r.Dir, "rm", "--cached", "-r", "--quiet", "--ignore-unmatch", "--", ":(literal)"+l.Path+"/"); err == nil {
				_, err = run(ctx, r.Dir, "update-index", "--add", "--replace", "--cacheinfo", ModeGitlink+","+l.OID+","+l.Path)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// SubmoduleNames reads a .gitmodules file and returns each submodule's
// name by its path. A missing file has none; anything there but a
// regular file (a link is never followed) is an error.
func SubmoduleNames(ctx context.Context, file string) (map[string]string, error) {
	fi, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(file))
	}
	out, err := run(ctx, filepath.Dir(file), "config", "--null", "--file", file, "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		if ctx.Err() == nil && exitCode(err) == 1 {
			return map[string]string{}, nil // no such keys
		}
		return nil, err
	}
	names := map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00") {
		key, value, ok := strings.Cut(rec, "\n")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		if _, dup := names[value]; !dup {
			names[value] = name
		}
	}
	return names, nil
}

// InitSubmodule runs `git submodule init` for the submodule at path,
// which copies its URL from .gitmodules into the repository's config
// (resolving a relative one against the default remote), and returns that
// URL.
func (r *Repo) InitSubmodule(ctx context.Context, path, name string) (string, error) {
	if _, err := run(ctx, r.Dir, "--literal-pathspecs", "submodule", "--quiet", "init", "--", path); err != nil {
		return "", err
	}
	url, ok, err := r.Config(ctx, "submodule."+name+".url")
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("submodule %s has no URL", path)
	}
	return url, nil
}

// AbsorbGitDir moves the repository of the submodule at path into the
// superproject's .git/modules, linked with relative paths.
func (r *Repo) AbsorbGitDir(ctx context.Context, path string) error {
	_, err := run(ctx, r.Dir, "--literal-pathspecs", "submodule", "--quiet", "absorbgitdirs", "--", path)
	return err
}

// SetRemoteURL sets a remote's URL.
func (r *Repo) SetRemoteURL(ctx context.Context, name, url string) error {
	_, err := run(ctx, r.Dir, "remote", "set-url", "--", name, url)
	return hideURL(err, url)
}

// CheckoutDetached checks commit out with a detached HEAD, in a
// repository whose working tree holds nothing yet.
func (r *Repo) CheckoutDetached(ctx context.Context, commit string) error {
	_, err := run(ctx, r.Dir, "checkout", "--quiet", "--detach", "--no-recurse-submodules", commit)
	return err
}

// OIDLength returns the length, in hex digits, of the repository's
// object ids: 40 for SHA-1, 64 for SHA-256.
func (r *Repo) OIDLength(ctx context.Context) (int, error) {
	out, err := run(ctx, r.Dir, "rev-parse", "--show-object-format")
	if err != nil {
		return 0, err
	}
	switch f := strings.TrimSpace(string(out)); f {
	case "sha1":
		return 40, nil
	case "sha256":
		return 64, nil
	default:
		return 0, fmt.Errorf("unknown object format %q", f)
	}
}

// HasGitlinks reports whether commit's tree has a gitlink anywhere.
func (r *Repo) HasGitlinks(ctx context.Context, commit string) (bool, error) {
	entries, err := r.LsTree(ctx, commit)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Mode == ModeGitlink {
			return true, nil
		}
	}
	return false, nil
}

// RemoveConfigSection removes a section of the repository's config; one
// that isn't there is not an error.
func (r *Repo) RemoveConfigSection(ctx context.Context, section string) error {
	_, err := run(ctx, r.Dir, "config", "--local", "--remove-section", section)
	if err != nil && ctx.Err() == nil {
		var gerr *Error
		if errors.As(err, &gerr) && strings.Contains(gerr.Stderr, "no such section") {
			return nil
		}
	}
	return err
}
