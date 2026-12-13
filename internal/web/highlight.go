package web

import (
	"github.com/fantashley/pair-tree/internal/highlight"
)

// MaxHighlightBytes is the most text of one file (or of one file's
// diff) the server marks the syntax of: more is shown plain. A variable
// so tests can lower it.
var MaxHighlightBytes = 512 << 10

// highlightFile marks the syntax of a file's lines, in order: the plain
// lines, or a blamed file's runs. A file whose name says no language
// here, or over MaxHighlightBytes, is left as it is.
func highlightFile(name string, lines []codeLine, runs []run) {
	lang := highlight.For(name)
	if lang == nil {
		return
	}
	size := 0
	for i := range lines {
		size += len(lines[i].Text)
	}
	for i := range runs {
		for j := range runs[i].Lines {
			size += len(runs[i].Lines[j].Text)
		}
	}
	if size > MaxHighlightBytes {
		return
	}
	var st highlight.State
	for i := range lines {
		lines[i].Toks, st = lang.Line(st, lines[i].Text)
	}
	for i := range runs {
		for j := range runs[i].Lines {
			l := &runs[i].Lines[j]
			l.Toks, st = lang.Line(st, l.Text)
		}
	}
}

// highlightDiff marks the syntax of a diff's lines. Each hunk starts
// afresh (what stands between two hunks isn't here), and its old and
// new sides are scanned apart: a deleted line continues the old side,
// an added one the new, and a line of context both.
func highlightDiff(df *diffFile) {
	lang := highlight.For(df.Path)
	if lang == nil {
		return
	}
	size := 0
	for i := range df.Hunks {
		for j := range df.Hunks[i].Lines {
			size += len(df.Hunks[i].Lines[j].Text)
		}
	}
	if size > MaxHighlightBytes {
		return
	}
	for i := range df.Hunks {
		var before, after highlight.State
		for j := range df.Hunks[i].Lines {
			l := &df.Hunks[i].Lines[j]
			switch l.Op {
			case "del":
				l.Toks, before = lang.Line(before, l.Text)
			case "add":
				l.Toks, after = lang.Line(after, l.Text)
			default:
				_, before = lang.Line(before, l.Text)
				l.Toks, after = lang.Line(after, l.Text)
			}
		}
	}
}
