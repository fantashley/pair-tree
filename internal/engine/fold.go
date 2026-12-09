package engine

import (
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// foldName returns the key under which a file system that ignores letter
// case may find the name s: Unicode's canonical caseless match (full
// case folding between canonical decompositions), so names such a file
// system may take for one entry, like "Σ" and "ς", "ß" and "ss", or a
// composed and a decomposed "é", share a key. strings.ToLower is not
// enough: it keeps "σ" and "ς" apart. (ext4's casefold also ignores
// default-ignorable code points, which this doesn't.)
//
// It compares two names a case-insensitive file system holds or would
// hold, and is used only once a checkout's file system is known to ignore
// case. Checks that a path is Pairtree's own (.pairtree, its generated
// folders, .git) keep strings.EqualFold, so no project path a
// case-sensitive checkout records changes meaning.
func foldName(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		b := []byte(s)
		for i, c := range b {
			if 'A' <= c && c <= 'Z' {
				b[i] = c + 'a' - 'A'
			}
		}
		return string(b)
	}
	// A Caser keeps state, so each call makes its own.
	return norm.NFD.String(cases.Fold().String(norm.NFD.String(s)))
}

// sameFolded reports whether a and b name the same entry on a file system
// that ignores letter case (see foldName).
func sameFolded(a, b string) bool {
	return a == b || foldName(a) == foldName(b)
}
