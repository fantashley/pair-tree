// A pi extension for the live check (test/live.sh): a model provider,
// `faux/faux-1`, that runs offline and answers from a script, so pi runs a
// whole session without credentials or a network.
//
//   "write notes"  writes notes.txt with the write tool, then replies
//                  "notes written"
//   "two files"    writes a.txt and b.txt with two parallel write calls,
//                  then replies "two files written"
//   "slow"         replies "slow done" after a second (time to queue a
//                  follow-up)
//   "sleep"        runs `sleep 30` with the bash tool (time to abort it)
//   anything else  replies "ok"

import { fauxAssistantMessage, fauxProvider, fauxText, fauxToolCall } from "@earendil-works/pi-ai";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

function lastUserText(messages: readonly { role: string; content?: unknown }[]): string {
	for (let i = messages.length - 1; i >= 0; i--) {
		const m = messages[i];
		if (m.role !== "user") {
			continue;
		}
		let text = "";
		if (typeof m.content === "string") {
			text = m.content;
		} else if (Array.isArray(m.content)) {
			text = m.content.map((c: { type?: string; text?: string }) => (c.type === "text" ? c.text : "")).join("");
		}
		// Not the context Pairtree adds to a run.
		if (!text.startsWith("Pairtree:")) {
			return text;
		}
	}
	return "";
}

export default function (pi: ExtensionAPI) {
	const faux = fauxProvider({ models: [{ id: "faux-1", name: "Faux 1" }], tokensPerSecond: 10_000 });
	const step = (context: { messages: readonly { role: string; content?: unknown }[] }) => {
		const prompt = lastUserText(context.messages).toLowerCase();
		const afterTool = context.messages.at(-1)?.role === "toolResult";
		if (prompt.includes("write notes")) {
			return afterTool
				? fauxAssistantMessage("notes written")
				: fauxAssistantMessage(fauxToolCall("write", { path: "notes.txt", content: "written by pi\n" }), {
						stopReason: "toolUse",
					});
		}
		if (prompt.includes("two files")) {
			return afterTool
				? fauxAssistantMessage("two files written")
				: fauxAssistantMessage(
						[
							fauxToolCall("write", { path: "a.txt", content: "a\n" }),
							fauxToolCall("write", { path: "b.txt", content: "b\n" }),
						],
						{ stopReason: "toolUse" },
					);
		}
		if (prompt.includes("slow")) {
			return new Promise<ReturnType<typeof fauxAssistantMessage>>((resolve) =>
				setTimeout(() => resolve(fauxAssistantMessage("slow done")), 1000),
			);
		}
		if (prompt.includes("sleep")) {
			return afterTool
				? fauxAssistantMessage("slept")
				: fauxAssistantMessage(fauxToolCall("bash", { command: "sleep 30" }), { stopReason: "toolUse" });
		}
		return fauxAssistantMessage([fauxText("ok")]);
	};
	faux.setResponses(Array.from({ length: 100 }, () => step));
	pi.registerProvider(faux.provider);
}
