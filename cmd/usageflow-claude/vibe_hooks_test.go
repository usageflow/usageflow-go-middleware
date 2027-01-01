package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStatusLineKeepsVibeTerminalHooks(t *testing.T) {
	session := filepath.Join(t.TempDir(), "Application Support", "tab")
	shims := filepath.Join(session, "bin")
	if err := os.MkdirAll(shims, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		path := filepath.Join(session, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	parse := func(raw string) map[string]json.RawMessage {
		var s map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("VIBE_SHIM_DIR", shims)
	t.Setenv("VIBE_SOCKET", "s")
	write("claude-settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"x"}]}]},"model":"other"}`)

	args, _ := withStatusLine([]string{"hi"})
	if len(args) != 3 || args[0] != "--settings" || args[2] != "hi" {
		t.Fatalf("args=%q", args)
	}
	got := parse(args[1])
	if len(got) != 2 || got["statusLine"] == nil || string(got["hooks"]) != `{"Stop":[{"hooks":[{"type":"command","command":"x"}]}]}` {
		t.Errorf("want the status line and the hooks only: %s", args[1])
	}

	tickets := write("claude-tickets.json", `{}`)
	args, _ = withStatusLine([]string{"hi"})
	if len(args) != 5 || !slices.Equal(args[:3], []string{"--mcp-config", tickets, "--settings"}) {
		t.Errorf("args=%q", args)
	}

	write("claude-settings.json", `not json`)
	args, _ = withStatusLine(nil)
	if got := parse(args[3]); got["statusLine"] == nil || got["hooks"] != nil {
		t.Errorf("a broken file must not cost the status line: %q", args)
	}

	t.Setenv("VIBE_SOCKET", "")
	if args, _ = withStatusLine(nil); len(args) != 2 || parse(args[1])["hooks"] != nil {
		t.Errorf("outside the terminal: %q", args)
	}
}
