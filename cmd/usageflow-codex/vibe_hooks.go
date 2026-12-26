package main

// Vibe Terminal follows agent sessions through Codex hooks. Its own `codex`
// wrapper leaves app-server and --remote alone, so when this process runs inside
// it the bridge registers the terminal's hook on the app-server it starts. The
// hook is never trusted here: the user approves it in Codex's own prompt.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The hook's definition must match the terminal's own, so that one approval
// covers both: Codex trusts a hook by its position and the hash of its definition.
var vibeEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Stop", "Interrupt", "SubagentStart", "SubagentStop", "SessionEnd"}

// vibeHookCommand is empty unless the terminal asked for its hook.
func vibeHookCommand() string {
	path := os.Getenv("VIBE_HOOK_BINARY")
	if os.Getenv("VIBE_SOCKET") == "" || !filepath.IsAbs(path) || filepath.Base(path) != "vibe-hook" {
		return ""
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return ""
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "' codex"
}

func vibeGroup(command string) string {
	quoted, _ := json.Marshal(command)
	return `{hooks=[{type="command",command=` + string(quoted) + `,timeout=2}]}`
}

// mergeVibeHooks puts the terminal's hook beside whatever args already register.
// A repeated -c key would replace the earlier value, so existing lists are
// extended in place. The terminal's group goes first: that is the position it
// has when the terminal starts Codex itself.
func mergeVibeHooks(args []string, command string, events []string) []string {
	if len(events) == 0 {
		return args
	}
	out := slices.Clone(args)
	if !slices.Contains(out, "hooks") {
		out = append(out, "--enable", "hooks")
	}
	for _, event := range events {
		prefix := "hooks." + event + "=["
		if i := slices.IndexFunc(out, func(a string) bool { return strings.HasPrefix(a, prefix) }); i >= 0 {
			out[i] = prefix + vibeGroup(command) + "," + strings.TrimPrefix(out[i], prefix)
		} else {
			out = append(out, "-c", prefix+vibeGroup(command)+"]")
		}
	}
	return out
}

var unknownHookEvent = regexp.MustCompile("unknown configuration field `hooks\\.([A-Za-z]+)`")

// acceptedVibeEvents asks the installed Codex which events it knows, because
// app-server does not start at all when given one it does not.
func acceptedVibeEvents(ctx context.Context, binary, command string) []string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	events := slices.Clone(vibeEvents)
	for len(events) > 0 {
		args := append([]string{"app-server"}, mergeVibeHooks(nil, command, events)...)
		cmd := exec.CommandContext(ctx, binary, append(args, "--listen", "stdio://")...)
		cmd.Env = childEnv()
		cmd.Stdout = io.Discard
		var stderr strings.Builder
		cmd.Stderr = &stderr
		// With stdin closed an app-server that accepted its arguments exits at once.
		if cmd.Run() == nil {
			return events
		}
		match := unknownHookEvent.FindStringSubmatch(stderr.String())
		if match == nil || !slices.Contains(events, match[1]) {
			return nil
		}
		events = slices.DeleteFunc(events, func(e string) bool { return e == match[1] })
	}
	return nil
}

// addVibeHooks returns args unchanged outside Vibe Terminal.
func addVibeHooks(ctx context.Context, binary string, args []string) []string {
	command := vibeHookCommand()
	if command == "" {
		return args
	}
	return mergeVibeHooks(args, command, acceptedVibeEvents(ctx, binary, command))
}
