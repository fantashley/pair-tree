package engine

import (
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// foldName returns the key under which a file system that ignores letter
// case may find the name s: Unicode's canonical caseless match (full
// case folding between canonical decompositions), so names such a file
// system may take for one entry, like "Σ" and "ς", "ß" and "ss", or a
// composed and a decomposed "é", share a key. strings.ToLower is not
// enough: it keeps "σ" and "ς" apart. Default-ignorable code points
// (a zero-width space, a variation selector, a soft hyphen…) are dropped
// first, as ext4's casefold drops them (fs/unicode's tables, which keep
// doing so because names are hashed on disk that way), so "a\u200b" and
// "a" share a key too. A file system that tells such names apart (APFS
// is believed to, unverified) then sees a refusal where none was
// needed, never a missed collision.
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
	if strings.IndexFunc(s, isDefaultIgnorable) >= 0 {
		s = strings.Map(func(r rune) rune {
			if isDefaultIgnorable(r) {
				return -1
			}
			return r
		}, s)
	}
	// A Caser keeps state, so each call makes its own.
	return norm.NFD.String(cases.Fold().String(norm.NFD.String(s)))
}

// isDefaultIgnorable reports whether r has Unicode's derived property
// Default_Ignorable_Code_Point, derived as DerivedCoreProperties.txt
// says: Other_Default_Ignorable_Code_Point, format characters (Cf) and
// variation selectors, but for white space, the interlinear annotation
// characters (U+FFF9..U+FFFB), the Egyptian hieroglyph format characters
// (U+13430..U+1343F) and prepended concatenation marks.
func isDefaultIgnorable(r rune) bool {
	if r < 0x80 {
		return false
	}
	if !unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Cf, unicode.Variation_Selector) {
		return false
	}
	switch {
	case unicode.In(r, unicode.White_Space, unicode.Prepended_Concatenation_Mark),
		0xFFF9 <= r && r <= 0xFFFB, 0x13430 <= r && r <= 0x1343F:
		return false
	}
	return true
}

// sameFolded reports whether a and b name the same entry on a file system
// that ignores letter case (see foldName).
func sameFolded(a, b string) bool {
	return a == b || foldName(a) == foldName(b)
}
