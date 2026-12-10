// Tests of the pi extension against a mocked extension API and a stub
// pair-tree binary (stub.ts) that answers, fails or hangs.
//
// Run: node --test test/

import assert from "node:assert/strict";
import { copyFileSync, mkdirSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, it } from "node:test";

import { AGENT, describeEntry, lastReply, type Options, pairtree, scopeOf, sessionKey, textOf } from "../extension.ts";
import { findBinary } from "../hook.ts";
import { makeStub, type Stub } from "./stub.ts";

type Handler = (event: any, ctx: any) => unknown;

// MockPi records the handlers the extension registers and runs them as
// pi does: in order, each awaited, the last result that isn't undefined
// winning.
class MockPi {
	handlers = new Map<string, Handler[]>();
	settings: Record<string, unknown> = {};
	getSettings() {
		return this.settings;
	}
	on(name: string, h: Handler) {
		const list = this.handlers.get(name) ?? [];
		list.push(h);
		this.handlers.set(name, list);
		return () => {};
	}
	async emit(name: string, event: Record<string, unknown>, ctx: any): Promise<any> {
		let result: unknown;
		for (const h of this.handlers.get(name) ?? []) {
			const r = await h({ type: name, ...event }, ctx);
			if (r !== undefined) {
				result = r;
			}
		}
		return result;
	}
}

interface Ctx {
	cwd: string;
	hasUI: boolean;
	model: { provider: string; id: string } | undefined;
	notes: string[];
	confirms: string[];
	confirmAnswer: boolean;
	entries: Record<string, unknown>;
	sessionId: string;
	ui: { notify(msg: string, type?: string): void; confirm(title: string, msg: string): Promise<boolean> };
	sessionManager: {
		getSessionId(): string;
		getSessionFile(): string | undefined;
		getEntry(id: string): unknown;
	};
}

function makeCtx(cwd: string): Ctx {
	const ctx: Ctx = {
		cwd,
		hasUI: true,
		model: { provider: "faux", id: "model-a" },
		notes: [],
		confirms: [],
		confirmAnswer: true,
		entries: {},
		sessionId: "0b5e6c1a-1111-4222-8333-944455556666",
		ui: {
			notify: (msg) => ctx.notes.push(msg),
			confirm: async (_title, msg) => {
				ctx.confirms.push(msg);
				return ctx.confirmAnswer;
			},
		},
		sessionManager: {
			getSessionId: () => ctx.sessionId,
			getSessionFile: () => join(cwd, "session.jsonl"),
			getEntry: (id) => ctx.entries[id],
		},
	};
	return ctx;
}

interface Setup {
	pi: MockPi;
	ctx: Ctx;
	stub: Stub;
	env: NodeJS.ProcessEnv;
}

let cleanups: (() => void)[] = [];
afterEach(() => {
	for (const c of cleanups) {
		c();
	}
	cleanups = [];
});

function setup(env: NodeJS.ProcessEnv = {}, opts: Options = {}): Setup {
	const stub = makeStub();
	const fullEnv: NodeJS.ProcessEnv = {
		PATH: process.env.PATH,
		PAIRTREE_BIN: stub.bin,
		STUB_LOG: stub.log,
		STUB_PIDS: stub.pids,
		...env,
	};
	const pi = new MockPi();
	pairtree(pi as any, { env: fullEnv, pid: 4242, ...opts });
	cleanups.push(() => {
		// Kill what a test left running.
		let pids = "";
		try {
			pids = readFileSync(stub.pids, "utf8");
		} catch {
			return;
		}
		for (const p of pids.split("\n").filter((l) => l !== "")) {
			try {
				process.kill(Number(p), "SIGKILL");
			} catch {
				// Gone.
			}
		}
	});
	return { pi, ctx: makeCtx(stub.dir), stub, env: fullEnv };
}

const user = (text: string) => ({ role: "user", content: [{ type: "text", text }], timestamp: 1 });
const assistant = (text: string, model = "model-a", calls: string[] = []) => ({
	role: "assistant",
	content: [{ type: "text", text }, ...calls.map((id) => ({ type: "toolCall", id, name: "write", arguments: {} }))],
	provider: "faux",
	model,
	stopReason: "stop",
});

function alive(pid: number): boolean {
	try {
		process.kill(pid, 0);
		return true;
	} catch {
		return false;
	}
}

