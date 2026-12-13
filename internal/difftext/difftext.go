// Package difftext computes line diffs and writes them as unified diffs.
//
// The diff is a shortest edit script found with Myers's algorithm in its
// linear-space form: each box of lines is split at a point an optimal
// path goes through, found by searching from both corners at once. Past
// a cost limit the search settles for the furthest point either end
// reached, so a large, very different pair of files takes bounded time
// (and may get a longer script). Lines the two files share at the start
// and end are set aside first. Then each run of changed lines is slid as
// far down as identical lines allow, unless on the way it lines up with
// a change on the other side, where it stops; this is the placement Git's
// default diff uses, so the unified output (three lines of context, hunk
// headers carrying the nearest preceding line that starts with a letter,
// '_' or '$', "\ No newline at end of file") reads as `git diff` prints
// it in the common cases.
package difftext

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"strings"
)

// binarySniff is how much of a file the binary check looks at.
const binarySniff = 8000

// IsBinary reports whether data is binary: its first 8000 bytes hold a
// NUL, as Git decides it.
func IsBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), binarySniff)], 0) >= 0
}

// Lines splits data into lines, each with its "\n"; the last one lacks it
// if data doesn't end with one. Empty data has no lines.
func Lines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	out := make([]string, 0, n)
	s := string(data)
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

// Change is a run of the diff: Del lines of the old file starting at
// line I1 are replaced by Ins lines of the new file starting at line I2
// (lines counted from 0). One of Del and Ins may be zero.
type Change struct {
	I1, I2   int
	Del, Ins int
}

// Diff returns the changes that turn the lines a into the lines b, in
// order. Lines compare exactly, newline included.
func Diff(a, b []string) []Change {
	// The lines both files start with and end with are never part of
	// the search (walk would step over them first), so they are found
	// by comparing the strings, and only the lines between them are
	// numbered: two versions of a long file that differ in one place
	// cost little more than that place.
	n, m := len(a), len(b)
	pre := 0
	for pre < n && pre < m && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < n-pre && suf < m-pre && a[n-1-suf] == b[m-1-suf] {
		suf++
	}
	// Compare small integers rather than strings. A line outside the
	// middle gets its number only if sliding a run asks for it.
	ids := map[string]int{}
	id := func(l string) int {
		id, ok := ids[l]
		if !ok {
			id = len(ids)
			ids[l] = id
		}
		return id
	}
	num := func(lines []string) []int {
		out := make([]int, len(lines))
		for i := range lines {
			if i >= pre && i < len(lines)-suf {
				out[i] = id(lines[i])
			} else {
				out[i] = -1
			}
		}
		return out
	}
	s := &search{a: num(a), b: num(b)}
	s.delA = make([]bool, n)
	s.delB = make([]bool, m)
	// The search stays in the middle box: its diagonals x - y run from
	// pre-(m-suf)-1 to (n-suf)-pre+1.
	s.fwd = make([]int, (n-pre-suf)+(m-pre-suf)+3)
	s.bwd = make([]int, len(s.fwd))
	s.zero = (m - pre - suf) + 1
	s.limit = costLimit(n + m)
	s.walk(pre, n-suf, pre, m-suf)
	pairs := matched(s.delA, s.delB)
	lazy := func(nums []int, lines []string) func(i int) int {
		return func(i int) int {
			if nums[i] < 0 {
				nums[i] = id(lines[i])
			}
			return nums[i]
		}
	}
	slideRuns(pairs, lazy(s.a, a), true)
	slideRuns(pairs, lazy(s.b, b), false)
	return changes(pairs)
}

// minCostLimit is the least edit cost the search goes to before it
// settles for an approximate split.
const minCostLimit = 256

// costLimit is the edit cost past which a box's search settles for an
// approximate split: about the square root of the lines, at least
// minCostLimit.
func costLimit(lines int) int {
	c := 1
	for c*c < lines {
		c++
	}
	return max(c, minCostLimit)
}

// search finds which lines of a and b are deleted and inserted. fwd and
// bwd hold, by diagonal (x - y, offset by zero), the furthest x the
// forward and backward searches reached.
type search struct {
	a, b       []int
	delA, delB []bool
	fwd, bwd   []int
	zero       int
	limit      int
}

