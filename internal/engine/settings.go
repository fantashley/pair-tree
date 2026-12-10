package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// SettingsFile is a project's Pairtree settings, relative to its top
// folder. It is a project file, recorded and committed like any other.
const SettingsFile = ".pairtree/settings.json"

// Settings are a project's .pairtree/settings.json. Unknown keys are
// ignored.
type Settings struct {
	// Adopt makes the agent integrations adopt a plain project folder
	// as a checkout when a session starts there (see docs/DESIGN.md,
	// "Checkouts").
	Adopt bool `json:"adopt,omitempty"`
	// ToolWindowLimit is the longest an agent's tool can run, as a Go
	// duration ("10m", "1h30m"); a tool window open longer is
	// abandoned. "" means DefaultToolWindowLimit.
	ToolWindowLimit string `json:"tool_window_limit,omitempty"`
	// SharedCheckout is what a session refused because another live
	// session holds the checkout's thread may do: "warn" (or ""), run
	// unrecorded; "deny", have every agent tool denied (see
	// docs/DESIGN.md, "Session leases").
	SharedCheckout string `json:"shared_checkout,omitempty"`
}

// The values of shared_checkout.
const (
	SharedWarn = "warn"
	SharedDeny = "deny"
)

// DenyShared reports whether the settings deny a shared session's
// tools. Any value but "warn", "deny" or "" is an error, and counts as
// "warn".
func (s *Settings) DenyShared() (bool, error) {
	switch s.SharedCheckout {
	case "", SharedWarn:
		return false, nil
	case SharedDeny:
		return true, nil
	}
	return false, fmt.Errorf("%s: shared_checkout %q is neither \"warn\" nor \"deny\"", SettingsFile, s.SharedCheckout)
}

// DefaultToolWindowLimit is how long a tool window may stay open before
// it is abandoned, unless the project's settings say otherwise.
const DefaultToolWindowLimit = 10 * time.Minute

// ReadSettings reads dir's .pairtree/settings.json. A missing file gives
// the zero Settings.
func ReadSettings(dir string) (*Settings, error) {
	var s Settings
	p := filepath.Join(dir, filepath.FromSlash(SettingsFile))
	if err := store.ReadJSON(p, &s); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Settings{}, nil
		}
		return &Settings{}, fmt.Errorf("reading %s: %w", p, err)
	}
	return &s, nil
}

// WindowLimit returns the tool window limit the settings give.
func (s *Settings) WindowLimit() (time.Duration, error) {
	if s.ToolWindowLimit == "" {
		return DefaultToolWindowLimit, nil
	}
	d, err := time.ParseDuration(s.ToolWindowLimit)
	if err != nil || d < time.Second {
		return DefaultToolWindowLimit, fmt.Errorf("%s: tool_window_limit %q is not a duration of a second or more, such as \"10m\"", SettingsFile, s.ToolWindowLimit)
	}
	return d, nil
}
