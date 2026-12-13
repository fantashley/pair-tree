package web

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/engine"
)

// Limits of the comparison pages. Variables so tests can lower them.
var (
	// MaxDiffFiles is how many changed files a comparison lists.
	MaxDiffFiles = 300
	// MaxMerges is how many files a merge preview may merge by their
	// contents (both sides changed them).
	MaxMerges = 200
)

// compareFile is one changed path of a comparison.
type compareFile struct {
	Status, Path, From string
	// FileURL is the file in the newer state (the older, for a
	// deletion); none for a merge's result, which no state holds.
	FileURL, DiffURL string
	Conflict         bool
}

type compareBody struct {
	Worktree string
	// Merge says the page previews a merge: From is the destination's
	// state, Source the state merged into it.
	Merge    bool
	From, To link
	Source   link
	SourceID string
	// Base is the merge base.
	Base *link
	// UpToDate: the destination already holds the source.
	UpToDate bool
	// Refused says why there is no preview.
	Refused   string
	Conflicts []link
	Files     []compareFile
	MoreFiles int
	Total     int
	// Fork says where the worktree was forked from.
	Fork  *link
	Links []link
}

// seqParam reads a record's number from the query: ok is false when
// the key is absent.
func (rq *request) seqParam(key string) (seq int64, ok bool, err error) {
	raw := rq.q.Get(key)
	if raw == "" {
		return 0, false, nil
	}
	seq, err = strconv.ParseInt(raw, 10, 64)
	if err != nil || seq < 0 {
		return 0, true, fmt.Errorf("%s must be a record's number", key)
	}
	return seq, true, nil
}

// pinned checks one state a link names: the record must be in the
// batch the link carries (key), and the worktree must have it. It
// answers and returns false otherwise.
func (rq *request) pinned(v *engine.HistoryView, wt string, seq int64, key string, links ...link) bool {
	if b := rq.q.Get(key); b != "" && v.BatchOf(wt, seq) != b {
		rq.stale("state", links...)
		return false
	}
	if head, _ := v.Head(wt); seq > head {
		rq.fail(http.StatusNotFound, "Not found", fmt.Sprintf("Worktree %s has no record %d: its head is %d.", wt, seq, head), links...)
		return false
	}
	return true
}

// compareURL is the URL of the comparison of two states of a worktree
// (sub "file": one path's diff).
func (s *Server) compareURL(v *engine.HistoryView, wt string, from, to int64, sub, path string) string {
	p := "w/" + wt + "/diff"
	if sub != "" {
		p += "/" + sub
	}
	return s.u(p, "from", strconv.FormatInt(from, 10), "to", strconv.FormatInt(to, 10),
		"fb", v.BatchOf(wt, from), "tb", v.BatchOf(wt, to), "path", path)
}

// mergeURL is the URL of the preview of merging the state of src into
// the state of dest (sub "file": one path's diff).
func (s *Server) mergeURL(v *engine.HistoryView, dest string, dseq int64, src string, sseq int64, sub, path string) string {
	p := "w/" + dest + "/merge"
	if sub != "" {
		p += "/" + sub
	}
	return s.u(p, "src", src, "seq", strconv.FormatInt(dseq, 10), "sseq", strconv.FormatInt(sseq, 10),
		"b", v.BatchOf(dest, dseq), "sb", v.BatchOf(src, sseq), "path", path)
}

// pickURL is the worktree's timeline, choosing the state to compare
// the one after record seq with.
func (s *Server) pickURL(v *engine.HistoryView, wt string, seq int64) string {
	return s.u("w/"+wt+"/history", "pick", strconv.FormatInt(seq, 10), "pb", v.BatchOf(wt, seq))
}

// stateLink names a state of a worktree, linking to its files.
func (s *Server) stateLink(v *engine.HistoryView, wt string, seq int64, named bool) link {
	l := link{Text: fmt.Sprintf("record %d", seq), URL: s.stateURL(v, "tree", wt, seq, "", "")}
	if named {
		l.Text = fmt.Sprintf("%s at %d", wt, seq)
	}
	head, _ := v.Head(wt)
	switch {
	case seq == head:
		l.Note = "the latest"
	case seq == 0:
		l.Note = "as the worktree was made"
	}
	return l
}