// walk marks the changed lines in the box a[x0:x1], b[y0:y1].
func (s *search) walk(x0, x1, y0, y1 int) {
	for {
		for x0 < x1 && y0 < y1 && s.a[x0] == s.b[y0] {
			x0++
			y0++
		}
		for x0 < x1 && y0 < y1 && s.a[x1-1] == s.b[y1-1] {
			x1--
			y1--
		}
		if x0 == x1 {
			for y := y0; y < y1; y++ {
				s.delB[y] = true
			}
			return
		}
		if y0 == y1 {
			for x := x0; x < x1; x++ {
				s.delA[x] = true
			}
			return
		}
		mx, my := s.split(x0, x1, y0, y1)
		// Recurse into the smaller half, loop on the other.
		if (mx-x0)+(my-y0) < (x1-mx)+(y1-my) {
			s.walk(x0, mx, y0, my)
			x0, y0 = mx, my
		} else {
			s.walk(mx, x1, my, y1)
			x1, y1 = mx, my
		}
	}
}

// split returns a point inside the box on a shortest path through it,
// found by running the search from both corners until the two meet (or,
// past the cost limit, a point one of them carried far). The box's first
// lines differ, and so do its last, so the point is neither corner.
func (s *search) split(x0, x1, y0, y1 int) (int, int) {
	a, b, z := s.a, s.b, s.zero
	fwd := func(k int) *int { return &s.fwd[z+k] }
	bwd := func(k int) *int { return &s.bwd[z+k] }
	// Diagonals are numbered k = x - y. The forward search starts on
	// kStart, the backward one on kEnd; the box holds kMin to kMax.
	kStart, kEnd := x0-y0, x1-y1
	kMin, kMax := x0-y1, x1-y0
	odd := (kEnd-kStart)&1 == 1
	*fwd(kStart), *bwd(kEnd) = x0, x1
	fLo, fHi, bLo, bHi := kStart, kStart, kEnd, kEnd
	for cost := 1; ; cost++ {
		// Each round reaches one diagonal further either way, within
		// the box; a neighbour outside it reads as unreachable.
		if fLo > kMin {
			fLo--
			*fwd(fLo - 1) = -1
		} else {
			fLo++
		}
		if fHi < kMax {
			fHi++
			*fwd(fHi + 1) = -1
		} else {
			fHi--
		}
		for k := fHi; k >= fLo; k -= 2 {
			// A step right from diagonal k-1, or down from k+1,
			// whichever gets further.
			x := *fwd(k + 1)
			if *fwd(k - 1) >= x {
				x = *fwd(k - 1) + 1
			}
			y := x - k
			for x < x1 && y < y1 && a[x] == b[y] {
				x++
				y++
			}
			*fwd(k) = x
			if odd && bLo <= k && k <= bHi && *bwd(k) <= x {
				return x, y
			}
		}
		if bLo > kMin {
			bLo--
			*bwd(bLo - 1) = math.MaxInt
		} else {
			bLo++
		}
		if bHi < kMax {
			bHi++
			*bwd(bHi + 1) = math.MaxInt
		} else {
			bHi--
		}
		for k := bHi; k >= bLo; k -= 2 {
			// A step left from diagonal k+1, or up from k-1,
			// whichever gets further back.
			x := *bwd(k - 1)
			if *bwd(k + 1)-1 < x {
				x = *bwd(k + 1) - 1
			}
			y := x - k
			for x > x0 && y > y0 && a[x-1] == b[y-1] {
				x--
				y--
			}
			*bwd(k) = x
			if !odd && fLo <= k && k <= fHi && x <= *fwd(k) {
				return x, y
			}
		}
		if cost >= s.limit {
			return s.furthest(x0, x1, y0, y1, fLo, fHi, bLo, bHi)
		}
	}
}

// furthest returns, once the search has run past its cost limit, the
// point either end has carried furthest into the box: an approximate
// split, which still makes progress since it is neither corner.
func (s *search) furthest(x0, x1, y0, y1, fLo, fHi, bLo, bHi int) (int, int) {
	inside := func(x, y int) bool { return x >= x0 && x <= x1 && y >= y0 && y <= y1 }
	bx, by, best := (x0+x1)/2, (y0+y1)/2, -1
	for k := fHi; k >= fLo; k -= 2 {
		x := s.fwd[s.zero+k]
		y := x - k
		if p := (x - x0) + (y - y0); inside(x, y) && !(x == x1 && y == y1) && p > best {
			bx, by, best = x, y, p
		}
	}
	for k := bLo; k <= bHi; k += 2 {
		x := s.bwd[s.zero+k]
		y := x - k
		if p := (x1 - x) + (y1 - y); inside(x, y) && !(x == x0 && y == y0) && p > best {
			bx, by, best = x, y, p
		}
	}
	return bx, by
}

// pair is an unchanged line: its index in each file.
type pair struct{ a, b int }