describe("a turn", () => {
	it("sends the contract's events in order", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "startup" }, ctx);
		await pi.emit("before_agent_start", { messageType: "user", prompt: "Write" }, ctx);
		await pi.emit("message_end", { message: user("Write a file") }, ctx);
		await pi.emit("message_end", { message: assistant("") }, ctx);
		assert.equal(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), undefined);
		await pi.emit("tool_execution_end", { toolCallId: "c1", toolName: "write", isError: false, durationMs: 5 }, ctx);
		await pi.emit("tool_call", { toolCallId: "c2", toolName: "bash", input: {} }, ctx);
		await pi.emit("tool_execution_end", { toolCallId: "c2", toolName: "bash", isError: true, durationMs: 9 }, ctx);
		await pi.emit("tool_execution_end", { toolCallId: "c3", toolName: "nope", isError: true }, ctx);
		await pi.emit("agent_end", { messages: [user("Write a file"), assistant("Wrote it.")] }, ctx);
		await pi.emit("agent_settled", { aborted: false }, ctx);
		await pi.emit("session_shutdown", { reason: "quit" }, ctx);

		const evs = stub.events();
		assert.deepEqual(
			evs.map((e) => [e.event, e.call ?? e.outcome ?? ""]),
			[
				["session.start", ""],
				["prompt", ""],
				["tool.start", "c1"],
				["tool.end", "c1"],
				["tool.start", "c2"],
				["tool.end", "c2"],
				["tool.end", "c3"],
				["turn.end", ""],
				["session.end", ""],
			],
		);
		for (const e of evs) {
			assert.equal(e.v, 1);
			assert.equal(e.agent, AGENT);
			assert.equal(e.session, ctx.sessionId);
			assert.equal(e.cwd, ctx.cwd);
			assert.equal(e.pid, 4242);
		}
		const [start, prompt, , end1, , end2, end3, turnEnd, sessionEnd] = evs;
		assert.equal(start.source, "startup");
		assert.equal(start.transcript, join(ctx.cwd, "session.jsonl"));
		assert.equal(start.model, "faux/model-a");
		assert.equal(prompt.text, "Write a file");
		assert.equal(typeof prompt.turn, "string");
		for (const e of evs.slice(2, 7)) {
			assert.equal(e.turn, prompt.turn, `${e.event} ${e.call}`);
		}
		assert.equal(end1.outcome, "completed");
		assert.equal(end2.outcome, "failed");
		assert.equal(end3.outcome, "skipped");
		assert.equal(turnEnd.turn, prompt.turn);
		assert.equal(turnEnd.reply, "Wrote it.");
		assert.equal(turnEnd.model, "faux/model-a");
		assert.equal(sessionEnd.reason, "quit");
		assert.deepEqual(ctx.notes, []);
	});

	it("records each user message once, queued ones too", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "startup" }, ctx);
		const first = user("First");
		await pi.emit("message_end", { message: first }, ctx);
		await pi.emit("message_end", { message: first }, ctx);
		// A steering message, delivered inside the run: the turn before
		// ends without a reply.
		await pi.emit("message_end", { message: user("Steer") }, ctx);
		await pi.emit("agent_end", { messages: [first, assistant("Steered."), user("x"), assistant("Done steering.")] }, ctx);
		// A follow-up after the run: the reply ends the turn before.
		await pi.emit("message_end", { message: user("Follow up") }, ctx);
		await pi.emit("agent_end", { messages: [user("Follow up"), assistant("Followed up.")] }, ctx);
		await pi.emit("agent_settled", { aborted: false }, ctx);

		const evs = stub.events().slice(1);
		assert.deepEqual(
			evs.map((e) => [e.event, e.text ?? e.reply ?? ""]),
			[
				["prompt", "First"],
				["prompt", "Steer"],
				["turn.end", "Done steering."],
				["prompt", "Follow up"],
				["turn.end", "Followed up."],
			],
		);
		const turns = evs.map((e) => e.turn);
		assert.notEqual(turns[0], turns[1]);
		assert.equal(turns[2], turns[1]);
		assert.notEqual(turns[3], turns[1]);
		assert.equal(turns[4], turns[3]);
	});

	it("names each tool call with the model whose response made it", async () => {
		// A virtual model: the selection stays "router/auto", each response
		// names the model it was dispatched to.
		const { pi, ctx, stub } = setup();
		ctx.model = { provider: "router", id: "auto" };
		await pi.emit("session_start", { reason: "startup" }, ctx);
		await pi.emit("message_end", { message: user("Go") }, ctx);
		await pi.emit("message_end", { message: assistant("", "big", ["c1"]) }, ctx);
		await pi.emit("tool_call", { toolCallId: "c1", toolName: "code", input: {} }, ctx);
		await pi.emit("tool_call", { toolCallId: "c1/1", toolName: "write", input: {}, parentToolCallId: "c1" }, ctx);
		await pi.emit("tool_execution_end", { toolCallId: "c1/1", toolName: "write", isError: false, durationMs: 1, parentToolCallId: "c1" }, ctx);
		await pi.emit("tool_execution_end", { toolCallId: "c1", toolName: "code", isError: false, durationMs: 2 }, ctx);
		await pi.emit("message_end", { message: assistant("", "small", ["c2"]) }, ctx);
		// c2 never reaches tool_call (bad arguments, say): its end still names its model.
		await pi.emit("tool_execution_end", { toolCallId: "c2", toolName: "write", isError: true }, ctx);
		await pi.emit("tool_call", { toolCallId: "c3", toolName: "write", input: {} }, ctx);
		await pi.emit("tool_execution_end", { toolCallId: "c3", toolName: "write", isError: false, durationMs: 1 }, ctx);
		await pi.emit("message_end", { message: assistant("Done.", "small") }, ctx);
		await pi.emit("agent_settled", { aborted: false }, ctx);
		assert.deepEqual(
			stub.events().map((e) => [e.event, e.call ?? null, e.model ?? null]),
			[
				["session.start", null, "router/auto"],
				["prompt", null, "router/auto"],
				["tool.start", "c1", "faux/big"],
				["tool.start", "c1/1", "faux/big"],
				["tool.end", "c1/1", "faux/big"],
				["tool.end", "c1", "faux/big"],
				["tool.end", "c2", "faux/small"],
				["tool.start", "c3", "router/auto"],
				["tool.end", "c3", "router/auto"],
				["turn.end", null, "faux/small"],
			],
		);
	});

	it("ends a turn with its reply when a follow-up comes in the same run", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "startup" }, ctx);
		await pi.emit("message_end", { message: user("Slow") }, ctx);
		await pi.emit("message_end", { message: assistant("Working on it") }, ctx);
		await pi.emit("message_end", { message: assistant("Slow done.") }, ctx);
		await pi.emit("message_end", { message: user("And then this") }, ctx);
		await pi.emit("message_end", { message: assistant("") }, ctx);
		await pi.emit("agent_settled", { aborted: false }, ctx);
		const evs = stub.events().slice(1);
		assert.deepEqual(
			evs.map((e) => [e.event, e.text ?? e.reply ?? null]),
			[
				["prompt", "Slow"],
				["turn.end", "Slow done."],
				["prompt", "And then this"],
				["turn.end", null],
			],
		);
		assert.equal(evs[1].turn, evs[0].turn);
		assert.equal(evs[3].turn, evs[2].turn);
	});

	it("sends the earlier turn's end and the new prompt before an overlapping tool call", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "startup" }, ctx);
		await pi.emit("message_end", { message: user("Slow") }, ctx);
		await pi.emit("message_end", { message: assistant("Slow done.") }, ctx);
		// A tool call overlapping the follow-up's handler names the new turn.
		const follow = pi.emit("message_end", { message: user("And then this") }, ctx);
		const call = pi.emit("tool_call", { toolCallId: "c1", toolName: "write" }, ctx);
		await Promise.all([follow, call]);
		const evs = stub.events().slice(1);
		assert.deepEqual(
			evs.map((e) => e.event),
			["prompt", "turn.end", "prompt", "tool.start"],
		);
		assert.equal(evs[1].turn, evs[0].turn);
		assert.equal(evs[1].reply, "Slow done.");
		assert.equal(evs[2].text, "And then this");
		assert.equal(evs[3].turn, evs[2].turn);
		assert.notEqual(evs[2].turn, evs[0].turn);
	});

	it("ends an aborted turn as stopped", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "startup" }, ctx);
		await pi.emit("message_end", { message: user("Long") }, ctx);
		await pi.emit("agent_end", { messages: [user("Long"), assistant("Partial")] }, ctx);
		await pi.emit("agent_settled", { aborted: true }, ctx);
		const last = stub.events().at(-1)!;
		assert.equal(last.event, "turn.aborted");
		assert.equal(last.stopped, true);
		assert.equal(last.turn, stub.events()[1].turn);
		assert.equal(last.reply, undefined);
	});

	it("names the model selected", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "resume" }, ctx);
		await pi.emit("model_select", { model: { provider: "other", id: "model-b" }, source: "set" }, ctx);
		await pi.emit("message_end", { message: user("Go") }, ctx);
		await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx);
		await pi.emit("agent_end", { messages: [user("Go"), assistant("Gone.", "model-c")] }, ctx);
		await pi.emit("agent_settled", { aborted: false }, ctx);
		const evs = stub.events();
		assert.equal(evs[0].source, "resume");
		assert.equal(evs[2].model, "other/model-b");
		// The reply names the model that wrote it.
		assert.equal(evs[3].model, "faux/model-c");
	});

	it("passes nested calls' parents", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("tool_call", { toolCallId: "c1/1", parentToolCallId: "c1", toolName: "read", input: {} }, ctx);
		assert.equal(stub.events()[0].parent_call, "c1");
		assert.equal(stub.events()[0].call, "c1/1");
	});
});

