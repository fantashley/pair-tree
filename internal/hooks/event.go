package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/fantashley/pair-tree/internal/engine"
)

// RecordEnv names the file `pair-tree hook AGENT` and `hook event`
// append each payload they read to, one JSON line each, when it is set:
// the way fixtures are recorded from real sessions (see docs/DESIGN.md,
// "Testing integrations").
const RecordEnv = "PAIRTREE_HOOK_RECORD"

// record appends the payload to $PAIRTREE_HOOK_RECORD, if it is set.
func record(data []byte, warn func(string, ...any)) {
	path := os.Getenv(RecordEnv)
	if path == "" {
		return
	}
	var line bytes.Buffer
	if json.Compact(&line, data) != nil {
		// Not JSON: kept as it came, on one line.
		line.Reset()
		line.Write(bytes.ReplaceAll(bytes.TrimSpace(data), []byte("\n"), []byte(" ")))
	}
	line.WriteByte('\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		warn("recording the payload: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(line.Bytes()); err != nil {
		warn("recording the payload: %v", err)
	}
}

// RunEvent handles one contract event (`pair-tree hook event`): it reads
// the event's JSON from stdin, runs the hook core on it, and prints the
// result's JSON on stdout, {} when it has nothing to say. It returns the
// exit code, which is always 0: problems are reported on stderr, and an
// event of another contract version also as the result's warning.
func RunEvent(ctx context.Context, eng *engine.Engine, stdin io.Reader, stdout, stderr io.Writer, opts Options) int {
	warn := func(format string, args ...any) {
		fmt.Fprintf(stderr, "pair-tree: warning: "+format+"\n", args...)
	}
	var res Result
	defer func() {
		if r := recover(); r != nil {
			warn("internal error: %v", r)
		}
		if err := json.NewEncoder(stdout).Encode(res); err != nil {
			warn("writing the result: %v", err)
		}
	}()
	data, err := io.ReadAll(stdin)
	if err != nil {
		warn("reading the event: %v", err)
		return 0
	}
	record(data, warn)
	var ev Event
	if err := json.Unmarshal(data, &ev); err != nil {
		warn("reading the event: %v", err)
		return 0
	}
	if ev.Cwd != "" && !filepath.IsAbs(ev.Cwd) {
		warn("%s: cwd %q is not absolute", ev.Event, ev.Cwd)
		return 0
	}
	if eng == nil {
		return 0
	}
	res, err = Contract.handle(ctx, eng, &ev, opts, stderr)
	if err != nil {
		warn("%s: %v", ev.Event, err)
		if errors.Is(err, errVersion) {
			res.Warning = "Pairtree: " + err.Error()
		}
	}
	return 0
}
