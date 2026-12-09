// Drives a real pi in RPC mode for the live check (test/live.sh): with
// the extension and the faux provider loaded, it runs a prompt that
// writes a file, the person's `!` command, two parallel writes, a prompt
// with a follow-up queued while it streams, one with a steering message,
// a tool aborted while it runs, /fork and /clone, and /new, then quits.
//
//   node test/live-rpc.ts PI EXTENSION_DIR CWD

import { spawn } from "node:child_process";
import { join } from "node:path";

const [pi, ext, cwd] = process.argv.slice(2);
if (!pi || !ext || !cwd) {
	console.error("usage: live-rpc.ts PI EXTENSION_DIR CWD");
	process.exit(2);
}

type Rec = Record<string, any>;

const child = spawn(
	pi,
	[
		"--mode",
		"rpc",
		"-e",
		join(ext, "index.ts"),
		"-e",
		join(ext, "test", "faux-provider.ts"),
		"--provider",
		"faux",
		"--model",
		"faux-1",
	],
	{ cwd, stdio: ["pipe", "pipe", "inherit"] },
);

const seen: Rec[] = [];
let waiters: { pred: (r: Rec) => boolean; resolve: (r: Rec) => void }[] = [];
let buf = "";
child.stdout.setEncoding("utf8");
child.stdout.on("data", (d: string) => {
	buf += d;
	let i: number;
	while ((i = buf.indexOf("\n")) >= 0) {
		const line = buf.slice(0, i).replace(/\r$/, "");
		buf = buf.slice(i + 1);
		if (line === "") {
			continue;
		}
		const r = JSON.parse(line) as Rec;
		seen.push(r);
		if (r.type === "extension_ui_request" && r.method === "notify") {
			console.log(`notify: ${r.message}`);
		}
		waiters = waiters.filter((w) => {
			if (w.pred(r)) {
				w.resolve(r);
				return false;
			}
			return true;
		});
	}
});

function next(pred: (r: Rec) => boolean, what: string, ms = 30_000): Promise<Rec> {
	return new Promise((resolve, reject) => {
		const t = setTimeout(() => reject(new Error(`timed out waiting for ${what}`)), ms);
		waiters.push({
			pred,
			resolve: (r) => {
				clearTimeout(t);
				resolve(r);
			},
		});
	});
}

let n = 0;
async function command(cmd: Rec): Promise<Rec> {
	const id = `req-${++n}`;
	const res = next((r) => r.type === "response" && r.id === id, `the response to ${cmd.type}`);
	child.stdin.write(JSON.stringify({ id, ...cmd }) + "\n");
	const r = await res;
	if (!r.success) {
		throw new Error(`${cmd.type}: ${r.error}`);
	}
	return r;
}

async function prompt(message: string, also?: () => Promise<void>) {
	const settled = next((r) => r.type === "agent_settled", `"${message}" to settle`);
	await command({ type: "prompt", message });
	if (also) {
		await also();
	}
	const s = await settled;
	console.log(`settled "${message}"${s.aborted ? " (aborted)" : ""}`);
}

async function main() {
	await prompt("Please write notes");

	const bash = await command({ type: "bash", command: "echo by hand > human.txt" });
	console.log(`bash: exit ${bash.data?.exitCode}`);

	await prompt("Now two files");

	await prompt("Something slow", async () => {
		await command({ type: "follow_up", message: "And then this" });
	});

	await prompt("Slow again", async () => {
		await command({ type: "steer", message: "Steer this way" });
	});

	await prompt("Go to sleep", async () => {
		await next((r) => r.type === "tool_execution_start" && r.toolName === "bash", "the bash tool");
		await new Promise((r) => setTimeout(r, 500));
		await command({ type: "abort" });
	});

	const forks = await command({ type: "get_fork_messages" });
	const entryId = forks.data.messages[0].entryId;
	const fork = await command({ type: "fork", entryId });
	console.log(`fork: ${fork.data.cancelled ? "cancelled" : "went ahead"}`);
	const clone = await command({ type: "clone" });
	console.log(`clone: ${clone.data.cancelled ? "cancelled" : "went ahead"}`);

	const fresh = await command({ type: "new_session" });
	console.log(`new session: ${fresh.data.cancelled ? "cancelled" : "started"}`);
	await prompt("Hello in the new session");

	child.stdin.end();
	const code = await new Promise<number | null>((resolve) => child.on("exit", resolve));
	console.log(`pi exited ${code}`);
	const errors = seen.filter((r) => r.type === "extension_error");
	for (const e of errors) {
		console.log(`extension error: ${JSON.stringify(e)}`);
	}
	process.exit(errors.length > 0 ? 1 : 0);
}

main().catch((err) => {
	console.error(`live-rpc: ${err instanceof Error ? err.message : String(err)}`);
	child.kill();
	process.exit(1);
});
