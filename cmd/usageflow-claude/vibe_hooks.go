package main

// Vibe Terminal follows agent sessions through Claude Code hooks, which its own
// `claude` wrapper adds with --settings. That wrapper steps aside when --settings
// is already there, as it is once we add the status line, so carry over what it
// would have added.

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// vibeSessionFile is a file the terminal generated for this tab, or "" outside it.
func vibeSessionFile(name string) string {
	shims := os.Getenv("VIBE_SHIM_DIR")
	if os.Getenv("VIBE_SOCKET") == "" || !filepath.IsAbs(shims) {
		return ""
	}
	path := filepath.Join(filepath.Dir(filepath.Clean(shims)), name)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

// vibeHooks returns the terminal's hooks and nothing else from its settings.
func vibeHooks() json.RawMessage {
	path := vibeSessionFile("claude-settings.json")
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var s struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if json.Unmarshal(data, &s) != nil || len(s.Hooks) == 0 {
		return nil
	}
	hooks, err := json.Marshal(s.Hooks)
	if err != nil {
		return nil
	}
	return hooks
}