// compared resolves a comparison's worktree and its two states: from
// (the worktree's start when absent) and to (absent: a redirect to the
// URL that names the head). ok is false when it has answered.
func (rq *request) compared(wt, sub string) (v *engine.HistoryView, w *engine.Worktree, from, to int64, ok bool) {
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return nil, nil, 0, 0, false
	}
	w, found := v.Worktree(wt)
	if !found {
		rq.fail(http.StatusNotFound, "Not found", "There is no worktree "+wt+" here.")
		return nil, nil, 0, 0, false
	}
	rq.scope = scope{project: w.Project, worktree: wt}
	head, _ := v.Head(wt)
	latest := link{Text: "The worktree's history as it is now", URL: s.historyURL(v, wt, 0)}
	from, _, err = rq.seqParam("from")
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", err.Error()+".", latest)
		return nil, nil, 0, 0, false
	}
	to, hasTo, err := rq.seqParam("to")
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", err.Error()+".", latest)
		return nil, nil, 0, 0, false
	}
	if !rq.pinned(v, wt, from, "fb", latest) {
		return nil, nil, 0, 0, false
	}
	if !hasTo {
		http.Redirect(rq.w, rq.r, s.compareURL(v, wt, from, head, sub, rq.q.Get("path")), http.StatusFound)
		return nil, nil, 0, 0, false
	}
	if !rq.pinned(v, wt, to, "tb", latest) {
		return nil, nil, 0, 0, false
	}
	if s.checked != nil {
		s.checked()
	}
	return v, w, from, to, true
}

// compareFiles lists a comparison's changed paths.
func (body *compareBody) list(fds []engine.FileDiff, urls func(fd engine.FileDiff) (file, diff string)) {
	body.Total = len(fds)
	for i, fd := range fds {
		if i == MaxDiffFiles {
			body.MoreFiles = len(fds) - i
			break
		}
		cf := compareFile{Status: fd.Status, Path: fd.Path, From: fd.From, Conflict: fd.Conflict != ""}
		cf.FileURL, cf.DiffURL = urls(fd)
		body.Files = append(body.Files, cf)
	}
}

// compare is the page of what differs between two states of a
// worktree: the changed paths, each with its diff loaded on demand.
func (rq *request) compare(wt string) {
	v, w, from, to, ok := rq.compared(wt, "")
	if !ok {
		return
	}
	s := rq.s
	d, err := s.eng.DiffStates(rq.ctx, engine.StateRef{Worktree: wt, Seq: from}, engine.StateRef{Worktree: wt, Seq: to}, engine.StateDiffOptions{})
	if err != nil {
		rq.failErr(err)
		return
	}
	body := compareBody{Worktree: wt, From: s.stateLink(v, wt, from, false), To: s.stateLink(v, wt, to, false)}
	body.list(d.Files, func(fd engine.FileDiff) (string, string) {
		file := s.stateURL(v, "file", wt, to, "path", fd.Path)
		if fd.New == nil {
			file = s.stateURL(v, "file", wt, from, "path", fd.Path)
		}
		return file, s.compareURL(v, wt, from, to, "file", fd.Path)
	})
	if len(d.Conflicts) > 0 {
		// A conflict's path is a file of the state, a folder of it (a
		// file against a folder), or nothing there (a side deleted it).
		files, _, err := s.eng.StateFilesContext(rq.ctx, engine.StateRef{Worktree: wt, Seq: to})
		if err != nil {
			rq.failErr(err)
			return
		}
		below := map[string]bool{}
		for p := range files {
			for dir := path.Dir(p); dir != "." && !below[dir]; dir = path.Dir(dir) {
				below[dir] = true
			}
		}
		for _, c := range d.Conflicts {
			l := link{Text: c.Path, Note: c.Kind + " conflict"}
			if _, ok := files[c.Path]; ok {
				l.URL = s.stateURL(v, "file", wt, to, "path", c.Path)
			} else if below[c.Path] {
				l.URL = s.stateURL(v, "tree", wt, to, "dir", c.Path)
			}
			body.Conflicts = append(body.Conflicts, l)
		}
	}
	body.Links = append(body.Links,
		link{Text: "The records up to the later one", URL: s.historyURL(v, wt, max(from, to))},
		link{Text: "Compare it with another state", URL: s.pickURL(v, wt, to)})
	head, _ := v.Head(wt)
	if f := w.ForkOrigin; f != nil {
		fl := s.stateLink(v, f.Worktree, f.Seq, true)
		parent, here := v.Worktree(f.Worktree)
		if !here {
			fl.URL, fl.Note = "", "gone"
		}
		body.Fork = &fl
		if here && !parent.Tombstone && !w.Tombstone && parent.Project == w.Project {
			ph, _ := v.Head(f.Worktree)
			body.Links = append(body.Links,
				link{Text: "Preview merging it into " + f.Worktree, URL: s.mergeURL(v, f.Worktree, ph, wt, head, "", "")},
				link{Text: "Preview merging " + f.Worktree + " into it", URL: s.mergeURL(v, wt, head, f.Worktree, ph, "", "")})
		}
	}
	rq.render(http.StatusOK, "compare", fmt.Sprintf("%d to %d · %s", from, to, wt),
		append(rq.stateCrumbs(v, w, to, "", false), link{Text: fmt.Sprintf("records %d to %d", from, to)}), d.Warnings, body)
}