describe("scopes", () => {
	it("names the files write and edit write, on start and end", async () => {
		const { pi, ctx, stub } = setup();
		await pi.emit("session_start", { reason: "startup" }, ctx);
		await pi.emit("before_agent_start", { messageType: "user", prompt: "Write" }, ctx);
		await pi.emit("message_end", { message: user("Write") }, ctx);
		await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: { path: "a/b.txt" } }, ctx);
		await pi.emit("tool_execution_end", { toolCallId: "c1", toolName: "write", isError: false, durationMs: 5 }, ctx);
		await pi.emit("tool_call", { toolCallId: "c2", toolName: "read", input: { path: "x" } }, ctx);
		await pi.emit("tool_call", { toolCallId: "c3", toolName: "bash", input: { command: "ls" } }, ctx);
		const tools = stub.events().filter((e) => e.call);
		assert.deepEqual(tools[0].paths, [join(ctx.cwd, "a/b.txt")]);
		assert.equal(tools[0].scoped, true);
		assert.deepEqual(tools[1].paths, [join(ctx.cwd, "a/b.txt")]);
		assert.equal(tools[1].scoped, true);
		assert.equal(tools[2].paths, undefined);
		assert.equal(tools[2].scoped, true);
		assert.equal(tools[3].paths, undefined);
		assert.equal(tools[3].scoped, undefined);
	});

	it("resolves paths", () => {
		assert.deepEqual(scopeOf("edit", { path: "/abs/f" }, "/w"), { paths: ["/abs/f"], scoped: true });
		assert.deepEqual(scopeOf("edit", { path: "~/f" }, "/w"), { paths: [join(homedir(), "f")], scoped: true });
		assert.deepEqual(scopeOf("write", {}, "/w"), {});
		assert.deepEqual(scopeOf("ls", undefined, "/w"), { scoped: true });
	});
});

