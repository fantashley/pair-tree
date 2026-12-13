package highlight

import (
	"strings"
	"testing"
	"time"
)

// render writes tokens as text with each classed token in [class:…].
func render(toks []Token) string {
	var b strings.Builder
	for _, t := range toks {
		if t.Class == "" {
			b.WriteString(t.Text)
		} else {
			b.WriteString("[" + t.Class + ":" + t.Text + "]")
		}
	}
	return b.String()
}

func scan(t *testing.T, name, src string) string {
	t.Helper()
	l := For(name)
	if l == nil {
		t.Fatalf("no language for %s", name)
	}
	lines := strings.Split(src, "\n")
	out := make([]string, len(lines))
	for i, toks := range l.Lines(lines) {
		var joined strings.Builder
		for _, tok := range toks {
			if tok.Text == "" {
				t.Errorf("%s line %d: an empty token", name, i+1)
			}
			joined.WriteString(tok.Text)
		}
		if joined.String() != lines[i] {
			t.Errorf("%s line %d: tokens join to %q, want %q", name, i+1, joined.String(), lines[i])
		}
		out[i] = render(toks)
	}
	return strings.Join(out, "\n")
}

func TestLanguages(t *testing.T) {
	for _, c := range []struct{ name, src, want string }{
		{"main.go", "package main // entry\n\nfunc f(x int) string {\n\treturn \"a\\\"b\" + `raw\nstill` + 'x' + 0x1F\n}\n/* block\n   more */ var y = 12.5",
			"[k:package] main [c:// entry]\n\n[k:func] f(x [k:int]) [k:string] {\n\t[k:return] [s:\"a\\\"b\"] + [s:`raw]\n[s:still`] + [s:'x'] + [n:0x1F]\n}\n[c:/* block]\n[c:   more */] [k:var] y = [n:12.5]"},
		{"a.rs", "fn f<'a>(x: &'a str) -> char { 'x' } // it's", "[k:fn] f<'a>(x: &'a [k:str]) -> [k:char] { [s:'x'] } [c:// it's]"},
		{"x.py", "def f():\n    \"\"\"Doc\n    string.\"\"\"\n    return 'a' # c\nx = None", "[k:def] f():\n    [s:\"\"\"Doc]\n[s:    string.\"\"\"]\n    [k:return] [s:'a'] [c:# c]\nx = [k:None]"},
		{"app.ts", "const s = `a ${b}\n c`; // t\nlet n: number = 3;", "[k:const] s = [s:`a ${b}]\n[s: c`]; [c:// t]\n[k:let] n: [k:number] = [n:3];"},
		{"x.json", `{"a": [1, true, null, "s"]}`, `{[s:"a"]: [[n:1], [k:true], [k:null], [s:"s"]]}`},
		{"c.yaml", "key: value # note\non: \"x\"", "key: value [c:# note]\n[k:on]: [s:\"x\"]"},
		{"flake.nix", "{ pkgs, ... }: let x = ''\n  a \"b\"\n''; in pkgs.my-pkg # c", "{ pkgs, ... }: [k:let] x = [s:'']\n[s:  a \"b\"]\n[s:''\x5d; [k:in] pkgs.my-pkg [c:# c]"},
		{"run.sh", "if [ \"$x\" = 'y' ]; then # c\n  echo hi\nfi", "[k:if] [ [s:\"$x\"] = [s:'y'] ]; [k:then] [c:# c]\n  [k:echo] hi\n[k:fi]"},
		{"q.sql", "SELECT a FROM t -- c\nwhere x = 'y'", "[k:SELECT] a [k:FROM] t [c:-- c]\n[k:where] x = [s:'y']"},
		{"README.md", "# Title 3\n```go\nfunc f()\n```\nuse `x` <!-- c -->", "# Title 3\n[s:```go]\n[s:func f()]\n[s:```]\nuse [s:`x`] [c:<!-- c -->]"},
		{"Makefile", "all: # build\ninclude x.mk", "all: [c:# build]\n[k:include] x.mk"},
		{"s.css", "/* c */ a { color: red; margin: 0 !important }", "[c:/* c */] a { color: red; margin: [n:0] ![k:important] }"},
		{"t.lua", "--[[ long\ncomment ]] local x = 1 -- c", "[c:--[[ long]\n[c:comment ]]] [k:local] x = [n:1] [c:-- c]"},
		// An unterminated string ends with its line.
		{"u.go", "x := \"open\ny := 1", "x := [s:\"open]\ny := [n:1]"},
		// Text that isn't ASCII stays whole.
		{"é.go", "s := \"héllo\" // ünï\nvar naïve = 1", "s := [s:\"héllo\"] [c:// ünï]\n[k:var] naïve = [n:1]"},
	} {
		if got := scan(t, c.name, c.src); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestFor(t *testing.T) {
	for name, want := range map[string]string{
		"a/b/x.GO": "Go", "Dockerfile": "Dockerfile", "dir/Makefile": "Make", "x.tsx": "JavaScript", "x.hpp": "C",
		".envrc": "Shell", "Cargo.lock": "TOML", "x.yml": "YAML",
	} {
		if l := For(name); l == nil || l.Name() != want {
			t.Errorf("For(%q) = %v, want %s", name, l, want)
		}
	}
	for _, name := range []string{"x.txt", "LICENSE", "x.bin", "", "noext"} {
		if l := For(name); l != nil {
			t.Errorf("For(%q) = %s", name, l.Name())
		}
	}
	// No language: the line as it is.
	var none *Lang
	if toks, _ := none.Line(State{}, "x := 1"); len(toks) != 1 || toks[0] != (Token{Text: "x := 1"}) {
		t.Errorf("no language: %+v", toks)
	}
}

// TestBounds: a line over MaxLine isn't scanned, and the scan of a
// megabyte of the worst text there is (openers that never close) is
// quick: its time grows with the text, not with its square.
func TestBounds(t *testing.T) {
	l := For("x.go")
	long := strings.Repeat("x = \"a\" ", MaxLine)
	if toks, st := l.Line(State{}, long); len(toks) != 1 || toks[0].Class != "" || st != (State{}) {
		t.Errorf("a long line was scanned: %d tokens", len(toks))
	}
	// Inside a block comment, a long line doesn't end it.
	_, st := l.Line(State{}, "/* open")
	if _, st2 := l.Line(st, long+"*/"); st2 != st {
		t.Error("a long line changed the state")
	}
	for _, unit := range []string{"'", "' xxxxxxxxxxxxxxxx ", "\"\\", "/ * ' ` ", "0x", "a.b(c) "} {
		var lines []string
		line := strings.Repeat(unit, MaxLine/len(unit))
		for n := 0; n < 1<<20; n += len(line) {
			lines = append(lines, line)
		}
		start := time.Now()
		l.Lines(lines)
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("a megabyte of %q took %v", unit, d)
		}
	}
}