// compareFile is one path's diff between two states, with the turn
// behind each line the later state added.
func (rq *request) compareFile(wt string) {
	v, w, from, to, ok := rq.compared(wt, "file")
	if !ok {
		return
	}
	s := rq.s
	p := rq.q.Get("path")
	ref := engine.StateRef{Worktree: wt, Seq: to}
	body := diffBody{Path: p, Back: link{Text: "The comparison", URL: s.compareURL(v, wt, from, to, "", "")}}
	d, err := s.eng.DiffStates(rq.ctx, engine.StateRef{Worktree: wt, Seq: from}, ref, engine.StateDiffOptions{Path: p, MaxBytes: MaxBlameBytes})
	switch {
	case errors.Is(err, engine.ErrTooLarge):
		body.Note = tooLarge
	case err != nil:
		rq.q.Del("fragment")
		rq.failErr(err)
		return
	default:
		body.Files = diffFiles(d.Files)
		rq.credit(v, w.Project, engine.StateRef{Worktree: wt, Seq: from}, ref, d.Files, body.Files, nil)
	}
	if err := rq.ctx.Err(); err != nil {
		rq.q.Del("fragment")
		rq.failErr(err)
		return
	}
	rq.render(http.StatusOK, "diff", fmt.Sprintf("%s · %d to %d", p, from, to),
		append(rq.stateCrumbs(v, w, to, "", false), link{Text: fmt.Sprintf("records %d to %d", from, to), URL: body.Back.URL}, link{Text: p}), nil, body)
}

// credit says who wrote each line the diffs add and remove. An added
// line is credited by the blame of its file in the state to, which
// holds the diffs' new versions; a removed line by the blame of its
// file (under the name it had) in the state from, which holds the old
// ones. With only (a merge preview: the source's files, to being the
// source's state), a file whose new contents aren't the source's is
// one the merge made of both sides: its added lines are the ones the
// destination lacks, credited where the source's file has them
// (creditMerged). A blame that can't be made leaves those lines as
// they are, with a note.
func (rq *request) credit(v *engine.HistoryView, project string, from, to engine.StateRef, fds []engine.FileDiff, out []diffFile, only engine.Manifest) {
	text := func(e *engine.Entry) bool {
		return e != nil && (e.Type == engine.TypeFile || e.Type == engine.TypeSymlink)
	}
	for i, fd := range fds {
		if i >= len(out) || fd.Binary {
			continue
		}
		df := &out[i]
		var notes []string
		if df.Added > 0 && text(fd.New) {
			// A merge's file is the source's when its contents are:
			// the mode may be the destination's.
			whole := true
			var theirs *engine.Entry
			if only != nil {
				if ent, ok := only[fd.Path]; ok {
					theirs = &ent
				}
				whole = theirs != nil && fd.Conflict == "" && theirs.Type == fd.New.Type && theirs.Hash == fd.New.Hash
			}
			var note string
			if whole {
				note = rq.creditLines(v, project, to, fd.Path, df, "add", nil)
			} else {
				note = rq.creditMerged(v, project, to, fd, df, theirs)
			}
			if rq.ctx.Err() != nil {
				return
			}
			if note != "" {
				notes = append(notes, note)
			}
		}
		if df.Removed > 0 && text(fd.Old) {
			old := fd.Path
			if fd.From != "" {
				old = fd.From
			}
			note := rq.creditLines(v, project, from, old, df, "del", nil)
			if rq.ctx.Err() != nil {
				return
			}
			if note != "" {
				notes = append(notes, note)
			}
		}
		df.Credit = strings.Join(notes, " ")
	}
}

