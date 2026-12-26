package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVibeHookCommandNeedsTheWholeContract(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "it's", "vibe-hook")
	plain := filepath.Join(dir, "vibe-hook")
	other := filepath.Join(dir, "other")
	_ = os.MkdirAll(filepath.Dir(good), 0o755)
	_ = os.WriteFile(good, []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644)
	_ = os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755)
	for _, tc := range []struct{ socket, binary, want string }{
		{"s", good, "'" + dir + `/it'\''s/vibe-hook' codex`},
		{"", good, ""},
		{"s", "", ""},
		{"s", "it's/vibe-hook", ""},
		{"s", plain, ""},
		{"s", other, ""},
		{"s", filepath.Join(dir, "missing", "vibe-hook"), ""},
	} {
		t.Setenv("VIBE_SOCKET", tc.socket)
		t.Setenv("VIBE_HOOK_BINARY", tc.binary)
		if got := vibeHookCommand(); got != tc.want {
			t.Errorf("socket=%q binary=%q: %q, want %q", tc.socket, tc.binary, got, tc.want)
		}
	}
}

func TestVibeHooksLeaveArgsAloneOutsideTheTerminal(t *testing.T) {
	t.Setenv("VIBE_SOCKET", "")
	args := []string{"--enable", "hooks", "-c", "hooks.PreToolUse=[{a}]"}
	if got := addVibeHooks(context.Background(), "/does/not/exist", args); !slices.Equal(got, args) {
		t.Fatal(got)
	}
	if got := addVibeHooks(context.Background(), "/does/not/exist", nil); got != nil {
		t.Fatal(got)
	}
}

func TestVibeHooksExtendExistingLists(t *testing.T) {
	args := []string{"--enable", "hooks", "-c", "hooks.PreToolUse=[{a}]"}
	got := mergeVibeHooks(args, "'/x/vibe-hook' codex", []string{"PreToolUse", "Stop"})
	group := `{hooks=[{type="command",command="'/x/vibe-hook' codex",timeout=2}]}`
	want := []string{"--enable", "hooks", "-c", "hooks.PreToolUse=[" + group + ",{a}]", "-c", "hooks.Stop=[" + group + "]"}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if args[3] != "hooks.PreToolUse=[{a}]" {
		t.Fatal("input was modified")
	}
	if strings.Contains(strings.Join(got, " "), "hooks.state") {
		t.Fatal("the terminal's hook must never be trusted here")
	}
}

func TestVibeEventsTheInstalledCodexRejectsAreDropped(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\ncase \"$*\" in *hooks.Interrupt=*) echo 'Error: unknown configuration field `hooks.Interrupt` for -c/--config.' >&2; exit 1;; esac\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got := acceptedVibeEvents(context.Background(), fake, "c")
	if len(got) != len(vibeEvents)-1 || slices.Contains(got, "Interrupt") {
		t.Fatal(got)
	}
}