describe("results", () => {
	it("blocks a tool only when told to deny it", async () => {
		const { pi, ctx } = setup({ STUB_RESULTS: JSON.stringify({ "tool.start": { deny: "revoked" } }) });
		assert.deepEqual(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), {
			block: true,
			reason: "revoked",
		});
	});

	it("gives session.start's context to the next run, once", async () => {
		const { pi, ctx } = setup({
			STUB_RESULTS: JSON.stringify({ "session.start": { context: "The thread was reverted.", warning: "Reverted." } }),
		});
		await pi.emit("session_start", { reason: "startup" }, ctx);
		assert.deepEqual(ctx.notes, ["Reverted."]);
		const r = await pi.emit("before_agent_start", { messageType: "user", prompt: "Hi" }, ctx);
		assert.deepEqual(r, { message: { customType: "pair-tree", content: "The thread was reverted.", display: false } });
		assert.equal(await pi.emit("before_agent_start", { messageType: "user", prompt: "Hi" }, ctx), undefined);
	});

	it("shows pair-tree's warnings", async () => {
		const { pi, ctx } = setup({ STUB_STDERR: "pair-tree: warning: sync failed" });
		await pi.emit("message_end", { message: user("Go") }, ctx);
		assert.deepEqual(ctx.notes, ["pair-tree: warning: sync failed"]);
	});
});