// creditLines names, beside each of df's lines with the op ("add" or
// "del"), the run it belongs to in the blame of path in the state ref,
// by its number there: the line's own (its new number for an added
// line, its old one for a removed one), or, with lineOf, the number
// lineOf gives for it (0: the state doesn't have the line). The name
// is set on the first of a run's adjacent lines. It returns "" when
// the lines are credited, else why they aren't.
func (rq *request) creditLines(v *engine.HistoryView, project string, ref engine.StateRef, path string, df *diffFile, op string, lineOf func(n int) int) string {
	what := "added"
	if op == "del" {
		what = "removed"
	}
	res, err := rq.blameState(v, ref, path)
	if err != nil {
		if errors.Is(err, engine.ErrTooLarge) {
			return "Who wrote the " + what + " lines can't be shown here: the file's history is more of the repository than a page reads."
		}
		return "Who wrote the " + what + " lines can't be shown here."
	}
	runs, _ := rq.runs(v, res, project)
	byLine := make(map[int]*run, len(res.Lines))
	for j := range runs {
		for _, l := range runs[j].Lines {
			byLine[l.N] = &runs[j]
		}
	}
	df.Credited = true
	var last *run
	for h := range df.Hunks {
		lines := df.Hunks[h].Lines
		for k := range lines {
			dl := &lines[k]
			if dl.Op != op {
				last = nil
				continue
			}
			raw := dl.New
			if op == "del" {
				raw = dl.Old
			}
			n, _ := strconv.Atoi(raw)
			if lineOf != nil {
				n = lineOf(n)
			}
			r := byLine[n]
			if r == nil {
				last = nil
				continue
			}
			dl.Kind = r.Kind
			if r != last {
				dl.Run = r
			}
			last = r
		}
	}
	return ""
}

// creditMerged credits the added lines of a file a merge preview made
// of both sides: the lines of the merged file that the destination
// doesn't have, where the source's file (theirs, at the same path in
// src) has them, by a line diff of the source's file against the
// merged one, as blame credits a merge's lines to its source: lines
// are compared with their ends, so a last line without a newline isn't
// the same line with one. The merged file is kept nowhere: it is the
// destination's (fd.Old, read as the state holds it: its history
// isn't needed) with the diff's hunks applied, each line the hunks
// keep or remove checked against the destination's. In a conflict, a
// line that reads as one of the conflict's markers takes no part, on
// either side: so no marker is ever named, and neither is a line of
// the source's that happens to read as one. It returns a note for the
// diff.
func (rq *request) creditMerged(v *engine.HistoryView, project string, src engine.StateRef, fd engine.FileDiff, df *diffFile, theirs *engine.Entry) string {
	const cant = "Its lines are merged from both sides: who wrote the added ones can't be shown here."
	if theirs == nil || (theirs.Type != engine.TypeFile && theirs.Type != engine.TypeSymlink) {
		return cant
	}
	read := func(e *engine.Entry) ([]string, bool) {
		data, err := rq.s.eng.Store().GetBlob(e.Hash)
		if err != nil || len(data) > MaxBlameBytes {
			return nil, false
		}
		return difftext.Lines(data), true
	}
	// The destination's lines, to rebuild the merged file from. A
	// file the destination doesn't have is all in the hunks.
	var have []string
	if fd.Old != nil {
		var ok bool
		if have, ok = read(fd.Old); !ok {
			return cant
		}
	}
	var merged []string
	at := 0 // lines of have copied or stepped over
	for _, h := range fd.Hunks {
		start := h.OldStart - 1
		if h.OldLines == 0 {
			start = h.OldStart
		}
		if start < at || start > len(have) {
			return cant
		}
		merged = append(merged, have[at:start]...)
		at = start
		for _, l := range h.Lines {
			t := l.Text
			if !l.NoNewline {
				t += "\n"
			}
			if l.Op == difftext.OpInsert {
				merged = append(merged, t)
				continue
			}
			if at >= len(have) || have[at] != t {
				return cant
			}
			if l.Op != difftext.OpDelete {
				merged = append(merged, t)
			}
			at++
		}
	}
	merged = append(merged, have[at:]...)
	source, ok := read(theirs)
	if !ok {
		return cant
	}
	// The lines that take part, and where each is in its file.
	part := func(lines []string) (kept []string, where []int) {
		for i, l := range lines {
			if fd.Conflict != "" && conflictMarker(l) {
				continue
			}
			kept, where = append(kept, l), append(where, i)
		}
		return kept, where
	}
	sl, sw := part(source)
	ml, mw := part(merged)
	// from[n] is the source's line (from 1) that the merged file's
	// line n+1 is, or 0.
	from := make([]int, len(merged))
	ai, bi := 0, 0
	match := func(to int) {
		for ; bi < to; ai, bi = ai+1, bi+1 {
			from[mw[bi]] = sw[ai] + 1
		}
	}
	for _, c := range difftext.Diff(sl, ml) {
		match(c.I2)
		ai, bi = c.I1+c.Del, c.I2+c.Ins
	}
	match(len(ml))
	note := rq.creditLines(v, project, src, fd.Path, df, "add", func(n int) int {
		if n < 1 || n > len(from) {
			return 0
		}
		return from[n-1]
	})
	if note != "" {
		return cant
	}
	note = "Its lines are merged from both sides: an added line is named where " + src.Worktree + " has it, and has no name where it doesn't."
	if fd.Conflict != "" {
		note += " A line that reads as a conflict's marker names no one."
	}
	return note
}

