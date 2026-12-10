package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// A managed mount clones large files from existing checkouts on a file
// system with reflinks, instead of inflating each blob and writing it
// (see DESIGN.md, "Cloned files"). A clone is kept only once its own
// bytes hash to the entry's hash; anything else writes the blob.

// cloneMinSize is the smallest file a mount clones: below it a file's
// fsync costs as much as writing it. Tests lower it.
var cloneMinSize int64 = 64 << 10

// maxCloneSources is how many places a mount tries for one file.
const maxCloneSources = 4

// NoReflinkEnv turns cloning off when set to anything but empty.
const NoReflinkEnv = "PAIRTREE_NO_REFLINK"

// cloneFunc clones the open regular file src (st is its fstat) as name in
// the folder dir: a file the umask gives perm (perm already with the
// executable bits a written file of the entry's mode has, before the
// umask), with no flags or extended attributes. created says the entry
// at name is this call's, so the caller removes it if the clone is
// rejected; f is the clone, open for reading, when err is nil.
type cloneFunc func(src int, st *unix.Stat_t, dir *os.Root, name string, perm, umasked fs.FileMode) (f *os.File, created bool, err error)

// cloneSource is a place a file with some hash may be: path in the
// checkout at top, as its last sync recorded it.
type cloneSource struct {
	top  string
	path string
}

// cloner finds and makes clones for one mount.
type cloner struct {
	e       *Engine
	clone   cloneFunc
	umasked fs.FileMode              // the permissions mkdir 0777 gave: 0777 less the umask
	sources map[string][]cloneSource // by hash
	small   map[string]bool          // hashes known to be smaller than cloneMinSize
	trees   map[string]*cloneTree    // source checkouts' tops, by path
	noDev   map[uint64]bool          // source devices that can't clone here
	off     bool                     // cloning is off for the rest of the mount
	tried   int                      // clone calls made, for tests
	cloned  int                      // files cloned
}

// cloneTree is what a mount learnt of a source checkout's top.
type cloneTree struct {
	dev  uint64
	seen bool  // dev is known
	err  error // the top can't be opened
}

// newCloner returns the cloner for a mount of the worktree w from the
// project folder projDir, whose staging folder was made with the
// permissions umasked, for the files of want. It returns nil when there
// is nothing to clone from, or cloning is off.
func (e *Engine) newCloner(w *Worktree, projDir string, want Manifest, umasked fs.FileMode) *cloner {
	if os.Getenv(NoReflinkEnv) != "" {
		return nil
	}
	need := map[string]bool{}
	for p, ent := range want {
		if ent.Type == TypeFile && !IsGenerated(p) {
			need[ent.Hash] = true
		}
	}
	if len(need) == 0 {
		return nil
	}
	c := &cloner{e: e, clone: e.clone, umasked: umasked, sources: map[string][]cloneSource{},
		small: map[string]bool{}, trees: map[string]*cloneTree{}, noDev: map[uint64]bool{}}
	if c.clone == nil {
		c.clone = cloneFile
	}
	seenWT := map[string]bool{}
	seenCO := map[string]bool{}
	add := func(wt *Worktree) {
		if wt == nil || seenWT[wt.ID] {
			return
		}
		seenWT[wt.ID] = true
		cos, err := e.Checkouts(wt)
		if err != nil {
			return
		}
		for _, co := range cos {
			if seenCO[co.ID] || co.Pending != nil || co.Worktree != wt.ID {
				continue
			}
			seenCO[co.ID] = true
			paths := make([]string, 0, len(co.Synced.Manifest))
			for p := range co.Synced.Manifest {
				paths = append(paths, p)
			}
			slices.Sort(paths)
			for _, p := range paths {
				ent := co.Synced.Manifest[p]
				if ent.Type != TypeFile || !need[ent.Hash] || IsGenerated(p) {
					continue
				}
				if co.Stat != nil {
					if st, ok := co.Stat.Files[p]; ok && st.Hash == ent.Hash && st.Size < cloneMinSize {
						c.small[ent.Hash] = true
					}
				}
				if len(c.sources[ent.Hash]) < maxCloneSources*4 {
					c.sources[ent.Hash] = append(c.sources[ent.Hash], cloneSource{top: co.Path, path: p})
				}
			}
		}
	}
	// The worktree's own checkouts, its fork_origin chain, the worktree
	// checked out at the project folder, then the project's others.
	add(w)
	for o := w.ForkOrigin; o != nil && !seenWT[o.Worktree]; {
		ow, err := e.Worktree(o.Worktree)
		if err != nil {
			break
		}
		add(ow)
		o = ow.ForkOrigin
	}
	if pw, _, err := e.CheckoutAt(projDir); err == nil {
		add(pw)
	}
	if all, err := e.ListWorktrees(""); err == nil {
		for i := range all {
			if all[i].Project == w.Project {
				add(&all[i])
			}
		}
	}
	for h := range c.small {
		delete(c.sources, h)
	}
	if len(c.sources) == 0 {
		return nil
	}
	return c
}

