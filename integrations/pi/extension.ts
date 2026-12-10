// The pi extension's mapping of pi's events onto Pairtree's agent
// integration contract (docs/DESIGN.md, "Agent integrations": "Building
// order" has the pi mapping, "In-session rewinds and forks" what /tree,
// /fork and /clone do). index.ts is the entry point pi loads.
//
// A pi extension runs inside pi's process, and an error thrown from a
// tool_call handler blocks the tool, so every handler here catches
// everything: a tool is blocked only when Pairtree's result says deny.

import { createHash, randomUUID } from "node:crypto";
import { homedir } from "node:os";
import { isAbsolute, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import type {
	BashOperations,
	ExtensionAPI,
	ExtensionContext,
	SessionEntry,
	SessionTreeEvent,
} from "@earendil-works/pi-coding-agent";

import { CONTRACT_VERSION, findBinary, type HookEvent, type HookResult, type Outcome, run, sendEvent } from "./hook.ts";

/** The agent name pi's sessions, edits and messages are recorded under. */
export const AGENT = "pi";

export interface Options {
	/** The environment pair-tree is found in and runs with. */
	env?: NodeJS.ProcessEnv;
	/** pi's own shell backend, which the person's `!` commands run through, with pi's `shellPath` setting. */
	localBash?: (shellPath: string | undefined) => BashOperations;
	/** How long an event may take, in milliseconds (default 90s: the hook core waits up to a minute for locks). */
	timeoutMs?: number;
	/** How long session.end may take when pi quits (default 5s); pair-tree is left to finish. */
	endTimeoutMs?: number;
	/** How long the check whether the session is recorded may take (default 10s). */
	checkTimeoutMs?: number;
	/** The agent's process (default: pi's, process.pid). */
	pid?: number;
}

/**
 * sessionKey is the session ID Pairtree records: pi's own, when it can be
 * a file name (store.CheckID), else a stable encoding of it.
 */
export function sessionKey(id: string): string {
	if (/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(id)) {
		return id;
	}
	return "pi-" + createHash("sha256").update(id).digest("hex").slice(0, 40);
}

/** modelName names a pi model as `provider/id`. */
export function modelName(m: { provider?: string; id?: string } | undefined): string | undefined {
	if (!m?.id) {
		return undefined;
	}
	return m.provider ? `${m.provider}/${m.id}` : m.id;
}

/** textOf returns a message's text, noting images it leaves out. */
export function textOf(content: unknown, withImages = true): string {
	if (typeof content === "string") {
		return content;
	}
	if (!Array.isArray(content)) {
		return "";
	}
	const parts: string[] = [];
	let images = 0;
	for (const c of content) {
		if (c?.type === "text" && typeof c.text === "string") {
			parts.push(c.text);
		} else if (c?.type === "image") {
			images++;
		}
	}
	let text = parts.join("\n");
	if (withImages && images > 0) {
		text += `${text === "" ? "" : "\n"}[${images} image${images > 1 ? "s" : ""}]`;
	}
	return text;
}

interface Reply {
	text: string;
	model?: string;
}

/**
 * lastReply returns the text of the last assistant message of a run that
 * has some, after its last user message.
 */
export function lastReply(messages: readonly unknown[]): Reply | undefined {
	for (let i = messages.length - 1; i >= 0; i--) {
		const m = messages[i] as { role?: string; content?: unknown; provider?: string; model?: string };
		if (m?.role === "user") {
			return undefined;
		}
		if (m?.role !== "assistant") {
			continue;
		}
		const text = textOf(m.content, false);
		if (text.trim() !== "") {
			return { text, model: modelName({ provider: m.provider, id: m.model }) };
		}
	}
	return undefined;
}

function shorten(s: string, n: number): string {
	const one = s.replace(/\s+/g, " ").trim();
	return one.length <= n ? one : one.slice(0, n - 1) + "…";
}

/** describeEntry says what a /tree navigation landed on. */
export function describeEntry(entry: SessionEntry | undefined, id: string | null): string {
	if (id === null) {
		return "the start of the conversation";
	}
	if (entry?.type === "message") {
		const m = entry.message as { role?: string; content?: unknown; toolName?: string };
		switch (m.role) {
			case "user":
				return `the prompt "${shorten(textOf(m.content), 200)}" (entry ${id})`;
			case "assistant": {
				const text = textOf(m.content, false);
				return text.trim() === "" ? `a reply (entry ${id})` : `the reply "${shorten(text, 200)}" (entry ${id})`;
			}
			case "toolResult":
				return `the result of a ${m.toolName ?? "tool"} call (entry ${id})`;
		}
	}
	return `entry ${id}`;
}

/** pairtree registers the extension's handlers with pi. */
export function pairtree(pi: ExtensionAPI, opts: Options = {}) {
	const env = opts.env ?? process.env;
	const pid = opts.pid ?? process.pid;
	const timeoutMs = opts.timeoutMs ?? 90_000;
	const endTimeoutMs = opts.endTimeoutMs ?? 5_000;
	const checkTimeoutMs = opts.checkTimeoutMs ?? 10_000;

	const state = {
		session: undefined as string | undefined,
		model: undefined as string | undefined,
		// Context from session.start (after a revert, or that the session
		// is revoked), for the next run's before_agent_start.
		context: undefined as string | undefined,
		// The ID generated for the last prompt delivered, while its turn
		// is open.
		turn: undefined as string | undefined,
		// The reply buffered from the last assistant message with text
		// (and agent_end), sent at agent_settled, or before a queued
		// prompt delivered after it.
		reply: undefined as Reply | undefined,
		// The model each tool call's response came from (pi names the
		// dispatched model on the assistant message, which differs from the
		// selection behind a virtual model).
		callModels: new Map<string, string>(),
		// The files each running tool call writes (scopeOf), sent with its
		// tool.end too.
		callScopes: new Map<string, Scope>(),
		seen: new WeakSet<object>(),
		warned: new Set<string>(),
	};

	// Events go to pair-tree one at a time, in the order pi sends them.
	let tail: Promise<unknown> = Promise.resolve();
	function enqueue<T>(fn: () => Promise<T>): Promise<T> {
		const p = tail.then(fn, fn);
		tail = p.catch(() => undefined);
		return p;
	}

	function say(ctx: ExtensionContext, msg: string) {
		try {
			if (ctx.hasUI) {
				ctx.ui.notify(msg, "warning");
			} else {
				process.stderr.write(msg + "\n");
			}
		} catch {
			// Nowhere to say it.
		}
	}

	function sayOnce(ctx: ExtensionContext, msg: string) {
		if (!state.warned.has(msg)) {
			state.warned.add(msg);
			say(ctx, msg);
		}
	}

	function report(ctx: ExtensionContext, event: string, out: Outcome) {
		if (out.error) {
			sayOnce(ctx, `Pairtree: ${out.error}; pi's ${event} wasn't recorded.`);
		}
		if (out.result.warning) {
			say(ctx, out.result.warning);
		}
		const lines = out.stderr
			.split("\n")
			.filter((l) => l.trim() !== "" && !(out.result.warning ?? "").includes(l.replace(/^pair-tree: warning: /, "")));
		if (lines.length > 0) {
			say(ctx, lines.join("\n"));
		}
	}

	function sessionOf(ctx: ExtensionContext): string {
		state.session ??= sessionKey(ctx.sessionManager.getSessionId());
		return state.session;
	}

	const noBinary =
		"Pairtree: the pair-tree binary wasn't found (put it on PATH or set PAIRTREE_BIN); this pi session isn't recorded.";

	async function send(
		ctx: ExtensionContext,
		fields: Partial<HookEvent> & { event: string },
		limit = timeoutMs,
		leaveRunning = false,
	): Promise<HookResult> {
		const bin = findBinary(env);
		if (bin === undefined) {
			sayOnce(ctx, noBinary);
			return {};
		}
		const ev: HookEvent = {
			v: CONTRACT_VERSION,
			agent: AGENT,
			session: sessionOf(ctx),
			cwd: ctx.cwd,
			pid,
			model: state.model,
			...fields,
		};
		const out = await enqueue(() => sendEvent(bin, ev, { timeoutMs: limit, leaveRunning, env }));
		report(ctx, ev.event, out);
		return out.result;
	}

	// guard runs a handler, turning any failure into a warning: nothing
	// Pairtree does may stop pi.
	async function guard<T>(ctx: ExtensionContext, fn: () => Promise<T> | T): Promise<T | undefined> {
		try {
			return await fn();
		} catch (err) {
			say(ctx, `Pairtree: ${err instanceof Error ? err.message : String(err)}`);
			return undefined;
		}
	}

	// recorded returns the thread this session records, or undefined if it
	// records none (or that can't be told).
	async function recorded(ctx: ExtensionContext): Promise<string | undefined> {
		const bin = findBinary(env);
		if (bin === undefined) {
			return undefined;
		}
		const r = await enqueue(() => run(bin, ["--json", "session", "list"], "", { timeoutMs: checkTimeoutMs, env }));
		if (r.error || r.code !== 0) {
			return undefined;
		}
		let list: unknown;
		try {
			list = JSON.parse(r.stdout);
		} catch {
			return undefined;
		}
		if (!Array.isArray(list)) {
			return undefined;
		}
		const key = sessionOf(ctx);
		// Recorded by this process: another pi that opened the same session
		// (pi --session) takes its lease, and then records it instead.
		for (const s of list as { id?: string; agent?: string; thread?: string; state?: string; lease?: { pid?: number } }[]) {
			if (s?.agent === AGENT && s.id === key && s.state === "live" && s.thread && s.lease?.pid === pid) {
				return s.thread;
			}
		}
		return undefined;
	}

	// modelOf returns the model whose response made a call: its own, or
	// the call's that made it (a nested call's ID is `<parent>/<n>`).
	function modelOf(call: string, parent: string | undefined): string | undefined {
		for (let id: string | undefined = call; id !== undefined; ) {
			const m = state.callModels.get(id);
			if (m !== undefined) {
				return m;
			}
			const slash = id.lastIndexOf("/");
			id = slash > 0 ? id.slice(0, slash) : undefined;
		}
		return parent === undefined ? state.model : modelOf(parent, undefined);
	}

	pi.on("session_start", (event, ctx) =>
		guard(ctx, async () => {
			state.session = sessionKey(ctx.sessionManager.getSessionId());
			state.model = modelName(ctx.model);
			state.context = state.turn = state.reply = undefined;
			state.callModels.clear();
			const res = await send(ctx, {
				event: "session.start",
				source: event.reason,
				transcript: ctx.sessionManager.getSessionFile(),
			});
			if (res.context) {
				state.context = res.context;
			}
		}),
	);

	pi.on("session_shutdown", (event, ctx) =>
		guard(ctx, async () => {
			// pi waits for this handler before it starts the next session
			// (/new, /resume, /fork, /reload): the session's end must finish
			// first, or the next one may find the lease still held, or a late
			// end release it. Only when pi quits is pair-tree left to finish.
			if (event.reason === "quit") {
				await send(ctx, { event: "session.end", reason: event.reason, model: undefined }, endTimeoutMs, true);
			} else {
				await send(ctx, { event: "session.end", reason: event.reason, model: undefined });
			}
			state.turn = state.reply = undefined;
			state.callModels.clear();
		}),
	);

	pi.on("model_select", (event, ctx) =>
		guard(ctx, () => {
			state.model = modelName(event.model) ?? state.model;
		}),
	);

	// Context for the model goes with the next run: pi takes a message
	// from before_agent_start, not from session_start.
	pi.on("before_agent_start", (_event, ctx) =>
		guard(ctx, async () => {
			await enqueue(async () => undefined);
			const content = state.context;
			if (content === undefined) {
				return undefined;
			}
			state.context = undefined;
			return { message: { customType: "pair-tree", content, display: false } };
		}),
	);

	// Each user message, when pi delivers it to the model: a typed
	// prompt, and queued steering and follow-up messages, which reach the
	// model inside a run without a before_agent_start of their own. Each
	// assistant message with text is the turn's reply so far.
	pi.on("message_end", (event, ctx) =>
		guard(ctx, async () => {
			const m = event.message;
			if (m.role === "assistant") {
				const model = modelName({ provider: m.provider, id: m.model });
				for (const part of Array.isArray(m.content) ? m.content : []) {
					if (part?.type === "toolCall" && typeof part.id === "string" && model !== undefined) {
						state.callModels.set(part.id, model);
					}
				}
				const r = lastReply([m]);
				if (r) {
					state.reply = r;
				}
				return undefined;
			}
			if (m.role !== "user" || state.seen.has(m)) {
				return undefined;
			}
			state.seen.add(m);
			// A queued message delivered after the agent replied: that
			// reply ends the turn before. The new turn is set, and the
			// earlier turn's end and the prompt are both queued, before
			// anything is awaited: should events ever overlap, a tool
			// call in between names the new turn and is sent after its
			// prompt.
			const { turn: before, reply } = state;
			const turn = randomUUID();
			state.turn = turn;
			state.reply = undefined;
			const end =
				before !== undefined && reply !== undefined
					? send(ctx, { event: "turn.end", turn: before, reply: reply.text, model: reply.model ?? state.model })
					: undefined;
			const prompt = send(ctx, { event: "prompt", text: textOf(m.content), turn });
			const [, res] = await Promise.all([end, prompt]);
			if (res.context) {
				state.context = res.context;
			}
			return undefined;
		}),
	);

	pi.on("tool_call", (event, ctx) =>
		guard(ctx, async () => {
			const scope = scopeOf(event.toolName, (event as { input?: unknown }).input, ctx.cwd);
			state.callScopes.set(event.toolCallId, scope);
			const res = await send(ctx, {
				event: "tool.start",
				call: event.toolCallId,
				tool: event.toolName,
				parent_call: event.parentToolCallId,
				turn: state.turn,
				model: modelOf(event.toolCallId, event.parentToolCallId),
				...scope,
			});
			if (res.deny) {
				return { block: true, reason: res.deny };
			}
			return undefined;
		}),
	);

	pi.on("tool_execution_end", (event, ctx) =>
		guard(ctx, async () => {
			// No durationMs: the tool never ran (blocked, unknown, invalid
			// arguments, aborted first).
			const outcome = event.durationMs === undefined ? "skipped" : event.isError ? "failed" : "completed";
			const model = modelOf(event.toolCallId, event.parentToolCallId);
			state.callModels.delete(event.toolCallId);
			const scope = state.callScopes.get(event.toolCallId) ?? {};
			state.callScopes.delete(event.toolCallId);
			await send(ctx, {
				event: "tool.end",
				call: event.toolCallId,
				tool: event.toolName,
				parent_call: event.parentToolCallId,
				outcome,
				turn: state.turn,
				model,
				...scope,
			});
		}),
	);

	pi.on("agent_end", (event, ctx) =>
		guard(ctx, () => {
			const r = lastReply(event.messages);
			if (r) {
				state.reply = r;
			}
		}),
	);

	pi.on("agent_settled", (event, ctx) =>
		guard(ctx, async () => {
			const { turn, reply } = state;
			state.turn = state.reply = undefined;
			if (event.aborted) {
				await send(ctx, { event: "turn.aborted", turn, reason: "aborted", stopped: true });
			} else {
				await send(ctx, { event: "turn.end", turn, reply: reply?.text, model: reply?.model ?? state.model });
			}
		}),
	);

	// The person's own `!` and `!!` commands: run through pi's shell
	// backend, bracketed as a human tool.
	pi.on("user_bash", (_event, ctx) =>
		guard(ctx, () => {
			if (!opts.localBash || findBinary(env) === undefined) {
				return undefined;
			}
			const local = opts.localBash(shellPathOf(pi));
			const operations: BashOperations = {
				exec: async (command, cwd, o) => {
					const call = `user-bash-${randomUUID()}`;
					const human = { tool: "user_bash", call, actor: "human" as const, cwd, model: undefined };
					const res = await guard(ctx, () => send(ctx, { event: "tool.start", ...human }));
					if (res?.deny) {
						// The hook core's reasons say "Pairtree: " already.
						const why = res.deny.startsWith("Pairtree: ") ? res.deny : `Pairtree: ${res.deny}`;
						o.onData(Buffer.from(`${why}\n`));
						return { exitCode: 1 };
					}
					let outcome: "completed" | "failed" = "failed";
					try {
						const r = await local.exec(command, cwd, o);
						if (r.exitCode === 0) {
							outcome = "completed";
						}
						return r;
					} finally {
						await guard(ctx, () => send(ctx, { event: "tool.end", ...human, outcome }));
					}
				},
			};
			return { operations };
		}),
	);

	// /tree rewinds the conversation, never the files: it goes ahead only
	// once the person confirms that, and where it lands is recorded.
	pi.on("session_before_tree", (event, ctx) =>
		guard(ctx, async () => {
			const thread = await recorded(ctx);
			if (thread === undefined) {
				return undefined;
			}
			const why =
				`Pairtree records this session in thread ${thread}. /tree goes back in pi's conversation, ` +
				"but not in the files: they stay as they are, and the thread keeps its history. " +
				`To rewind the files too, cancel, run \`pair-tree thread revert ${thread} --to EVENT\` ` +
				`(\`pair-tree thread show ${thread}\` lists the events) and start a new pi session.`;
			if (!ctx.hasUI) {
				say(ctx, `${why} /tree was cancelled: it can't be confirmed here.`);
				return { cancel: true };
			}
			const ok = await ctx.ui.confirm("Go back in the conversation only?", why, { signal: event.signal });
			return ok ? undefined : { cancel: true };
		}),
	);

	pi.on("session_tree", (event: SessionTreeEvent, ctx) =>
		guard(ctx, async () => {
			if (event.newLeafId === event.oldLeafId) {
				return;
			}
			const entry = event.newLeafId === null ? undefined : ctx.sessionManager.getEntry(event.newLeafId);
			let text = `pi went back in the conversation (/tree) to ${describeEntry(entry, event.newLeafId)}. The files were not rewound.`;
			if (event.summaryEntry) {
				text += " pi added a summary of the branch it left.";
			}
			await send(ctx, { event: "notification", text });
		}),
	);

	// /fork and /clone would hand a new session, carrying this one's
	// history, the thread's lease: Pairtree forks threads instead.
	pi.on("session_before_fork", (_event, ctx) =>
		guard(ctx, async () => {
			const thread = await recorded(ctx);
			if (thread === undefined) {
				return undefined;
			}
			say(
				ctx,
				`Pairtree records this session in thread ${thread}, so /fork and /clone are turned off. ` +
					`To branch off, run \`pair-tree thread fork ${thread} --at EVENT\` ` +
					`(\`pair-tree thread show ${thread}\` lists the events), mount the fork's worktree ` +
					"(`pair-tree worktree mount WORKTREE DIR`) and start pi there.",
			);
			return { cancel: true };
		}),
	);
}

// shellPathOf returns pi's effective `shellPath` setting, as pi resolves it
// for `!` commands it runs itself (a leading `~` is the home folder, and a
// `file://` URL its path).
export function shellPathOf(pi: Pick<ExtensionAPI, "getSettings">): string | undefined {
	let p: unknown;
	try {
		p = pi.getSettings?.().shellPath;
	} catch {
		return undefined;
	}
	if (typeof p !== "string" || p === "") {
		return undefined;
	}
	if (p === "~") {
		return homedir();
	}
	if (p.startsWith("~/")) {
		return join(homedir(), p.slice(2));
	}
	if (p.startsWith("file://")) {
		try {
			return fileURLToPath(p);
		} catch {
			return p;
		}
	}
	return p;
}

/** The files a tool call writes, and whether it writes only those. */
export interface Scope {
	paths?: string[];
	scoped?: boolean;
}

const WRITERS = new Set(["write", "edit"]);
const READERS = new Set(["read", "grep", "find", "ls"]);

/**
 * The files a pi tool writes (see docs/DESIGN.md, "Guest checkouts"):
 * `write` and `edit` write only `input.path` (relative to `cwd`), the
 * readers nothing; any other tool may write anywhere.
 */
export function scopeOf(tool: string, input: unknown, cwd: string): Scope {
	if (READERS.has(tool)) {
		return { scoped: true };
	}
	const path = (input as { path?: unknown } | undefined)?.path;
	if (!WRITERS.has(tool) || typeof path !== "string" || path === "") {
		return {};
	}
	const p = path === "~" || path.startsWith("~/") ? join(homedir(), path.slice(1)) : path;
	return { paths: [isAbsolute(p) ? p : resolve(cwd, p)], scoped: true };
}