// matched returns the unchanged lines' pairs, in order, between two
// sentinels: (-1, -1) before the first lines and (len a, len b) after
// the last. Between consecutive pairs lies a gap: the changed lines of
// each file there (either run may be empty).
func matched(delA, delB []bool) []pair {
	out := make([]pair, 1, min(len(delA), len(delB))+2)
	out[0] = pair{-1, -1}
	i, j := 0, 0
	for {
		for i < len(delA) && delA[i] {
			i++
		}
		for j < len(delB) && delB[j] {
			j++
		}
		if i == len(delA) || j == len(delB) {
			break
		}
		out = append(out, pair{i, j})
		i++
		j++
	}
	return append(out, pair{len(delA), len(delB)})
}

// slideRuns places each run of changed lines of one file (a if inA, else
// b; line gives the number of one of the file's lines) as Git's default
// diff does. A run can
// move down a line when the line after it equals its first line (and up
// when the line before it equals its last): the files and the number of
// changes stay the same. It moves up as far as it can, then down as far
// as it can, joining runs it meets; then, if somewhere on the way down
// it lined up with a change in the other file (a gap where both files
// have changed lines), it goes back up to the last such place, and
// otherwise it stays at the bottom.
//
// Sliding a run in the gap after pair t down a line makes the line just
// after pair t unchanged, matched with pair t+1's line in the other file:
// pair t+1 becomes that line, and the run is now in the gap after pair
// t+1 (with the next run of the file, if any). Sliding up is the same
// backwards.
func slideRuns(pairs []pair, line func(i int) int, inA bool) {
	at := func(p pair) int {
		if inA {
			return p.a
		}
		return p.b
	}
	set := func(t, v int) {
		if inA {
			pairs[t].a = v
		} else {
			pairs[t].b = v
		}
	}
	other := func(p pair) int {
		if inA {
			return p.b
		}
		return p.a
	}
	last := len(pairs) - 1
	runLen := func(t int) int { return at(pairs[t+1]) - at(pairs[t]) - 1 }
	otherChanged := func(t int) bool { return other(pairs[t+1])-other(pairs[t]) > 1 }
	down := func(t int) bool {
		if t+1 == last {
			return false
		}
		start, next := at(pairs[t])+1, at(pairs[t+1])
		if line(start) != line(next) {
			return false
		}
		set(t+1, start)
		return true
	}
	up := func(t int) bool {
		if t == 0 {
			return false
		}
		prev, end := at(pairs[t]), at(pairs[t+1])-1
		if line(prev) != line(end) {
			return false
		}
		set(t, end)
		return true
	}
	for t := 0; t < last; t++ {
		if runLen(t) == 0 {
			continue
		}
		var top, aligned int
		for {
			size := runLen(t)
			for up(t) {
				t--
			}
			top, aligned = t, -1
			if otherChanged(t) {
				aligned = t
			}
			for down(t) {
				t++
				if otherChanged(t) {
					aligned = t
				}
			}
			if runLen(t) == size {
				break
			}
		}
		if t != top && aligned >= 0 {
			for t > aligned {
				if !up(t) {
					panic("difftext: a run can't slide back up")
				}
				t--
			}
		}
	}
}

// changes lists the gaps between the pairs that hold changed lines.
func changes(pairs []pair) []Change {
	var out []Change
	for t := 0; t+1 < len(pairs); t++ {
		c := Change{I1: pairs[t].a + 1, I2: pairs[t].b + 1}
		c.Del, c.Ins = pairs[t+1].a-c.I1, pairs[t+1].b-c.I2
		if c.Del > 0 || c.Ins > 0 {
			out = append(out, c)
		}
	}
	return out
}

// Line ops in a hunk.
const (
	OpContext = " "
	OpDelete  = "-"
	OpInsert  = "+"
)

// Line is a line of a hunk: its op, and its text without the newline.
// NoNewline says the file ends with it, without a newline.
type Line struct {
	Op        string `json:"op"`
	Text      string `json:"text"`
	NoNewline bool   `json:"no_newline,omitempty"`
}

// Hunk is a hunk of a unified diff. Starts count lines from 1; a side
// with no lines starts at the line before the hunk (0 at the top).
// Section is the nearest line before the hunk, in the old file, that
// starts with a letter, '_' or '$' (at most 80 bytes, trailing space
// trimmed), or "".
type Hunk struct {
	OldStart int    `json:"old_start"`
	OldLines int    `json:"old_lines"`
	NewStart int    `json:"new_start"`
	NewLines int    `json:"new_lines"`
	Section  string `json:"section,omitempty"`
	Lines    []Line `json:"lines"`
}