// openSource opens src's file read-only without following any link, and
// returns it if it is a regular file. The source checkout's folders are
// opened afresh from its top, which isn't followed if it is a link, and
// closed before it returns, so a mount holds no more descriptors than
// one path's while it clones.
func (c *cloner) openSource(src cloneSource) (int, *unix.Stat_t, error) {
	ct := c.trees[src.top]
	if ct == nil {
		ct = &cloneTree{}
		c.trees[src.top] = ct
	}
	if ct.err != nil {
		return -1, nil, ct.err
	}
	if ct.seen && c.noDev[ct.dev] {
		return -1, nil, unix.EXDEV
	}
	top, err := unix.Open(src.top, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if err != unix.EMFILE && err != unix.ENFILE && err != unix.EINTR {
			ct.err = err
		}
		return -1, nil, err
	}
	var tst unix.Stat_t
	if err := unix.Fstat(top, &tst); err != nil {
		unix.Close(top)
		return -1, nil, err
	}
	ct.dev, ct.seen = uint64(tst.Dev), true
	if c.noDev[ct.dev] {
		unix.Close(top)
		return -1, nil, unix.EXDEV
	}
	t := &dirTree{fds: map[string]int{"": top}, dirty: map[string]bool{}, exact: caseInsensitiveAt(top)}
	defer t.close()
	dfd, name, ok, err := t.parent(src.path, false)
	if err != nil {
		return -1, nil, err
	}
	if !ok {
		return -1, nil, unix.ENOENT
	}
	var fd int
	for {
		fd, err = unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return -1, nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return -1, nil, unix.EINVAL
	}
	return fd, &st, nil
}

// errCloneMismatch says a clone's bytes aren't the entry's.
var errCloneMismatch = errors.New("the clone's contents don't match")

// cloneEntry tries to clone the file ent at p, named name in the folder
// r. It reports whether it did; if not, nothing is left at name and the
// caller writes the blob. An error is one the mount fails with: a
// rejected clone that can't be removed, or a kept one that can't be
// made durable.
func (c *cloner) cloneEntry(r *os.Root, p, name string, ent Entry) (bool, error) {
	if c == nil || c.off || ent.Type != TypeFile || c.small[ent.Hash] {
		return false, nil
	}
	srcs := c.sources[ent.Hash]
	if len(srcs) == 0 {
		return false, nil
	}
	// The blob must be there, so the store stays the authority: a
	// missing one fails the mount as it does without cloning.
	if ok, err := c.e.s.HasBlob(ent.Hash); err != nil || !ok {
		return false, nil
	}
	// The same path first.
	order := make([]cloneSource, 0, len(srcs))
	for _, s := range srcs {
		if s.path == p {
			order = append(order, s)
		}
	}
	for _, s := range srcs {
		if s.path != p {
			order = append(order, s)
		}
	}
	exec := ent.Mode == ModeExecutable
	perm := fs.FileMode(0o666)
	if exec {
		perm = 0o777
	}
	tries := 0
	for _, s := range order {
		if c.off || tries == maxCloneSources {
			break
		}
		src, st, err := c.openSource(s)
		if err != nil {
			continue
		}
		if st.Size < cloneMinSize {
			unix.Close(src)
			if s.path == p {
				// Most likely its size: no clone is worth it.
				c.small[ent.Hash] = true
				return false, nil
			}
			continue
		}
		dev := uint64(st.Dev)
		if c.noDev[dev] {
			unix.Close(src)
			continue
		}
		tries++
		c.tried++
		f, created, err := c.clone(src, st, r, name, perm, c.umasked)
		unix.Close(src)
		if err == nil {
			err = checkClone(f, ent.Hash)
			if err == nil {
				err = fixMode(f, exec)
				if err == nil {
					if err := f.Sync(); err != nil {
						f.Close()
						return false, &os.PathError{Op: "fsync", Path: p, Err: err}
					}
					if err := f.Close(); err != nil {
						return false, err
					}
					c.cloned++
					return true, nil
				}
			}
			f.Close()
		}
		if created {
			if rerr := r.Remove(name); rerr != nil {
				return false, rerr
			}
		}
		switch {
		case errors.Is(err, unix.ENOSYS):
			c.off = true
		case errors.Is(err, unix.EXDEV), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP):
			c.noDev[dev] = true
		}
	}
	return false, nil
}

// checkClone hashes the clone f's bytes, which must be hash.
func checkClone(f *os.File, hash string) error {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, 1<<62)); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != hash {
		return errCloneMismatch
	}
	return nil
}
