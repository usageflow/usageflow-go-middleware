package main

// Claude Code shows the model the developer picked, even when the workflow sends
// the request to another one. The status line says which model really answered.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	statusPath        = "/_usageflow/status"
	nextStatusLineEnv = "USAGEFLOW_CLAUDE_STATUSLINE_NEXT" // the developer's own status line
)

// statusBoard keeps the latest line for each Claude Code session.
type statusBoard struct {
	mu    sync.Mutex
	lines map[string]string
}

func (b *statusBoard) set(a *allocation) {
	if a.Session == "" {
		return
	}
	note := "your model"
	switch {
	case a.Route != "" && a.Reason == "usage rule":
		note = "usage rule, instead of " + modelLabel(a.Model)
	case a.Route != "":
		note = strings.TrimPrefix(a.Reason, "intent ") + ", instead of " + modelLabel(a.Model)
	case a.Refused != "":
		note = modelLabel(a.Refused) + " not available, using your model"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lines == nil || len(b.lines) >= 1000 {
		b.lines = map[string]string{}
	}
	b.lines[a.Session] = "UsageFlow · " + modelLabel(a.served()) + " · " + note
}

func (b *statusBoard) line(session string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if line := b.lines[session]; line != "" {
		return line
	}
	return "UsageFlow · connected"
}

// mainRequest tells the conversation apart from sub-agents, titles and compaction.
func mainRequest(h http.Header, fields []string) bool {
	class := h.Get("X-Claude-Code-Request-Class")
	return h.Get("X-Claude-Code-Agent-Id") == "" && (class == "" || class == "main") && slices.Contains(fields, "tools")
}

// modelLabel turns "claude-haiku-4-5-20251001" into "Haiku 4.5".
func modelLabel(model string) string {
	rest, ok := strings.CutPrefix(model, "claude-")
	if !ok {
		return model
	}
	rest, _, _ = strings.Cut(rest, "[")
	var name string
	var version []string
	for _, part := range strings.Split(rest, "-") {
		switch {
		case part == "" || len(part) == 8: // a release date
		case part[0] >= '0' && part[0] <= '9':
			version = append(version, part)
		default:
			name = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.TrimSpace(name + " " + strings.Join(version, "."))
}

// withStatusLine adds our status line to Claude Code's arguments and returns the
// command of the one the developer already has. Their own --settings wins.
func withStatusLine(args []string) ([]string, string) {
	exe, err := os.Executable()
	if err != nil || slices.ContainsFunc(args, func(a string) bool { return a == "--settings" || strings.HasPrefix(a, "--settings=") }) {
		return args, ""
	}
	values := map[string]any{"statusLine": map[string]any{
		"type": "command", "command": "'" + strings.ReplaceAll(exe, "'", `'\''`) + "' statusline"}}
	if hooks := vibeHooks(); hooks != nil {
		values["hooks"] = hooks
	}
	settings, err := json.Marshal(values)
	if err != nil {
		return args, ""
	}
	added := []string{"--settings", string(settings)}
	if tickets := vibeSessionFile("claude-tickets.json"); tickets != "" {
		// --mcp-config takes several values, so another flag must follow it.
		added = append([]string{"--mcp-config", tickets}, added...)
	}
	return append(added, args...), configuredStatusLine()
}

// configuredStatusLine reads the settings files in Claude Code's order of precedence.
func configuredStatusLine() string {
	user := os.Getenv("CLAUDE_CONFIG_DIR")
	if home, err := os.UserHomeDir(); user == "" && err == nil {
		user = filepath.Join(home, ".claude")
	}
	for _, path := range []string{filepath.Join(".claude", "settings.local.json"), filepath.Join(".claude", "settings.json"), filepath.Join(user, "settings.json")} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var s struct {
			StatusLine struct {
				Command string `json:"command"`
			} `json:"statusLine"`
		}
		if json.Unmarshal(data, &s) == nil && s.StatusLine.Command != "" {
			return s.StatusLine.Command
		}
	}
	return ""
}

// statusLine is what Claude Code runs: the developer's own line, then ours.
func statusLine(in io.Reader, out io.Writer) {
	input, _ := io.ReadAll(io.LimitReader(in, 1<<20))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if next := os.Getenv(nextStatusLineEnv); next != "" {
		cmd := exec.CommandContext(ctx, "sh", "-c", next)
		cmd.Stdin = bytes.NewReader(input)
		cmd.WaitDelay = time.Second
		if theirs, err := cmd.Output(); err == nil && len(theirs) > 0 {
			_, _ = io.WriteString(out, strings.TrimRight(string(theirs), "\n")+"\n")
		}
	}
	var session struct {
		ID string `json:"session_id"`
	}
	_ = json.Unmarshal(input, &session)
	base, err := url.Parse(os.Getenv("ANTHROPIC_BASE_URL"))
	if err != nil {
		return
	}
	if ip := net.ParseIP(base.Hostname()); base.Scheme != "http" || ip == nil || !ip.IsLoopback() {
		return // only our own gateway
	}
	base = base.JoinPath(statusPath)
	base.RawQuery = url.Values{"session": {session.ID}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	line, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_, _ = out.Write(append(line, '\n'))
}