// Header returns the hunk's "@@" line, without its newline.
func (h Hunk) Header() string {
	r := func(start, n int) string {
		if n == 1 {
			return fmt.Sprint(start)
		}
		return fmt.Sprintf("%d,%d", start, n)
	}
	s := fmt.Sprintf("@@ -%s +%s @@", r(h.OldStart, h.OldLines), r(h.NewStart, h.NewLines))
	if h.Section != "" {
		s += " " + h.Section
	}
	return s
}

// maxSection is how much of a hunk's section line is kept.
const maxSection = 80

// section returns line l as a hunk's section, if it is one.
func section(l string) (string, bool) {
	if l == "" {
		return "", false
	}
	c := l[0]
	if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '$') {
		return "", false
	}
	if len(l) > maxSection {
		l = l[:maxSection]
	}
	return strings.TrimRight(l, " \t\n\v\f\r"), true
}

// Hunks returns the hunks of a unified diff from a to b with the given
// lines of context (3 is usual). Changes at most twice that far apart
// share a hunk. Identical contents have none.
func Hunks(a, b []byte, context int) []Hunk {
	la, lb := Lines(a), Lines(b)
	changes := Diff(la, lb)
	var out []Hunk
	funcLine, funcPrev := "", -1
	for i := 0; i < len(changes); {
		// The changes that share this hunk.
		j := i
		for j+1 < len(changes) {
			prev, next := changes[j], changes[j+1]
			if next.I1-(prev.I1+prev.Del) > 2*context {
				break
			}
			j++
		}
		first, last := changes[i], changes[j]
		s1, s2 := max(first.I1-context, 0), max(first.I2-context, 0)
		lctx := min(context, len(la)-(last.I1+last.Del), len(lb)-(last.I2+last.Ins))
		e1, e2 := last.I1+last.Del+lctx, last.I2+last.Ins+lctx
		for l := s1 - 1; l != funcPrev && l >= 0; l-- {
			if sec, ok := section(la[l]); ok {
				funcLine = sec
				break
			}
		}
		funcPrev = s1 - 1
		h := Hunk{OldStart: s1 + 1, OldLines: e1 - s1, NewStart: s2 + 1, NewLines: e2 - s2, Section: funcLine}
		if h.OldLines == 0 {
			h.OldStart--
		}
		if h.NewLines == 0 {
			h.NewStart--
		}
		add := func(op, l string) {
			ln := Line{Op: op, Text: strings.TrimSuffix(l, "\n")}
			ln.NoNewline = !strings.HasSuffix(l, "\n")
			h.Lines = append(h.Lines, ln)
		}
		for ; s2 < first.I2; s2++ {
			add(OpContext, lb[s2])
		}
		p1, p2 := first.I1, first.I2
		for k := i; k <= j; k++ {
			c := changes[k]
			for ; p1 < c.I1 && p2 < c.I2; p1, p2 = p1+1, p2+1 {
				add(OpContext, lb[p2])
			}
			for x := c.I1; x < c.I1+c.Del; x++ {
				add(OpDelete, la[x])
			}
			for x := c.I2; x < c.I2+c.Ins; x++ {
				add(OpInsert, lb[x])
			}
			p1, p2 = c.I1+c.Del, c.I2+c.Ins
		}
		for x := last.I2 + last.Ins; x < e2; x++ {
			add(OpContext, lb[x])
		}
		out = append(out, h)
		i = j + 1
	}
	return out
}

// WriteHunks writes hunks as the body of a unified diff.
func WriteHunks(w io.Writer, hunks []Hunk) error {
	var b strings.Builder
	for _, h := range hunks {
		b.WriteString(h.Header())
		b.WriteByte('\n')
		for _, l := range h.Lines {
			b.WriteString(l.Op)
			b.WriteString(l.Text)
			b.WriteByte('\n')
			if l.NoNewline {
				b.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// Context is the usual number of context lines.
const Context = 3

// Unified writes the unified diff from a to b with three lines of
// context, under "--- oldName" and "+++ newName" headers; or, if either
// is binary and they differ, "Binary files oldName and newName differ".
// Identical contents write nothing.
func Unified(w io.Writer, oldName, newName string, a, b []byte) error {
	if bytes.Equal(a, b) {
		return nil
	}
	if IsBinary(a) || IsBinary(b) {
		_, err := fmt.Fprintf(w, "Binary files %s and %s differ\n", oldName, newName)
		return err
	}
	hunks := Hunks(a, b, Context)
	if len(hunks) == 0 {
		return nil
	}
	if _, err := fmt.Fprintf(w, "--- %s\n+++ %s\n", oldName, newName); err != nil {
		return err
	}
	return WriteHunks(w, hunks)
}