// conflictMarker says whether a line reads as one of the markers a
// text conflict's merged file has: the start of a side with its
// label, or the line between the sides.
func conflictMarker(line string) bool {
	line = strings.TrimRight(line, "\r\n")
	return line == "=======" || strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") || strings.HasPrefix(line, "||||||| ")
}

// merged resolves a merge preview's two worktrees and states: the
// destination's (seq, b) and the source's (src, sseq, sb). A request
// that leaves a state out is redirected to the URL naming the heads.
func (rq *request) merged(dest, sub string) (v *engine.HistoryView, dw, sw *engine.Worktree, dseq, sseq int64, ok bool) {
	s := rq.s
	fail := func() (*engine.HistoryView, *engine.Worktree, *engine.Worktree, int64, int64, bool) {
		return nil, nil, nil, 0, 0, false
	}
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return fail()
	}
	dw, found := v.Worktree(dest)
	if !found {
		rq.fail(http.StatusNotFound, "Not found", "There is no worktree "+dest+" here.")
		return fail()
	}
	rq.scope = scope{project: dw.Project, worktree: dest}
	src := rq.q.Get("src")
	sw, found = v.Worktree(src)
	if !found || sw.Project != dw.Project || src == dest {
		rq.fail(http.StatusNotFound, "Not found", "src must be another worktree of the same project.")
		return fail()
	}
	dh, _ := v.Head(dest)
	sh, _ := v.Head(src)
	latest := link{Text: "The preview of merging them as they are now", URL: s.mergeURL(v, dest, dh, src, sh, "", "")}
	dseq, hasD, err := rq.seqParam("seq")
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", err.Error()+".", latest)
		return fail()
	}
	sseq, hasS, err := rq.seqParam("sseq")
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", err.Error()+".", latest)
		return fail()
	}
	if !hasD {
		dseq = dh
	}
	if !hasS {
		sseq = sh
	}
	if !rq.pinned(v, dest, dseq, "b", latest) || !rq.pinned(v, src, sseq, "sb", latest) {
		return fail()
	}
	if !hasD || !hasS {
		http.Redirect(rq.w, rq.r, s.mergeURL(v, dest, dseq, src, sseq, sub, rq.q.Get("path")), http.StatusFound)
		return fail()
	}
	if s.checked != nil {
		s.checked()
	}
	return v, dw, sw, dseq, sseq, true
}

// mergeRefusal says in a page why a merge has no preview, or "" for an
// error that isn't one of the merge's own refusals.
func mergeRefusal(err error, dest, src string) string {
	switch {
	case errors.Is(err, engine.ErrMergeConflicted), errors.Is(err, engine.ErrGitlinkPolicy):
		return "A merge would refuse: " + err.Error() + "."
	case errors.Is(err, engine.ErrTooLarge):
		return "This merge is too large to preview here: it would merge more files, or read larger ones, than a page does. `pair-tree worktree diff " + dest + " --merge " + src + "` shows it."
	}
	return ""
}

