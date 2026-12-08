package store

import (
	"crypto/rand"
	"strings"
)

// ID prefixes. An ID is a prefix, an underscore and 12 random characters
// from [0-9a-z], for example thread_7k2m9q4x1c0p.
const (
	PrefixThread   = "thread"
	PrefixWorktree = "wt"
	PrefixBatch    = "b"
	PrefixProject  = "proj"
	PrefixCheckout = "co"
	PrefixOp       = "op"
	PrefixLease    = "lease"
)

const idAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz"

// idRandLen gives about 62 bits of randomness.
const idRandLen = 12

// NewID returns a new random ID with the given prefix.
func NewID(prefix string) string {
	var b strings.Builder
	b.Grow(len(prefix) + 1 + idRandLen)
	b.WriteString(prefix)
	b.WriteByte('_')
	// Rejection sampling keeps the distribution uniform: 252 is the largest
	// multiple of 36 that fits in a byte.
	buf := make([]byte, 2*idRandLen)
	n := 0
	for n < idRandLen {
		if _, err := rand.Read(buf); err != nil {
			panic("pairtree: reading random bytes: " + err.Error())
		}
		for _, c := range buf {
			if c >= 252 {
				continue
			}
			b.WriteByte(idAlphabet[c%36])
			n++
			if n == idRandLen {
				break
			}
		}
	}
	return b.String()
}

// HasPrefix reports whether id is a well-formed ID with the given prefix.
func HasPrefix(id, prefix string) bool {
	rest, ok := strings.CutPrefix(id, prefix+"_")
	if !ok || len(rest) != idRandLen {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if !strings.ContainsRune(idAlphabet, rune(rest[i])) {
			return false
		}
	}
	return true
}