describe("failures never block", () => {
	for (const mode of ["fail", "garbage"]) {
		it(`a pair-tree that ${mode === "fail" ? "fails" : "prints garbage"}`, async () => {
			const { pi, ctx } = setup({ STUB_MODE: mode });
			assert.equal(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), undefined);
			assert.equal(await pi.emit("tool_call", { toolCallId: "c2", toolName: "write", input: {} }, ctx), undefined);
			assert.equal(ctx.notes.filter((n) => n.startsWith("Pairtree: ")).length, 1, ctx.notes.join("\n"));
		});
	}

	it("a result from a pair-tree that failed isn't acted on", async () => {
		const { pi, ctx } = setup({ STUB_RESULTS: JSON.stringify({ "tool.start": { deny: "no" } }), STUB_EXIT: "1" });
		assert.equal(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), undefined);
		assert.match(ctx.notes[0], /exited 1/);
	});

	it("a pair-tree that hangs is killed at the timeout", async () => {
		const { pi, ctx, stub } = setup({ STUB_MODE: "hang" }, { timeoutMs: 300 });
		const t0 = Date.now();
		assert.equal(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), undefined);
		assert.ok(Date.now() - t0 < 5000);
		assert.match(ctx.notes[0], /took longer than/);
		const pid = Number(readFileSync(stub.pids, "utf8").trim());
		for (let i = 0; i < 50 && alive(pid); i++) {
			await new Promise((r) => setTimeout(r, 20));
		}
		assert.equal(alive(pid), false);
	});

	it("session.end is left running past its wait when pi quits", async () => {
		const { pi, ctx, stub } = setup({ STUB_MODE: "hang" }, { endTimeoutMs: 200 });
		const t0 = Date.now();
		await pi.emit("session_shutdown", { reason: "quit" }, ctx);
		assert.ok(Date.now() - t0 < 5000);
		const pid = Number(readFileSync(stub.pids, "utf8").trim());
		assert.equal(alive(pid), true);
	});

	for (const reason of ["new", "resume", "fork", "reload"]) {
		it(`session.end finishes before the next session (${reason})`, async () => {
			const { pi, ctx, stub } = setup({ STUB_DELAY_MS: "600" }, { endTimeoutMs: 100, timeoutMs: 5000 });
			await pi.emit("session_shutdown", { reason }, ctx);
			assert.equal(stub.events().at(-1)?.event, "session.end");
			assert.deepEqual(ctx.notes, []);
			await pi.emit("session_start", { reason }, ctx);
			assert.deepEqual(
				stub.events().map((e) => e.event),
				["session.end", "session.start"],
			);
		});
	}

	it("no pair-tree binary", async () => {
		const { pi, ctx } = setup({ PAIRTREE_BIN: "", PATH: "", HOME: "/nonexistent", GOBIN: "", GOPATH: "" });
		assert.equal(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), undefined);
		await pi.emit("session_start", { reason: "startup" }, ctx);
		assert.equal(ctx.notes.length, 1);
		assert.match(ctx.notes[0], /binary wasn't found/);
		// The person's commands run as pi runs them.
		assert.equal(await pi.emit("user_bash", { command: "ls", excludeFromContext: false, cwd: ctx.cwd }, ctx), undefined);
	});

	it("a handler that throws", async () => {
		const { pi, ctx } = setup();
		ctx.sessionManager.getSessionId = () => {
			throw new Error("no session");
		};
		assert.equal(await pi.emit("tool_call", { toolCallId: "c1", toolName: "write", input: {} }, ctx), undefined);
		assert.deepEqual(ctx.notes, ["Pairtree: no session"]);
	});
});

