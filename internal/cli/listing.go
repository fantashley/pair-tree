package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// homePath abbreviates a path in the home folder with ~.
func homePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || p == "" {
		return p
	}
	home = filepath.Clean(home)
	if real, err := filepath.EvalSymlinks(home); err == nil && real != home && within(p, real) {
		home = real
	}
	if !within(p, home) {
		return p
	}
	rel, _ := filepath.Rel(home, p)
	if rel == "." {
		return "~"
	}
	return "~" + string(filepath.Separator) + rel
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// folders shows a list of folders compactly: the first, ~-abbreviated,
// and how many more.
func folders(paths []string) string {
	switch len(paths) {
	case 0:
		return ""
	case 1:
		return homePath(paths[0])
	}
	return homePath(paths[0]) + " +" + strconv.Itoa(len(paths)-1)
}

// untitled is the TITLE column of a thread without a title: its folder's
// name in parentheses, until the first prompt titles it.
func untitled(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return "(" + filepath.Base(paths[0]) + ")"
}

// printable escapes the control characters in s (a tab or newline in a
// folder's name, an escape sequence in a title), as Go quotes them, so a
// table cell stays one cell on one line.
func printable(s string) string {
	if !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// maxTitle is how many characters of a title a table shows.
const maxTitle = 60

// cut shortens s to at most n characters, ending it with … when it cuts,
// with its runs of white space made one space and its other control
// characters escaped.
func cut(s string, n int) string {
	s = printable(strings.Join(strings.Fields(s), " "))
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}

// minShortID is the shortest session ID prefix a table shows.
const minShortID = 8

// shortIDs returns, for each ID, the shortest prefix of at least
// minShortID characters that no other ID starts with (the whole ID if
// there is none).
func shortIDs(ids []string) map[string]string {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	common := func(a, b string) int {
		n := 0
		for n < len(a) && n < len(b) && a[n] == b[n] {
			n++
		}
		return n
	}
	out := make(map[string]string, len(sorted))
	for i, id := range sorted {
		n := minShortID
		if i > 0 {
			n = max(n, common(id, sorted[i-1])+1)
		}
		if i+1 < len(sorted) {
			n = max(n, common(id, sorted[i+1])+1)
		}
		out[id] = id[:min(n, len(id))]
	}
	return out
}
