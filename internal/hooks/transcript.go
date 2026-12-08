package hooks

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

// transcriptLine is the part of a line of a Claude Code transcript
// (JSON Lines) that LastAssistantText reads.
type transcriptLine struct {
	Type      string `json:"type"`
	IsMeta    bool   `json:"isMeta"`
	Sidechain bool   `json:"isSidechain"`
	Message   *struct {
		ID      string          `json:"id"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// texts returns the text of a message's content: a string, or the text
// blocks of a list of blocks.
func texts(raw json.RawMessage) []string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			out = append(out, b.Text)
		}
	}
	return out
}

// LastAssistantText returns the text of the last assistant message with
// text in a Claude Code transcript file, after the last prompt: the text
// blocks of the assistant lines that share that message's ID, joined by
// blank lines. A prompt is a user line with text (a tool's result isn't
// one): an answer from before it belongs to an earlier turn, so a turn
// whose reply isn't written yet gets "". Lines it can't read, and the
// lines of subagents, are skipped.
func LastAssistantText(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var cur []string
	curID := ""
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var tl transcriptLine
			switch {
			case json.Unmarshal(line, &tl) != nil || tl.Message == nil || tl.Sidechain:
			case tl.Type == "user" && !tl.IsMeta && len(texts(tl.Message.Content)) > 0:
				cur, curID = nil, ""
			case tl.Type == "assistant":
				if t := texts(tl.Message.Content); len(t) > 0 {
					if tl.Message.ID == "" || tl.Message.ID != curID {
						cur = nil
					}
					curID = tl.Message.ID
					cur = append(cur, t...)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return strings.Join(cur, "\n\n"), nil
}
