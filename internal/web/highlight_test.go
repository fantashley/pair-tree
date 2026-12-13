package web

import (
	"fmt"
	"strings"
	"testing"
)

// TestHighlight: a file's code and a diff's lines have their syntax
// marked with classes (no inline style), their text escaped inside the
// marks; a file with no language here, a symbolic link's target and a
// file over the limit are shown plain. Nothing is written.
func TestHighlight(t *testing.T) {
	sc := newOpenScene(t)
	const evil = "package main\n\n// <script>alert(2)</script> & co\nvar s = \"<b>&</b>\" /* open\nstill */ + `x`\n"
	sc.turn("p4", "Add tricky files", "Added.", map[string]string{
		"evil.go":   evil,
		"notes.txt": "func is not a keyword here\n",
		"conf.yaml": "name: demo # the name\ncount: 3\n",
		"big.go":    "package main\n\n" + strings.Repeat("var x = 1 // filler\n", 2000),
		"wide.go":   "package main\n\nvar s = \"" + strings.Repeat("y", 5000) + "\"\nfunc f() {}\n",
	})
	sc.event(map[string]any{"event": "session.end", "reason": "quit"})
	sc.serve()
	before := snapshot(t, sc.home)
	file := func(p string) string { return sc.page(sc.srv.u("w/"+sc.wt+"/file", "path", p)) }

	// A blamed file: tokens across its runs, a block comment over two
	// lines, text escaped inside the marks.
	page := file("evil.go")
	wants(t, "evil.go", page,
		`<span class="t-k">package</span> main`,
		`<span class="t-c">// &lt;script&gt;alert(2)&lt;/script&gt; &amp; co</span>`,
		`<span class="t-k">var</span> s = <span class="t-s">&#34;&lt;b&gt;&amp;&lt;/b&gt;&#34;</span> <span class="t-c">/* open</span>`,
		`<span class="t-c">still */</span> &#43; <span class="t-s">`+"`x`"+`</span>`)
	lacks(t, "evil.go", page, "<script>alert", "<b>&</b>", "style=")
	wants(t, "main.go", file("main.go"), `<span class="t-k">func</span> main() {`, `<span class="t-k">println</span>(greet())`)
	wants(t, "conf.yaml", file("conf.yaml"), `name: demo <span class="t-c"># the name</span>`, `count: <span class="t-n">3</span>`)
	// No language: as it is.
	txt := file("notes.txt")
	wants(t, "notes.txt", txt, "func is not a keyword here")
	lacks(t, "notes.txt", txt, `class="t-`)
	// A line too long to scan is plain; the lines around it aren't.
	wide := file("wide.go")
	wants(t, "wide.go", wide, `<span class="t-k">package</span>`, `<td class="src">var s = &#34;yyyy`, `<span class="t-k">func</span> f() {}`)

	// The turn's diffs, each side scanned apart.
	p4 := sc.promptSeq("Add tricky files")
	turn := sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p4), "fragment", "1"))
	var diff string
	for _, l := range links(turn) {
		if strings.Contains(l, "/diff") {
			if body := sc.page(l + "&fragment=1"); strings.Contains(body, "evil.go") {
				diff = body
			}
		}
	}
	wants(t, "evil.go's diff", diff, `class="d-add"`, `<span class="t-c">// &lt;script&gt;alert(2)&lt;/script&gt; &amp; co</span>`, `<span class="t-c">still */</span>`)
	lacks(t, "evil.go's diff", diff, "<script>alert", "style=")
	// A change: the deleted line and the added one are both marked.
	p2 := sc.promptSeq(prompt2)
	for _, l := range links(sc.page(sc.srv.u(fmt.Sprintf("t/%s/turn/%d", sc.thread, p2), "fragment", "1"))) {
		if strings.Contains(l, "/diff") {
			wants(t, "greet.go's diff", sc.page(l+"&fragment=1"),
				`<span class="t-k">return</span> <span class="t-s">&#34;hello&#34;</span>`, `<span class="t-k">return</span> <span class="t-s">&#34;HELLO&#34;</span>`)
		}
	}

	// Over the limit: plain, the page still whole.
	old := MaxHighlightBytes
	MaxHighlightBytes = 16 << 10
	t.Cleanup(func() { MaxHighlightBytes = old })
	big := file("big.go")
	wants(t, "big.go", big, "var x = 1 // filler", "package main")
	lacks(t, "big.go", big, `class="t-`)
	wants(t, "main.go under a lower limit", file("main.go"), `<span class="t-k">func</span>`)

	wants(t, "the style sheet", sc.page(sc.srv.u("static/app.css")), ".t-c", ".t-k", "--tok-s")
	sameSnapshot(t, before, snapshot(t, sc.home))
}
