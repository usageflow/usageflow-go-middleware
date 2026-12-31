// Package intent sends the first prompt of a session to UsageFlow for
// classification, when the account and the developer turned that on. firstprompt.go isolates the first human-authored prompt of a Claude Code
// or Codex session from a provider request. It is an allowlist: anything not
// seen on the wire for a person typing into the interactive client is refused.
//
// The returned text is user content. This package never logs or stores it.
// Retries of one request are byte-identical, so callers must deduplicate by
// session id.
package intent

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

const (
	maxBody = 4 << 20
	maxMeta = 16 << 10
)

var sessionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type message struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type part struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Extract returns the session id and the first prompt a person typed, when this
// request is provably the one that carries it. ok is false whenever unsure.
func Extract(h http.Header, body []byte) (sessionID, humanText string, ok bool) {
	if len(body) == 0 || len(body) > maxBody {
		return "", "", false
	}
	switch {
	case h.Get("X-Claude-Code-Session-Id") != "":
		sessionID = h.Get("X-Claude-Code-Session-Id")
		humanText, ok = claude(h, body)
	case h.Get("X-Codex-Turn-Metadata") != "":
		sessionID, humanText, ok = codex(h, body)
	}
	if !ok || !sessionPattern.MatchString(sessionID) || strings.TrimSpace(humanText) == "" {
		return "", "", false
	}
	return sessionID, humanText, true
}

// parts reads a content field that is either a string or a list of blocks.
func parts(raw json.RawMessage) ([]part, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []part{{Type: "text", Text: text}}, true
	}
	var list []part
	if json.Unmarshal(raw, &list) != nil || len(list) == 0 {
		return nil, false
	}
	return list, true
}

func wrapped(s, tag string) bool {
	return strings.HasPrefix(s, "<"+tag+">") && strings.HasSuffix(s, "</"+tag+">")
}

// Text the clients put in a user turn without any wrapper.
var synthetic = []string{
	"[Request interrupted",
	"This session is being continued",
	"CRITICAL: Respond with TEXT ONLY",
	"Caveat:",
	// Codex /init is sent exactly like a typed prompt.
	"Generate a file named AGENTS.md that serves as a contributor guide",
}

func typed(s string) bool {
	if s == "" || strings.HasPrefix(s, "<") {
		return false
	}
	for _, prefix := range synthetic {
		if strings.HasPrefix(s, prefix) {
			return false
		}
	}
	return true
}

// A pasted screenshot arrives as an image block, a "[Image #1]" placeholder in
// the typed text and a line naming the file it came from. Only the words the
// person typed are kept: never the image or its path.
var (
	imageSource = regexp.MustCompile(`^\[Image: source: [^\]\n]+\]$`)
	imageMark   = regexp.MustCompile(` *\[Image #\d+\]`)
)

var clearCommand = regexp.MustCompile(`^<command-name>/clear</command-name>\s*<command-message>clear</command-message>\s*<command-args></command-args>$`)

// claudeContext reports blocks Claude Code adds around a typed prompt. /clear
// is the only command allowed: it starts a new session and carries no text.
func claudeContext(s string) bool {
	return wrapped(s, "system-reminder") || wrapped(s, "local-command-caveat") ||
		s == "<local-command-stdout></local-command-stdout>" || clearCommand.MatchString(s)
}

// fromPerson reports a request of the main thread of the interactive client.
func fromPerson(h http.Header) bool {
	ua := h.Get("User-Agent")
	// "sdk-cli" (claude -p, Agent SDK) is refused: a script may have written the
	// text, and piped stdin is joined into the same block as the argument.
	if h.Get("X-App") != "cli" || !strings.HasPrefix(ua, "claude-cli/") || !strings.Contains(ua, "(external, cli)") {
		return false
	}
	for _, name := range []string{"X-Claude-Code-Agent-Id", "X-Claude-Code-Parent-Agent-Id", "X-Claude-Code-Agent-Type",
		"X-Claude-Code-Compaction", "X-Claude-Code-Context-Compacted"} {
		if h.Get(name) != "" {
			return false
		}
	}
	// Sent only with CLAUDE_CODE_GATEWAY_HINT_HEADERS; binding when present.
	for _, name := range []string{"X-Claude-Code-Request-Class", "X-Claude-1p-Request-Class"} {
		if v := h.Get(name); v != "" && v != "main" {
			return false
		}
	}
	return true
}

