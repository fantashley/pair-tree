// A stand-in for the pair-tree binary in the extension's tests: a script
// that logs what it is run with and answers as its environment says.
//
//   STUB_LOG       file each run appends {args, input} to, one JSON line
//   STUB_MODE      ok (default), fail (exits 1 printing no result),
//                  garbage (prints a result that isn't JSON), or hang
//   STUB_RESULTS   JSON: event name → the result to print
//   STUB_SESSIONS  JSON printed for `session list`
//   STUB_PIDS      file each run appends its process ID to
//   STUB_DELAY_MS  how long each run waits before it answers (and logs)
//   STUB_EXIT      the exit status after answering (default 0)

import { chmodSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const script = `
const fs = require("node:fs");
const env = process.env;
if (env.STUB_PIDS) fs.appendFileSync(env.STUB_PIDS, process.pid + "\\n");
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (d) => (input += d));
process.stdin.on("end", () => setTimeout(answer, Number(env.STUB_DELAY_MS || 0)));
function answer() {
	const args = process.argv.slice(2);
	if (env.STUB_LOG) fs.appendFileSync(env.STUB_LOG, JSON.stringify({ args, input }) + "\\n");
	const mode = env.STUB_MODE || "ok";
	if (mode === "hang") {
		setInterval(() => {}, 1 << 30);
		return;
	}
	if (mode === "fail") {
		process.stderr.write("stub: failing\\n");
		process.exit(1);
	}
	if (mode === "garbage") {
		process.stdout.write("not json\\n");
		return;
	}
	if (args.includes("session")) {
		process.stdout.write((env.STUB_SESSIONS || "[]") + "\\n");
		return;
	}
	const ev = JSON.parse(input);
	const results = JSON.parse(env.STUB_RESULTS || "{}");
	if (env.STUB_STDERR) process.stderr.write(env.STUB_STDERR + "\\n");
	process.stdout.write(JSON.stringify(results[ev.event] || {}) + "\\n");
	process.exitCode = Number(env.STUB_EXIT || 0);
}
`;

export interface Stub {
	bin: string;
	dir: string;
	log: string;
	pids: string;
	/** The runs so far: their arguments and the event each read. */
	runs(): { args: string[]; ev: Record<string, unknown> }[];
	/** The events so far. */
	events(): Record<string, unknown>[];
}

export function makeStub(): Stub {
	const dir = mkdtempSync(join(tmpdir(), "pair-tree-pi-test-"));
	const bin = join(dir, "pair-tree");
	writeFileSync(bin, `#!${process.execPath}\n${script}`);
	chmodSync(bin, 0o755);
	const log = join(dir, "log.jsonl");
	const pids = join(dir, "pids");
	const runs = () => {
		let text = "";
		try {
			text = readFileSync(log, "utf8");
		} catch {
			return [];
		}
		return text
			.split("\n")
			.filter((l) => l !== "")
			.map((l) => {
				const r = JSON.parse(l) as { args: string[]; input: string };
				return { args: r.args, ev: r.input === "" ? {} : (JSON.parse(r.input) as Record<string, unknown>) };
			});
	};
	return {
		bin,
		dir,
		log,
		pids,
		runs,
		events: () => runs().filter((r) => r.args.join(" ") === "hook event").map((r) => r.ev),
	};
}
