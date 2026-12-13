package highlight

import "strings"

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

var (
	dq    = quote{open: `"`, close: `"`, escape: true}
	sq    = quote{open: `'`, close: `'`, escape: true}
	char  = quote{open: `'`, close: `'`, escape: true, short: 10}
	tick  = quote{open: "`", close: "`", multi: true}
	slash = [][2]string{{"/*", "*/"}}
)

const cWords = `auto break case char const continue default do double else enum extern float for goto if inline int long
	register restrict return short signed sizeof static struct switch typedef union unsigned void volatile while
	bool true false nullptr NULL class namespace template typename public private protected virtual override final
	new delete this throw try catch using operator friend explicit constexpr noexcept static_cast dynamic_cast
	const_cast reinterpret_cast mutable decltype nullptr_t size_t include define ifdef ifndef endif pragma`

var langs = []struct {
	lang  *Lang
	exts  string
	names string
}{
	{&Lang{name: "Go", line: []string{"//"}, block: slash, quotes: []quote{dq, tick, char},
		keywords: words(`break case chan const continue default defer else fallthrough for func go goto if import interface
			map package range return select struct switch type var nil true false iota any error string bool byte rune
			int int8 int16 int32 int64 uint uint8 uint16 uint32 uint64 uintptr float32 float64 complex64 complex128
			append cap close copy delete len make new panic print println recover min max clear`)},
		"go", ""},
	{&Lang{name: "JavaScript", line: []string{"//"}, block: slash, quotes: []quote{dq, sq, tick},
		keywords: words(`abstract any as async await boolean break case catch class const constructor continue debugger declare
			default delete do else enum export extends false finally for from function get if implements import in
			instanceof interface is keyof let module namespace never new null number object of package private
			protected public readonly require return set static string super switch symbol this throw true try type
			typeof undefined unknown var void while with yield`)},
		"js mjs cjs jsx ts mts cts tsx", ""},
	{&Lang{name: "Python", line: []string{"#"},
		quotes: []quote{{open: `"""`, close: `"""`, escape: true, multi: true}, {open: `'''`, close: `'''`, escape: true, multi: true}, dq, sq},
		keywords: words(`False None True and as assert async await break class continue def del elif else except finally for
			from global if import in is lambda match case nonlocal not or pass raise return try while with yield self`)},
		"py pyi", ""},
	{&Lang{name: "Rust", line: []string{"//"}, block: slash, quotes: []quote{dq, char},
		keywords: words(`as async await break const continue crate dyn else enum extern false fn for if impl in let loop match mod
			move mut pub ref return self Self static struct super trait true type unsafe use where while bool char str
			u8 u16 u32 u64 u128 usize i8 i16 i32 i64 i128 isize f32 f64 String Vec Option Result Some None Ok Err Box`)},
		"rs", ""},
	{&Lang{name: "C", line: []string{"//"}, block: slash, quotes: []quote{dq, char}, keywords: words(cWords)},
		"c h cc cpp cxx hh hpp hxx m mm", ""},
	{&Lang{name: "Java", line: []string{"//"}, block: slash, quotes: []quote{{open: `"""`, close: `"""`, escape: true, multi: true}, dq, char},
		keywords: words(`abstract assert boolean break byte case catch char class const continue default do double else enum
			extends final finally float for goto if implements import instanceof int interface long native new package
			private protected public return short static strictfp super switch synchronized this throw throws
			transient try void volatile while true false null var record sealed permits yield
			fun val when object companion data override open internal lateinit suspend is in out by typealias
			using namespace string decimal foreach readonly ref struct async await get set virtual
			let func guard defer protocol extension init deinit self nil inout mutating where`)},
		"java kt kts cs swift scala groovy gradle", ""},
	{&Lang{name: "Shell", line: []string{"#"}, quotes: []quote{dq, {open: `'`, close: `'`}},
		keywords: words(`if then else elif fi for while until do done case esac in function select time return exit break continue
			local export readonly declare typeset unset set shift source alias echo printf read cd test trap eval exec`)},
		"sh bash zsh ksh fish envrc", ".bashrc .zshrc .profile .envrc"},
	{&Lang{name: "Nix", line: []string{"#"}, block: slash, dash: true,
		quotes:   []quote{{open: `''`, close: `''`, multi: true}, dq},
		keywords: words(`assert else if in inherit let or rec then with true false null import builtins throw abort`)},
		"nix", ""},
	{&Lang{name: "JSON", quotes: []quote{dq}, keywords: words(`true false null`)}, "json jsonl ndjson", ""},
	{&Lang{name: "YAML", line: []string{"#"}, quotes: []quote{dq, {open: `'`, close: `'`}},
		keywords: words(`true false null yes no on off`)},
		"yaml yml", ""},
	{&Lang{name: "TOML", line: []string{"#"},
		quotes:   []quote{{open: `"""`, close: `"""`, escape: true, multi: true}, {open: `'''`, close: `'''`, multi: true}, dq, {open: `'`, close: `'`}},
		keywords: words(`true false inf nan`)},
		"toml", "cargo.lock"},
	{&Lang{name: "CSS", block: slash, dash: true, quotes: []quote{dq, sq},
		keywords: words(`important media import supports keyframes font-face layer container root not and or from to var calc`)},
		"css scss less", ""},
	{&Lang{name: "HTML", text: true, block: [][2]string{{"<!--", "-->"}}, quotes: []quote{dq}},
		"html htm xml svg xhtml vue", ""},
	{&Lang{name: "SQL", line: []string{"--"}, block: slash, fold: true, quotes: []quote{{open: `'`, close: `'`}, {open: `"`, close: `"`}},
		keywords: words(`select from where insert into values update set delete create table index view drop alter add column
			primary key foreign references not null unique default check constraint join inner left right outer full
			cross on using group by order having limit offset union all distinct as and or in is like between exists
			case when then else end begin commit rollback transaction with recursive returning if integer text real
			blob boolean varchar timestamp true false`)},
		"sql", ""},
	{&Lang{name: "Ruby", line: []string{"#"}, quotes: []quote{dq, sq},
		keywords: words(`alias and begin break case class def defined do else elsif end ensure false for if in module next nil not
			or redo rescue retry return self super then true undef unless until when while yield require attr_reader
			attr_writer attr_accessor private protected public raise lambda proc`)},
		"rb rake gemspec", "rakefile gemfile"},
	{&Lang{name: "Lua", line: []string{"--"}, block: [][2]string{{"--[[", "]]"}}, quotes: []quote{dq, sq, {open: "[[", close: "]]", multi: true}},
		keywords: words(`and break do else elseif end false for function goto if in local nil not or repeat return then true until while`)},
		"lua", ""},
	{&Lang{name: "Make", line: []string{"#"}, quotes: []quote{dq, {open: `'`, close: `'`}},
		keywords: words(`ifeq ifneq ifdef ifndef else endif include define endef export unexport override PHONY`)},
		"mk mak", "makefile gnumakefile"},
	{&Lang{name: "Dockerfile", line: []string{"#"}, quotes: []quote{dq, {open: `'`, close: `'`}},
		keywords: words(`FROM RUN CMD LABEL EXPOSE ENV ADD COPY ENTRYPOINT VOLUME USER WORKDIR ARG ONBUILD STOPSIGNAL HEALTHCHECK SHELL AS`)},
		"dockerfile", "dockerfile containerfile"},
	{&Lang{name: "Markdown", text: true, block: [][2]string{{"<!--", "-->"}},
		quotes: []quote{{open: "```", close: "```", multi: true}, {open: "`", close: "`"}}},
		"md markdown", ""},
}

var byExt, byName = map[string]*Lang{}, map[string]*Lang{}

func init() {
	// Lua's long comment opens with its line comment's opener: block
	// comments are tried first, so it wins.
	for _, l := range langs {
		for _, e := range strings.Fields(l.exts) {
			byExt[e] = l.lang
		}
		for _, n := range strings.Fields(l.names) {
			byName[n] = l.lang
		}
	}
}