// mergePreview is the page of what merging one worktree's state into
// another's would change, as `worktree diff DEST --merge SRC` shows it.
func (rq *request) mergePreview(dest string) {
	v, dw, sw, dseq, sseq, ok := rq.merged(dest, "")
	if !ok {
		return
	}
	s := rq.s
	select {
	case s.blames <- struct{}{}:
	case <-rq.ctx.Done():
		rq.failErr(rq.ctx.Err())
		return
	}
	d, err := s.eng.DiffMergeStates(rq.ctx, engine.StateRef{Worktree: dest, Seq: dseq}, engine.StateRef{Worktree: sw.ID, Seq: sseq},
		engine.StateDiffOptions{MaxBytes: MaxBlameBytes, MaxMerges: MaxMerges})
	<-s.blames
	body := compareBody{Worktree: dest, Merge: true, SourceID: sw.ID, From: s.stateLink(v, dest, dseq, true), Source: s.stateLink(v, sw.ID, sseq, true)}
	var warnings []string
	switch {
	case err != nil && rq.ctx.Err() == nil && mergeRefusal(err, dest, sw.ID) != "":
		body.Refused = mergeRefusal(err, dest, sw.ID)
	case err != nil:
		rq.failErr(err)
		return
	default:
		m := d.Merge
		warnings = append(d.Warnings, m.Warnings...)
		body.UpToDate = m.UpToDate
		if base := m.Base; base != nil {
			switch base.Kind {
			case engine.MergeBaseState:
				l := s.stateLink(v, base.State.Worktree, base.State.Seq, true)
				l.Note = ""
				if _, here := v.Worktree(base.State.Worktree); !here {
					l.URL = ""
				}
				body.Base = &l
			case engine.MergeBaseCommit:
				body.Base = &link{Text: "commit " + short(base.Commit), URL: s.commitURL(dw.Project, base.Commit)}
			default:
				body.Base = &link{Text: "nothing: the two share no history"}
			}
		}
		body.list(d.Files, func(fd engine.FileDiff) (string, string) {
			return "", s.mergeURL(v, dest, dseq, sw.ID, sseq, "file", fd.Path)
		})
		// With nothing to merge, the conflicts are ones the worktree
		// has already: not the merge's.
		for _, c := range d.Conflicts {
			if m.UpToDate {
				break
			}
			body.Conflicts = append(body.Conflicts, link{Text: c.Path, Note: c.Kind + " conflict"})
		}
	}
	body.Links = append(body.Links,
		link{Text: "What " + sw.ID + " changed since it was made", URL: s.compareURL(v, sw.ID, 0, sseq, "", "")},
		link{Text: "Preview the merge the other way", URL: s.mergeURL(v, sw.ID, sseq, dest, dseq, "", "")})
	rq.render(http.StatusOK, "compare", fmt.Sprintf("merging %s into %s", sw.ID, dest),
		append(rq.stateCrumbs(v, dw, dseq, "", false), link{Text: "merging " + sw.ID}), warnings, body)
}

// mergeFile is one path's diff in a merge preview. The lines of a file
// the merge takes whole from the source are credited as the source's
// state credits them.
func (rq *request) mergeFile(dest string) {
	v, dw, sw, dseq, sseq, ok := rq.merged(dest, "file")
	if !ok {
		return
	}
	s := rq.s
	p := rq.q.Get("path")
	src := engine.StateRef{Worktree: sw.ID, Seq: sseq}
	body := diffBody{Path: p, Back: link{Text: "The merge preview", URL: s.mergeURL(v, dest, dseq, sw.ID, sseq, "", "")}}
	select {
	case s.blames <- struct{}{}:
	case <-rq.ctx.Done():
		rq.failErr(rq.ctx.Err())
		return
	}
	d, err := s.eng.DiffMergeStates(rq.ctx, engine.StateRef{Worktree: dest, Seq: dseq}, src,
		engine.StateDiffOptions{Path: p, MaxBytes: MaxBlameBytes, MaxMerges: MaxMerges})
	<-s.blames
	switch {
	case err != nil && rq.ctx.Err() == nil && mergeRefusal(err, dest, sw.ID) != "":
		body.Note = mergeRefusal(err, dest, sw.ID)
		if errors.Is(err, engine.ErrTooLarge) {
			body.Note = tooLarge
		}
	case err != nil:
		rq.q.Del("fragment")
		rq.failErr(err)
		return
	default:
		body.Files = diffFiles(d.Files)
		files, _, err := s.eng.StateFilesContext(rq.ctx, src)
		if err != nil {
			rq.q.Del("fragment")
			rq.failErr(err)
			return
		}
		rq.credit(v, dw.Project, engine.StateRef{Worktree: dest, Seq: dseq}, src, d.Files, body.Files, files)
	}
	if err := rq.ctx.Err(); err != nil {
		rq.q.Del("fragment")
		rq.failErr(err)
		return
	}
	rq.render(http.StatusOK, "diff", fmt.Sprintf("%s · merging %s into %s", p, sw.ID, dest),
		append(rq.stateCrumbs(v, dw, dseq, "", false), link{Text: "merging " + sw.ID, URL: body.Back.URL}, link{Text: p}), nil, body)
}
