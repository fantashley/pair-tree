// Runs `pair-tree hook event`: one contract event as JSON on stdin, one
// result as JSON on stdout (docs/DESIGN.md, "Agent integrations"). It
// never throws: every failure (no binary, a timeout, a crash, bad JSON)
// comes back as an error string, so the extension can warn and go on.

import { spawn } from "node:child_process";
import { accessSync, constants, statSync } from "node:fs";
import { homedir } from "node:os";
import { delimiter, join } from "node:path";

/** The contract's version this extension sends. */
export const CONTRACT_VERSION = 1;

/** A contract event (see `pair-tree hook event --schema`). */
export interface HookEvent {
	v: number;
	event: string;
	agent: string;
	session: string;
	cwd: string;
	pid?: number;
	turn?: string;
	model?: string;
	source?: string;
	transcript?: string;
	reason?: string;
	text?: string;
	call?: string;
	tool?: string;
	parent_call?: string;
	paths?: string[];
	scoped?: boolean;
	actor?: "agent" | "human";
	outcome?: "completed" | "failed" | "skipped" | "unknown";
	reply?: string;
	stopped?: boolean;
}

/** The hook core's answer to an event. */
export interface HookResult {
	deny?: string;
	context?: string;
	warning?: string;
}

/** What a run of pair-tree gave: its result, its stderr, or why it failed. */
export interface Outcome {
	result: HookResult;
	stderr: string;
	error?: string;
}

export interface RunOptions {
	/** How long to wait for pair-tree, in milliseconds. */
	timeoutMs: number;
	/**
	 * On a timeout, leave pair-tree running (to finish what it does, after
	 * pi exits) instead of killing it.
	 */
	leaveRunning?: boolean;
	env?: NodeJS.ProcessEnv;
}

// The Nix package sets this to its own binary; in a clone it stays empty.
const packaged = "";

function executable(path: string): boolean {
	try {
		accessSync(path, constants.X_OK);
		return statSync(path).isFile();
	} catch {
		return false;
	}
}

/**
 * findBinary returns the pair-tree binary: $PAIRTREE_BIN, else the
 * packaged one, else the one on PATH, else where `go install` puts it
 * ($GOBIN, $GOPATH/bin, ~/go/bin). It returns undefined if there is none.
 */
export function findBinary(env: NodeJS.ProcessEnv = process.env): string | undefined {
	if (env.PAIRTREE_BIN) {
		return env.PAIRTREE_BIN;
	}
	if (packaged !== "" && executable(packaged)) {
		return packaged;
	}
	for (const dir of (env.PATH ?? "").split(delimiter)) {
		if (dir !== "" && executable(join(dir, "pair-tree"))) {
			return join(dir, "pair-tree");
		}
	}
	const gopath = (env.GOPATH ?? "").split(delimiter)[0];
	for (const dir of [env.GOBIN, gopath ? join(gopath, "bin") : "", join(env.HOME || homedir(), "go", "bin")]) {
		if (dir && executable(join(dir, "pair-tree"))) {
			return join(dir, "pair-tree");
		}
	}
	return undefined;
}

/** The most output kept from pair-tree, in bytes. */
const maxOutput = 1 << 20;

/**
 * run runs `bin args…` with input on stdin and resolves to its stdout,
 * stderr and exit code, or to an error. It never rejects.
 */
export function run(
	bin: string,
	args: string[],
	input: string,
	opts: RunOptions,
): Promise<{ stdout: string; stderr: string; code: number | null; error?: string }> {
	return new Promise((resolve) => {
		let stdout = "";
		let stderr = "";
		let done = false;
		let timer: NodeJS.Timeout | undefined;
		const finish = (code: number | null, error?: string) => {
			if (done) {
				return;
			}
			done = true;
			if (timer) {
				clearTimeout(timer);
			}
			resolve({ stdout, stderr, code, error });
		};
		let child: ReturnType<typeof spawn>;
		try {
			child = spawn(bin, args, {
				stdio: ["pipe", "pipe", "pipe"],
				env: opts.env ?? process.env,
				// Its own process group: a Ctrl-C meant for pi doesn't
				// interrupt it, and a timeout kills what it started too.
				detached: process.platform !== "win32",
			});
		} catch (err) {
			finish(null, `running ${bin}: ${message(err)}`);
			return;
		}
		child.on("error", (err) => finish(null, `running ${bin}: ${message(err)}`));
		child.stdout?.setEncoding("utf8");
		child.stderr?.setEncoding("utf8");
		child.stdout?.on("data", (d: string) => {
			if (stdout.length < maxOutput) {
				stdout += d;
			}
		});
		child.stderr?.on("data", (d: string) => {
			if (stderr.length < maxOutput) {
				stderr += d;
			}
		});
		child.on("close", (code) => finish(code));
		// pair-tree may exit before reading all of it.
		child.stdin?.on("error", () => {});
		child.stdin?.end(input);
		timer = setTimeout(() => {
			if (opts.leaveRunning) {
				child.stdin?.destroy();
				child.stdout?.destroy();
				child.stderr?.destroy();
				child.unref();
			} else {
				kill(child);
			}
			finish(null, `${bin} took longer than ${Math.round(opts.timeoutMs / 1000)}s`);
		}, opts.timeoutMs);
	});
}

function kill(child: ReturnType<typeof spawn>) {
	try {
		if (child.pid !== undefined && process.platform !== "win32") {
			process.kill(-child.pid, "SIGKILL");
		} else {
			child.kill("SIGKILL");
		}
	} catch {
		// Already gone.
	}
}

function message(err: unknown): string {
	return err instanceof Error ? err.message : String(err);
}

/**
 * sendEvent runs `bin hook event` on the event. A missing or failing
 * binary, a timeout and output that isn't a result all come back as
 * Outcome.error with an empty result.
 */
export async function sendEvent(bin: string, ev: HookEvent, opts: RunOptions): Promise<Outcome> {
	const r = await run(bin, ["hook", "event"], JSON.stringify(ev), opts);
	const stderr = r.stderr.trim();
	if (r.error) {
		return { result: {}, stderr, error: r.error };
	}
	// The hook always exits 0: a run that didn't failed, whatever it
	// printed, so its result (a deny included) isn't acted on.
	if (r.code !== 0) {
		return { result: {}, stderr, error: `pair-tree hook event exited ${r.code ?? "on a signal"}` };
	}
	let result: unknown;
	try {
		result = JSON.parse(r.stdout);
	} catch {
		return { result: {}, stderr, error: "pair-tree hook event printed no result" };
	}
	if (result === null || typeof result !== "object" || Array.isArray(result)) {
		return { result: {}, stderr, error: "pair-tree hook event printed no result" };
	}
	const out: HookResult = {};
	for (const k of ["deny", "context", "warning"] as const) {
		const v = (result as Record<string, unknown>)[k];
		if (typeof v === "string" && v !== "") {
			out[k] = v;
		}
	}
	return { result: out, stderr };
}
