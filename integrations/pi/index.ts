// Pairtree for pi: records every pi session in a Pairtree thread. See
// README.md, and docs/DESIGN.md, "Agent integrations".

import { createLocalBashOperations, type ExtensionAPI } from "@earendil-works/pi-coding-agent";

import { pairtree } from "./extension.ts";

export default function (pi: ExtensionAPI) {
	pairtree(pi, { localBash: (shellPath) => createLocalBashOperations({ shellPath }) });
}
