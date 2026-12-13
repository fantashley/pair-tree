// Package highlight marks the comments, strings, numbers and keywords
// of source code, one line at a time, for the web UI. It is a small
// scanner, not a parser: each language is a table of comment and string
// delimiters and a keyword list. Its cost is linear in the text (no
// backtracking, no regular expression), and it needs nothing but the
// text. See docs/DESIGN.md, "Syntax highlighting".
package highlight

import (
	"path"
	"strings"
	"unicode/utf8"
)

// The classes of a token. A token with no class is plain text.
const (
	Comment = "c"
	String  = "s"
	Number  = "n"
	Keyword = "k"
)

// Token is a piece of a line: its text and its class ("" for plain).
type Token struct {
	Class string
	Text  string
}

// MaxLine is the longest line scanned, in bytes: a longer one (minified
// code, data) is returned as plain text.
const MaxLine = 4096

// quote is a kind of string literal.
type quote struct {
	open, close string
	// escape says a backslash takes the next byte.
	escape bool
	// multi says it may span lines; otherwise it ends with its line.
	multi bool
	// short, if not 0, says the quote is a character literal's, which
	// has other uses too (a lifetime's '): it holds one character, or
	// an escape of at most short bytes.
	short int
}

// Lang is a language's table.
type Lang struct {
	name string
	// line are the strings that start a comment to the line's end,
	// and block the pairs around a comment that may span lines.
	line  []string
	block [][2]string
	// quotes are tried in order: longer openers first.
	quotes   []quote
	keywords map[string]bool
	// fold says keywords match whatever their case.
	fold bool
	// dash says identifiers may hold '-' (CSS, Nix, shell words).
	dash bool
	// text says the file is mostly prose: numbers aren't marked.
	text bool
}

// Name is the language's name.
func (l *Lang) Name() string { return l.name }

// State is what a scan carries from one line to the next: whether it is
// inside a block comment or a string that spans lines. The zero State
// is the start of a file.
type State struct {
	// in is 0 outside, 1+i inside block comment i, -1-i inside quote i.
	in int
}

// For returns the language of a file by its name, or nil when it has
// none here.
func For(name string) *Lang {
	base := strings.ToLower(path.Base(name))
	if l, ok := byName[base]; ok {
		return l
	}
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		return byExt[base[i+1:]]
	}
	return nil
}

func isIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// Line scans one line (without its line ending) from state st and
// returns its tokens and the state after it. The tokens' texts joined
// are the line. A nil language, or a line over MaxLine, gives the line
// as one plain token and the state unchanged.
func (l *Lang) Line(st State, line string) ([]Token, State) {
	if line == "" {
		return nil, st
	}
	if l == nil || len(line) > MaxLine {
		return []Token{{Text: line}}, st
	}
	var out []Token
	plain := 0 // start of the pending plain text
	emit := func(class string, from, to int) {
		if from > plain {
			out = append(out, Token{Text: line[plain:from]})
		}
		if to > from {
			out = append(out, Token{Class: class, Text: line[from:to]})
		}
		plain = to
	}
	i := 0
	// Finish what the lines before left open.
	switch {
	case st.in > 0:
		end := strings.Index(line, l.block[st.in-1][1])
		if end < 0 {
			return []Token{{Class: Comment, Text: line}}, st
		}
		i = end + len(l.block[st.in-1][1])
		emit(Comment, 0, i)
		st.in = 0
	case st.in < 0:
		q := l.quotes[-st.in-1]
		end := closing(line, 0, q)
		if end < 0 {
			return []Token{{Class: String, Text: line}}, st
		}
		i = end
		emit(String, 0, i)
		st.in = 0
	}
scan:
	for i < len(line) {
		c := line[i]
		for bi, b := range l.block {
			if strings.HasPrefix(line[i:], b[0]) {
				end := strings.Index(line[i+len(b[0]):], b[1])
				if end < 0 {
					emit(Comment, i, len(line))
					st.in = 1 + bi
					return out, st
				}
				to := i + len(b[0]) + end + len(b[1])
				emit(Comment, i, to)
				i = to
				continue scan
			}
		}
		for _, lc := range l.line {
			if strings.HasPrefix(line[i:], lc) {
				emit(Comment, i, len(line))
				return out, st
			}
		}
		for qi, q := range l.quotes {
			if !strings.HasPrefix(line[i:], q.open) {
				continue
			}
			from := i + len(q.open)
			end := -1
			if q.short == 0 {
				end = closing(line, from, q)
			} else if end = closing(line[:min(len(line), from+q.short+len(q.close))], from, q); end >= 0 {
				// One character, or an escape.
				if in := line[from : end-len(q.close)]; in == "" || in[0] != '\\' && utf8.RuneCountInString(in) != 1 {
					end = -1
				}
			}
			switch {
			case end >= 0:
				emit(String, i, end)
				i = end
				continue scan
			case q.short > 0:
				// Not a literal: the quote has another use here.
			case q.multi:
				emit(String, i, len(line))
				st.in = -1 - qi
				return out, st
			default:
				emit(String, i, len(line))
				return out, st
			}
		}
		switch {
		case isDigit(c) && !l.text:
			j := i + 1
			for j < len(line) && (isDigit(line[j]) || isIdentStart(line[j]) || line[j] == '.') {
				j++
			}
			emit(Number, i, j)
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(line) && (isIdentStart(line[j]) || isDigit(line[j]) || l.dash && line[j] == '-') {
				j++
			}
			word := line[i:j]
			if l.fold {
				word = strings.ToLower(word)
			}
			if l.keywords[word] {
				emit(Keyword, i, j)
			}
			i = j
		default:
			i++
		}
	}
	if plain < len(line) {
		out = append(out, Token{Text: line[plain:]})
	}
	return out, st
}

// closing returns the index just past q's closing delimiter in line,
// looking from from, or -1.
func closing(line string, from int, q quote) int {
	for i := from; i < len(line); i++ {
		if q.escape && line[i] == '\\' {
			i++
			continue
		}
		if strings.HasPrefix(line[i:], q.close) {
			return i + len(q.close)
		}
	}
	return -1
}

// Lines scans a whole text and returns each line's tokens (the lines as
// strings.Split(text, "\n") gives them).
func (l *Lang) Lines(lines []string) [][]Token {
	out := make([][]Token, len(lines))
	var st State
	for i, line := range lines {
		out[i], st = l.Line(st, line)
	}
	return out
}