describe("the person's commands", () => {
	function localBash(exitCode: number) {
		const runs: string[] = [];
		const shellPaths: (string | undefined)[] = [];
		return {
			runs,
			shellPaths,
			ops: (shellPath: string | undefined) => {
				shellPaths.push(shellPath);
				return {
					exec: async (command: string) => {
						runs.push(command);
						return { exitCode };
					},
				};
			},
		};
	}

	it("use pi's shellPath setting", async () => {
		for (const [setting, want] of [
			[undefined, undefined],
			["/bin/zsh", "/bin/zsh"],
			["~/bin/fish", join(homedir(), "bin/fish")],
			["file:///bin/bash", "/bin/bash"],
		] as const) {
			const lb = localBash(0);
			const { pi, ctx } = setup({}, { localBash: lb.ops });
			pi.settings = setting === undefined ? {} : { shellPath: setting };
			const r = await pi.emit("user_bash", { command: "make", excludeFromContext: false, cwd: ctx.cwd }, ctx);
			await r.operations.exec("make", ctx.cwd, { onData: () => {} });
			assert.deepEqual(lb.shellPaths, [want]);
		}
	});

	for (const [code, outcome] of [
		[0, "completed"],
		[2, "failed"],
	] as const) {
		it(`run as a human tool (exit ${code})`, async () => {
			const lb = localBash(code);
			const { pi, ctx, stub } = setup({}, { localBash: lb.ops });
			const r = await pi.emit("user_bash", { command: "make", excludeFromContext: false, cwd: ctx.cwd }, ctx);
			assert.equal(stub.events().length, 0);
			const out: Buffer[] = [];
			const res = await r.operations.exec("make", ctx.cwd, { onData: (d: Buffer) => out.push(d) });
			assert.deepEqual(res, { exitCode: code });
			assert.deepEqual(lb.runs, ["make"]);
			const evs = stub.events();
			assert.deepEqual(
				evs.map((e) => [e.event, e.actor, e.tool, e.outcome]),
				[
					["tool.start", "human", "user_bash", undefined],
					["tool.end", "human", "user_bash", outcome],
				],
			);
			assert.equal(evs[0].call, evs[1].call);
			assert.equal(evs[0].model, undefined);
		});
	}

	it("denied", async () => {
		const lb = localBash(0);
		const { pi, ctx } = setup({ STUB_RESULTS: JSON.stringify({ "tool.start": { deny: "reverting" } }) }, { localBash: lb.ops });
		const r = await pi.emit("user_bash", { command: "make", excludeFromContext: false, cwd: ctx.cwd }, ctx);
		const out: Buffer[] = [];
		assert.deepEqual(await r.operations.exec("make", ctx.cwd, { onData: (d: Buffer) => out.push(d) }), { exitCode: 1 });
		assert.deepEqual(lb.runs, []);
		assert.match(Buffer.concat(out).toString(), /reverting/);
	});

	it("denied with the hook core's reason, prefixed once", async () => {
		const lb = localBash(0);
		const deny = "Pairtree: thread thread_a is being reverted";
		const { pi, ctx } = setup({ STUB_RESULTS: JSON.stringify({ "tool.start": { deny } }) }, { localBash: lb.ops });
		const r = await pi.emit("user_bash", { command: "make", excludeFromContext: false, cwd: ctx.cwd }, ctx);
		const out: Buffer[] = [];
		assert.deepEqual(await r.operations.exec("make", ctx.cwd, { onData: (d: Buffer) => out.push(d) }), { exitCode: 1 });
		assert.equal(Buffer.concat(out).toString(), `${deny}\n`);
	});

	it("still run when pair-tree hangs", async () => {
		const lb = localBash(0);
		const { pi, ctx } = setup({ STUB_MODE: "hang" }, { localBash: lb.ops, timeoutMs: 200 });
		const r = await pi.emit("user_bash", { command: "make", excludeFromContext: false, cwd: ctx.cwd }, ctx);
		assert.deepEqual(await r.operations.exec("make", ctx.cwd, { onData: () => {} }), { exitCode: 0 });
		assert.deepEqual(lb.runs, ["make"]);
	});
});

const live = (id: string, pid = 4242) =>
	JSON.stringify([
		{ id: "other", agent: "codex", thread: "thread_b", state: "live", lease: { pid: 4242 } },
		{ id, agent: "pi", thread: "thread_a", state: "live", lease: { pid } },
	]);