type request struct {
	Messages     []message         `json:"messages"`
	Tools        []json.RawMessage `json:"tools"`
	OutputConfig struct {
		Format json.RawMessage `json:"format"`
	} `json:"output_config"`
}

func claude(h http.Header, body []byte) (string, bool) {
	if !fromPerson(h) {
		return "", false
	}
	var req request
	// Title and other side calls have no tools or ask for structured output.
	if json.Unmarshal(body, &req) != nil || len(req.Tools) == 0 || len(req.OutputConfig.Format) != 0 {
		return "", false
	}
	found, count, last := "", 0, false
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			continue
		case "user":
		default: // any history means this is not the first turn
			return "", false
		}
		list, ok := parts(m.Content)
		if !ok {
			return "", false
		}
		image := false
		for _, p := range list {
			// Seen only after the typed text; any other order is refused.
			if p.Type == "image" && last {
				image = true
				continue
			}
			if p.Type != "text" {
				return "", false
			}
			s := strings.TrimSpace(p.Text)
			if image && imageSource.MatchString(s) {
				continue
			}
			last = false
			if claudeContext(s) {
				continue
			}
			if !typed(s) {
				return "", false
			}
			found, count, last = s, count+1, true
		}
	}
	return strings.TrimSpace(imageMark.ReplaceAllString(found, "")), count == 1 && last
}

// codexContext reports blocks Codex adds as user turns of their own.
func codexContext(s string) bool {
	return (strings.HasPrefix(s, "# AGENTS.md instructions") && strings.HasSuffix(s, "</INSTRUCTIONS>")) ||
		wrapped(s, "environment_context") || wrapped(s, "user_shell_command")
}

func codex(h http.Header, body []byte) (string, string, bool) {
	refuse := func() (string, string, bool) { return "", "", false }
	raw := h.Get("X-Codex-Turn-Metadata")
	// Only the interactive TUI was verified; codex exec is scripted input.
	if len(raw) > maxMeta || h.Get("Originator") != "codex-tui" ||
		h.Get("X-Openai-Subagent") != "" || h.Get("X-Codex-Parent-Thread-Id") != "" {
		return refuse()
	}
	var m struct {
		Session  string `json:"session_id"`
		Thread   string `json:"thread_id"`
		Parent   string `json:"parent_thread_id"`
		Subagent string `json:"subagent_kind"`
		Kind     string `json:"request_kind"`
		Source   string `json:"thread_source"`
		Trigger  string `json:"turn_trigger"`
		History  string `json:"history_initialization"`
		Window   *int   `json:"window_number"`
	}
	if json.Unmarshal([]byte(raw), &m) != nil || m.Session != m.Thread || m.Parent != "" || m.Subagent != "" ||
		m.Kind != "turn" || m.Source != "user" || m.Trigger != "user" || m.History != "new" ||
		m.Window == nil || *m.Window != 0 {
		return refuse()
	}
	if v := h.Get("Session-Id"); v != "" && v != m.Session {
		return refuse()
	}
	var req struct {
		Input    []message `json:"input"`
		Previous string    `json:"previous_response_id"`
		Text     struct {
			Format json.RawMessage `json:"format"`
		} `json:"text"`
	}
	if json.Unmarshal(body, &req) != nil || req.Previous != "" || len(req.Text.Format) != 0 {
		return refuse()
	}
	found, count, last := "", 0, false
	for _, item := range req.Input {
		last = false
		if item.Type == "additional_tools" || item.Role == "developer" {
			continue
		}
		if item.Type != "message" || item.Role != "user" {
			return refuse()
		}
		var list []part
		if json.Unmarshal(item.Content, &list) != nil || len(list) == 0 {
			return refuse()
		}
		context := true
		for _, p := range list {
			if p.Type != "input_text" {
				return refuse()
			}
			context = context && codexContext(strings.TrimSpace(p.Text))
		}
		if context {
			continue
		}
		s := strings.TrimSpace(list[0].Text)
		if len(list) != 1 || !typed(s) {
			return refuse()
		}
		found, count, last = s, count+1, true
	}
	return m.Session, found, count == 1 && last
}
