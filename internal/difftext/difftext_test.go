package difftext

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
)

// gitDiff returns `git diff --no-index` from a to b, from its "---" line
// on (or its "Binary files" line), with the names a/old and b/new.
func gitDiff(t *testing.T, dir string, a, b []byte) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "old"), a, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "diff", "--no-index", "--no-color", "--no-ext-diff",
		"--no-indent-heuristic", "--diff-algorithm=myers", "-U3", "old", "new")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
			t.Fatalf("git diff: %v", err)
		}
	}
	s := string(out)
	for _, marker := range []string{"\n--- ", "\nBinary files "} {
		if i := strings.Index(s, marker); i >= 0 {
			return s[i+1:]
		}
	}
	return ""
}

func ours(t *testing.T, a, b []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := Unified(&buf, "a/old", "b/new", a, b); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// corpus are diffs worth checking by hand: each against git.
var corpus = []struct{ name, a, b string }{
	{"identical", "a\nb\n", "a\nb\n"},
	{"empty to one line", "", "a\n"},
	{"one line to empty", "a\n", ""},
	{"both without newline", "a", "b"},
	{"newline added", "a", "a\n"},
	{"newline removed", "a\nb\n", "a\nb"},
	{"last line changed without newline", "1\n2\n3\n4\n5", "1\n2\n3\n4\nfive"},
	{"change in the middle", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", "1\n2\n3\n4\nfive\n6\n7\n8\n9\n10\n"},
	{"insert at the top", "1\n2\n3\n4\n5\n", "0\n1\n2\n3\n4\n5\n"},
	{"append at the end", "1\n2\n3\n4\n5\n", "1\n2\n3\n4\n5\n6\n"},
	{"two hunks", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n15\n16\n17\n18\n19\n20\n",
		"1\nTWO\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n15\n16\n17\n18\nNINETEEN\n20\n"},
	{"changes six apart share a hunk", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", "ONE\n2\n3\n4\n5\n6\n7\nEIGHT\n9\n10\n"},
	{"changes seven apart don't", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", "ONE\n2\n3\n4\n5\n6\n7\n8\nNINE\n10\n"},
	{"function sections", "func a() {\n\tx := 1\n\ty := 2\n\tz := 3\n\tw := 4\n}\n\nfunc b() {\n\tq := 1\n\tr := 2\n\ts := 3\n\tt := 4\n}\n",
		"func a() {\n\tx := 1\n\ty := 2\n\tz := 3\n\tw := 5\n}\n\nfunc b() {\n\tq := 1\n\tr := 2\n\ts := 3\n\tt := 44\n}\n"},
	{"long section line", strings.Repeat("x", 100) + "   \n1\n2\n3\n4\n5\n6\n", strings.Repeat("x", 100) + "   \n1\n2\n3\n4\n5\nsix\n"},
	{"repeated lines slide down", "a\nb\nb\nb\nc\n", "a\nb\nb\nc\n"},
	{"blank lines", "a\n\n\nb\n\nc\n", "a\n\nb\n\n\nc\n"},
	{"braces", "if x {\n\ty()\n}\nif z {\n\tw()\n}\n", "if x {\n\ty()\n}\nif q {\n\tr()\n}\nif z {\n\tw()\n}\n"},
	{"rewrite", "a\nb\nc\n", "x\ny\nz\n"},
	{"crlf", "a\r\nb\r\nc\r\n", "a\r\nB\r\nc\r\n"},
	{"binary", "a\x00b", "a\x00c"},
	{"binary to text", "a\x00b", "text\n"},
	{"interleaved", "a\nb\nc\nd\ne\nf\ng\n", "b\na\nd\nc\nf\ne\ng\n"},
	// The lines both files start and end with aren't searched; a run
	// may still slide among them.
	{"one more of the same line", "x\nx\nx\n", "x\nx\nx\nx\n"},
	{"one fewer of the same line", "x\nx\nx\nx\n", "x\nx\nx\n"},
	{"a repeated pair added after its like", "x\ny\nx\ny\nz\n", "x\ny\nx\ny\nx\ny\nz\n"},
	{"a repeated pair removed before its like", "h\nx\ny\nx\ny\nx\ny\n", "h\nx\ny\nx\ny\n"},
	{"a block added between two like it", "a\n}\n\nb\n}\n\nc\n}\n", "a\n}\n\nb\n}\n\nnew\n}\n\nc\n}\n"},
	{"only the last line added, without newline", "a\nb\n", "a\nb\nc"},
	{"all but the ends rewritten", "top\n1\n2\n3\nend\n", "top\nx\ny\nend\n"},
}

func TestUnifiedMatchesGit(t *testing.T) {
	gittest.Setup(t)
	dir := t.TempDir()
	for _, tc := range corpus {
		want := gitDiff(t, dir, []byte(tc.a), []byte(tc.b))
		if got := ours(t, []byte(tc.a), []byte(tc.b)); got != want {
			t.Errorf("%s:\ngot:\n%s\nwant (git):\n%s", tc.name, got, want)
		}
	}
}

// randomCases returns the number of random cases to run.
func randomCases(t *testing.T) int {
	n := 300
	if s := os.Getenv("DIFFTEXT_CASES"); s != "" {
		fmt.Sscan(s, &n)
	}
	if testing.Short() {
		n = 50
	}
	return n
}

// TestUnifiedMatchesGitRandom checks files whose lines each appear once
// in both, shuffled by moving some of them: many edit scripts are as
// short, and the choice among them shows.
func TestUnifiedMatchesGitRandom(t *testing.T) {
	gittest.Setup(t)
	dir := t.TempDir()
	rng := rand.New(rand.NewSource(8))
	for i := range randomCases(t) {
		count := 1 + rng.Intn(40)
		if i%5 == 0 {
			count = 1 + rng.Intn(300)
		}
		var lines []string
		for n := range count {
			lines = append(lines, fmt.Sprintf("line %d", n))
		}
		out := append([]string(nil), lines...)
		for range 1 + rng.Intn(1+count/4) {
			from := rng.Intn(len(out))
			l := out[from]
			out = append(out[:from], out[from+1:]...)
			to := rng.Intn(len(out) + 1)
			out = append(out[:to], append([]string{l}, out[to:]...)...)
		}
		a, b := strings.Join(lines, "\n")+"\n", strings.Join(out, "\n")+"\n"
		want := gitDiff(t, dir, []byte(a), []byte(b))
		if got := ours(t, []byte(a), []byte(b)); got != want {
			t.Fatalf("case %d: %q -> %q:\ngot:\n%s\nwant (git):\n%s", i, a, b, got, want)
		}
	}
}

// TestUnifiedRepetitive checks random edits of files made of few
// distinct lines: the hunks apply, and they change no more lines than
// git's (whose preparation may set aside frequent lines, so the two
// can choose different scripts of the same length).
func TestUnifiedRepetitive(t *testing.T) {
	gittest.Setup(t)
	dir := t.TempDir()
	rng := rand.New(rand.NewSource(8))
	for i := range randomCases(t) {
		alphabet := []string{"a", "b", "c", "}", "", "func f() {", "\tx++"}[:2+rng.Intn(6)]
		var lines []string
		count := rng.Intn(40)
		if i%5 == 0 {
			count = rng.Intn(300)
		}
		for range count {
			lines = append(lines, alphabet[rng.Intn(len(alphabet))])
		}
		var out []string
		for _, l := range lines {
			switch rng.Intn(8) {
			case 0: // delete
			case 1:
				out = append(out, alphabet[rng.Intn(len(alphabet))], l)
			case 2:
				out = append(out, alphabet[rng.Intn(len(alphabet))])
			default:
				out = append(out, l)
			}
		}
		a, b := joinLines(lines), joinLines(out)
		checkApplies(t, a, b)
		got, want := ours(t, []byte(a), []byte(b)), gitDiff(t, dir, []byte(a), []byte(b))
		if changed(got) > changed(want) {
			t.Fatalf("case %d: %q -> %q: %d lines changed, git changes %d:\ngot:\n%s\nwant (git):\n%s",
				i, a, b, changed(got), changed(want), got, want)
		}
	}
}

func joinLines(lines []string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	return b.String()
}

// changed counts a unified diff's deleted and inserted lines.
func changed(diff string) int {
	n := 0
	for _, l := range strings.Split(diff, "\n") {
		if (strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "--- ")) ||
			(strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++ ")) {
			n++
		}
	}
	return n
}

// checkApplies applies the hunks from a to b to a's lines.
func checkApplies(t *testing.T, a, b string) {
	t.Helper()
	al, bl := Lines([]byte(a)), Lines([]byte(b))
	var out []string
	pos := 0
	for _, h := range Hunks([]byte(a), []byte(b), 3) {
		start := h.OldStart - 1
		if h.OldLines == 0 {
			start = h.OldStart
		}
		out = append(out, al[pos:start]...)
		pos = start
		for _, l := range h.Lines {
			switch l.Op {
			case OpContext:
				if al[pos] != l.Text+"\n" {
					t.Fatalf("context %q at %d, old has %q", l.Text, pos, al[pos])
				}
				out = append(out, al[pos])
				pos++
			case OpDelete:
				pos++
			case OpInsert:
				out = append(out, l.Text+"\n")
			}
		}
	}
	out = append(out, al[pos:]...)
	if strings.Join(out, "") != strings.Join(bl, "") {
		t.Fatalf("%q -> %q: applied %q", a, b, out)
	}
}

func TestHunksApply(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 200 {
		var a, b []string
		for range rng.Intn(30) {
			a = append(a, fmt.Sprint(rng.Intn(5)))
		}
		for range rng.Intn(30) {
			b = append(b, fmt.Sprint(rng.Intn(5)))
		}
		checkApplies(t, joinLines(a), joinLines(b))
	}
}

// TestCostLimit diffs files with no line in common's order: a shortest
// script is found only by a search quadratic in their length, so the
// cost limit has to cut it short.
func TestCostLimit(t *testing.T) {
	const n = 100000
	var a, b strings.Builder
	for i := range n {
		fmt.Fprintf(&a, "line %d\n", i)
		fmt.Fprintf(&b, "line %d\n", n-1-i)
	}
	start := time.Now()
	checkApplies(t, a.String(), b.String())
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("reversing %d lines took %v", n, d)
	}
	// Unrelated files of few distinct lines: matches everywhere.
	rng := rand.New(rand.NewSource(2))
	a.Reset()
	b.Reset()
	for range n / 2 {
		fmt.Fprintf(&a, "%d\n", rng.Intn(50))
		fmt.Fprintf(&b, "%d\n", rng.Intn(50))
	}
	start = time.Now()
	checkApplies(t, a.String(), b.String())
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("unrelated %d-line files took %v", n/2, d)
	}
}

func TestLargeDiff(t *testing.T) {
	var a, b strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&a, "line %d\n", i)
		if i%7 == 0 {
			fmt.Fprintf(&b, "changed %d\n", i)
		} else {
			fmt.Fprintf(&b, "line %d\n", i)
		}
	}
	hunks := Hunks([]byte(a.String()), []byte(b.String()), 3)
	if len(hunks) == 0 {
		t.Fatal("no hunks")
	}
}

func TestIsBinary(t *testing.T) {
	if IsBinary([]byte("text\n")) || !IsBinary([]byte("a\x00")) || IsBinary(append(bytes.Repeat([]byte("x"), 8000), 0)) {
		t.Error("IsBinary")
	}
}