describe("/tree", () => {
	it("goes ahead once confirmed, and is recorded", async () => {
		const s = setup({ STUB_SESSIONS: live(makeCtx("/").sessionId) });
		s.ctx.entries.e1 = { type: "message", id: "e1", message: user("Try the first way") };
		s.ctx.confirmAnswer = false;
		assert.deepEqual(await s.pi.emit("session_before_tree", { preparation: { targetId: "e1" } }, s.ctx), {
			cancel: true,
		});
		assert.match(s.ctx.confirms[0], /thread_a/);
		assert.match(s.ctx.confirms[0], /not in the files/);
		s.ctx.confirmAnswer = true;
		assert.equal(await s.pi.emit("session_before_tree", { preparation: { targetId: "e1" } }, s.ctx), undefined);
		await s.pi.emit("session_tree", { newLeafId: "e1", oldLeafId: "e9" }, s.ctx);
		const note = s.stub.events().at(-1)!;
		assert.equal(note.event, "notification");
		assert.match(String(note.text), /went back in the conversation \(\/tree\) to the prompt "Try the first way" \(entry e1\)/);
		assert.match(String(note.text), /files were not rewound/);
	});

	it("isn't asked about when the session isn't recorded", async () => {
		const id = makeCtx("/").sessionId;
		for (const sessions of [
			JSON.stringify([{ id: "x", agent: "pi", thread: "t", state: "live", lease: { pid: 4242 } }]),
			// Another pi process opened this session and took its lease.
			live(id, 4343),
		]) {
			const { pi, ctx } = setup({ STUB_SESSIONS: sessions });
			assert.equal(await pi.emit("session_before_tree", { preparation: { targetId: "e1" } }, ctx), undefined);
			assert.deepEqual(ctx.confirms, []);
		}
	});

	it("is cancelled without a UI to confirm it", async () => {
		const s = setup({ STUB_SESSIONS: live(makeCtx("/").sessionId) });
		s.ctx.hasUI = false;
		assert.deepEqual(await s.pi.emit("session_before_tree", { preparation: { targetId: "e1" } }, s.ctx), {
			cancel: true,
		});
	});
});

describe("/fork and /clone", () => {
	it("are cancelled while the session is recorded", async () => {
		const s = setup({ STUB_SESSIONS: live(makeCtx("/").sessionId) });
		assert.deepEqual(await s.pi.emit("session_before_fork", { entryId: "e1", position: "before" }, s.ctx), {
			cancel: true,
		});
		assert.match(s.ctx.notes[0], /pair-tree thread fork thread_a --at EVENT/);
	});

	it("go ahead otherwise", async () => {
		for (const env of [
			{ STUB_SESSIONS: "[]" },
			{ STUB_SESSIONS: live(makeCtx("/").sessionId, 4343) },
			{ STUB_MODE: "fail" },
			{ STUB_MODE: "garbage" },
		]) {
			const s = setup(env);
			assert.equal(await s.pi.emit("session_before_fork", { entryId: "e1", position: "at" }, s.ctx), undefined);
		}
	});
});

describe("helpers", () => {
	it("sessionKey", () => {
		assert.equal(sessionKey("0b5e6c1a-1111"), "0b5e6c1a-1111");
		const k = sessionKey("has space");
		assert.match(k, /^pi-[0-9a-f]{40}$/);
		assert.equal(sessionKey("has space"), k);
		assert.match(sessionKey("a".repeat(129)), /^pi-/);
	});

	it("textOf", () => {
		assert.equal(textOf("plain"), "plain");
		assert.equal(
			textOf([
				{ type: "text", text: "Look" },
				{ type: "image", data: "", mimeType: "image/png" },
			]),
			"Look\n[1 image]",
		);
	});

	it("lastReply", () => {
		assert.equal(lastReply([user("a"), assistant("b"), user("c")]), undefined);
		assert.deepEqual(lastReply([user("a"), assistant("b"), assistant("")]), { text: "b", model: "faux/model-a" });
	});

	it("describeEntry", () => {
		assert.equal(describeEntry(undefined, null), "the start of the conversation");
		assert.equal(
			describeEntry({ type: "message", message: assistant("Done.") } as any, "e2"),
			'the reply "Done." (entry e2)',
		);
		assert.equal(describeEntry({ type: "label" } as any, "e3"), "entry e3");
	});

	it("findBinary", () => {
		const s = makeStub();
		assert.equal(findBinary({ PATH: s.dir }), join(s.dir, "pair-tree"));
		assert.equal(findBinary({ PATH: "", GOBIN: s.dir }), join(s.dir, "pair-tree"));
		assert.equal(findBinary({ PATH: "", HOME: "/nonexistent" }), undefined);
		assert.equal(findBinary({ PAIRTREE_BIN: "/x/pair-tree" }), "/x/pair-tree");
		// An empty HOME is the account's home folder, not a relative path.
		const prev = process.cwd();
		const cwd = makeStub().dir;
		mkdirSync(join(cwd, "go", "bin"), { recursive: true });
		copyFileSync(s.bin, join(cwd, "go", "bin", "pair-tree"));
		process.chdir(cwd);
		try {
			const got = findBinary({ PATH: "", GOBIN: "", GOPATH: "", HOME: "" });
			assert.ok(got === undefined || got.startsWith(homedir()), `found ${got}`);
		} finally {
			process.chdir(prev);
		}
	});
});
