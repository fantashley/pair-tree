#!/bin/sh
# The live check: runs a real pi, offline, with this extension and a
# scripted model provider (test/faux-provider.ts), in a temporary Git
# repository and PairDB, and checks what Pairtree recorded. It needs no
# credentials and touches nothing outside its temporary folder.
#
#   test/live.sh [PI]
#
# PI is the pi binary (default: `pi` on PATH). pair-tree is $PAIRTREE_BIN,
# else the one on PATH; git and node must be on PATH.
set -eu
ext=$(cd "$(dirname "$0")/.." && pwd -P)
pi=${1:-$(command -v pi)}
pt=${PAIRTREE_BIN:-$(command -v pair-tree)}
work=$(mktemp -d "${TMPDIR:-/tmp}/pair-tree-pi-live.XXXXXX")
trap 'rm -rf "$work"' EXIT

export HOME="$work/home" PAIRTREE_HOME="$work/pairtree" PI_CODING_AGENT_DIR="$work/pi-agent"
export PI_OFFLINE=1 PAIRTREE_BIN="$pt" PAIRTREE_HOOK_RECORD="$work/events.jsonl"
export GIT_CONFIG_GLOBAL="$work/home/.gitconfig" GIT_CONFIG_NOSYSTEM=1
unset PAIRTREE_THREAD PAIRTREE_AGENT_PID
mkdir -p "$HOME" "$work/repo"
git config --global user.name "Test Person"
git config --global user.email person@example.com
git config --global init.defaultBranch main
cd "$work/repo"
git init -q
mkdir .pairtree
echo '{"adopt": true}' >.pairtree/settings.json
echo first >first.txt
git add .
git commit -qm first

fail() {
	echo "live check FAILED: $*" >&2
	echo "--- events sent:" >&2
	cat "$work/events.jsonl" >&2 || true
	exit 1
}
has() { # has WHAT TEXT PATTERN
	printf '%s\n' "$2" | grep -q -- "$3" && return
	case $1 in
	events) fail "no \"$3\" in the events" ;;
	*) fail "$1: no \"$3\" in:
$2" ;;
	esac
}

echo "pi $("$pi" --version 2>&1 | head -1)"

# A whole session in print mode: a prompt, the write tool, the reply.
out=$("$pi" -p -e "$ext/index.ts" -e "$ext/test/faux-provider.ts" --provider faux --model faux-1 \
	"Please write notes" </dev/null 2>&1) || fail "pi -p: $out"
has "pi -p" "$out" "notes written"
thread=$("$pt" --json thread list | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>console.log(JSON.parse(s)[0].id))')
has "blame notes.txt" "$("$pt" blame notes.txt)" "pi (faux/faux-1)  $thread#2"
show=$("$pt" thread show "$thread")
has "thread show" "$show" "user (Test Person)"
has "thread show" "$show" "agent (pi, faux/faux-1)"
has "thread show" "$show" "notes written"
has "session list" "$("$pt" session list)" "pi .*$thread .*released"

# RPC mode: the person's `!` command (through pi's shellPath setting),
# parallel tools, queued messages, an abort, /fork and /clone, /new.
printf '#!%s\necho "$*" >>"%s"\nexec bash "$@"\n' "$(command -v bash)" "$work/shell.log" >"$work/shell"
chmod +x "$work/shell"
mkdir -p "$PI_CODING_AGENT_DIR"
printf '{"shellPath": "%s"}\n' "$work/shell" >"$PI_CODING_AGENT_DIR/settings.json"
node "$ext/test/live-rpc.ts" "$pi" "$ext" "$work/repo" >"$work/rpc.log" 2>&1 || fail "live-rpc: $(cat "$work/rpc.log")"
rpc=$(cat "$work/rpc.log")
has "rpc" "$rpc" "fork: cancelled"
has "rpc" "$rpc" "clone: cancelled"
# A new pi process is a new conversation: its first prompt starts a
# thread of its own, which takes the checkout over; /new starts another.
rpcthread=$(printf '%s\n' "$rpc" | sed -n 's/^notify: Pairtree records this session in thread \([a-z0-9_]*\), so \/fork and \/clone are turned off.*/\1/p' | head -1)
[ -n "$rpcthread" ] || fail "rpc: no notify naming the session's thread in:
$rpc"
[ "$rpcthread" != "$thread" ] || fail "the RPC session's conversation was recorded in the first one's thread $thread"
has "thread show" "$("$pt" thread show "$thread")" "handed over to $rpcthread"
has "blame human.txt" "$("$pt" blame human.txt)" "Test Person"
has "shellPath" "$(cat "$work/shell.log" 2>&1)" "echo by hand > human.txt"
has "blame a.txt" "$("$pt" blame a.txt)" "pi (faux/faux-1)  $rpcthread#"
has "blame b.txt" "$("$pt" blame b.txt)" "pi (faux/faux-1)"
show=$("$pt" thread show "$rpcthread")
for text in "two files written" "Something slow" "slow done" "And then this" "Steer this way" "Go to sleep"; do
	has "thread show" "$show" "$text"
done
newthread=$("$pt" --json thread list | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>console.log(JSON.parse(s)[0].id))')
[ "$newthread" != "$rpcthread" ] || fail "/new's conversation was recorded in thread $rpcthread"
has "thread show" "$("$pt" thread show "$newthread")" "Hello in the new session"
events=$(cat "$work/events.jsonl")
has "events" "$events" '"event":"turn.aborted".*"stopped":true'
has "events" "$events" '"event":"session.end".*"reason":"new"'
has "events" "$events" '"event":"session.start".*"source":"new"'
has "events" "$events" '"tool":"user_bash".*"actor":"human"'

# After a revert, the first session is revoked: resumed, its tool is
# denied. The revert leaves the checkout alone: its thread handed it over
# after the target.
first=$(sed -n 's/.*"session":"\([^"]*\)".*"event":"session.start".*"source":"startup".*/\1/p' "$work/events.jsonl" | head -1)
before=$(cat a.txt)
"$pt" thread revert "$thread" --to 3 >/dev/null
[ "$(cat a.txt)" = "$before" ] || fail "the first thread's revert rewound the checkout another conversation took over"
rm a.txt
out=$("$pi" -p --session "$first" -e "$ext/index.ts" -e "$ext/test/faux-provider.ts" --provider faux --model faux-1 \
	"Now two files" </dev/null 2>&1) || fail "pi -p --session: $out"
has "revoked session" "$out" "this session was revoked"
[ ! -e a.txt ] || fail "the revoked session wrote a.txt"
has "events" "$(cat "$work/events.jsonl")" '"event":"tool.end".*"outcome":"skipped"'

echo "live check passed"
