package intent

import (
	"encoding/json"
	"net/http"
)

// MainThread returns the session of a request that is part of the conversation
// with the person, so that its answer can end a turn. Subagents, titles,
// compaction and other side calls are not.
func (s *Sender) MainThread(h http.Header, body []byte, codex bool) (string, bool) {
	if s == nil {
		return "", false
	}
	if codex {
		session := codexSession(h)
		if !s.Waiting(session) || h.Get("X-Openai-Subagent") != "" {
			return "", false
		}
		var m struct {
			Session  string `json:"session_id"`
			Thread   string `json:"thread_id"`
			Kind     string `json:"request_kind"`
			Source   string `json:"thread_source"`
			Subagent string `json:"subagent_kind"`
		}
		if json.Unmarshal([]byte(h.Get("X-Codex-Turn-Metadata")), &m) != nil {
			return "", false
		}
		return session, m.Session == m.Thread && m.Kind == "turn" && m.Source == "user" && m.Subagent == ""
	}
	if !s.Waiting(h.Get("X-Claude-Code-Session-Id")) {
		return "", false
	}
	return claudeMain(h, body)
}

// claudeMain returns the session of a Claude Code request that is part of the
// conversation with the person.
func claudeMain(h http.Header, body []byte) (string, bool) {
	session := h.Get("X-Claude-Code-Session-Id")
	if !sessionPattern.MatchString(session) || h.Get("X-Claude-Code-Agent-Id") != "" || h.Get("X-Claude-Code-Compaction") != "" {
		return "", false
	}
	for _, name := range []string{"X-Claude-Code-Request-Class", "X-Claude-1p-Request-Class"} {
		if v := h.Get(name); v != "" && v != "main" {
			return "", false
		}
	}
	var req struct {
		Tools        []json.RawMessage `json:"tools"`
		OutputConfig struct {
			Format json.RawMessage `json:"format"`
		} `json:"output_config"`
	}
	return session, json.Unmarshal(body, &req) == nil && len(req.Tools) > 0 && len(req.OutputConfig.Format) == 0
}
