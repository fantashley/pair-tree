package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSettingsEditNotes: edit_notes is "on" or "off" (or true or
// false); a value of any other kind is its own error and leaves the
// file's other settings standing.
func TestSettingsEditNotes(t *testing.T) {
	for raw, want := range map[string]struct {
		on   bool
		fail string
	}{
		`{}`:                      {true, ""},
		`{"edit_notes": "on"}`:    {true, ""},
		`{"edit_notes": true}`:    {true, ""},
		`{"edit_notes": null}`:    {true, ""},
		`{"edit_notes": "off"}`:   {false, ""},
		`{"edit_notes": false}`:   {false, ""},
		`{"edit_notes": "never"}`: {true, `edit_notes "\"never\"" is neither`},
		`{"edit_notes": 7}`:       {true, `edit_notes "7" is neither`},
		`{"edit_notes": {"a": "` + strings.Repeat("x\\n", 50) + `"}}`: {true, `…" is neither`},
	} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".pairtree"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Strict mode beside it must hold whatever edit_notes says.
		raw = strings.Replace(raw, "{", `{"shared_checkout": "deny", "tool_window_limit": "3m",`, 1)
		raw = strings.Replace(raw, ",}", "}", 1)
		if err := os.WriteFile(filepath.Join(dir, SettingsFile), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := ReadSettings(dir)
		if err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		if deny, err := st.DenyShared(); !deny || err != nil {
			t.Errorf("%s: strict mode %v %v", raw, deny, err)
		}
		if d, err := st.WindowLimit(); d.Minutes() != 3 || err != nil {
			t.Errorf("%s: window limit %v %v", raw, d, err)
		}
		on, err := st.NoteEdits()
		if on != want.on || (err == nil) != (want.fail == "") || err != nil && (!strings.Contains(err.Error(), want.fail) || strings.Contains(err.Error(), "\n")) {
			t.Errorf("%s: %v %v, want %v %q", raw, on, err, want.on, want.fail)
		}
	}
}
