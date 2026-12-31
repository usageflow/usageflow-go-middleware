package intent

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Long sessions carry their whole history.
const maxFollowUpBody = 32 << 20

// localCommand reports the record Claude Code leaves of a command it ran itself,
// such as /compact or /model. A custom command expands instead, and is refused.
func localCommand(s string) bool {
	return strings.HasPrefix(s, "<command-name>") && strings.HasSuffix(s, "</command-args>") ||
		strings.HasPrefix(s, "<local-command-stdout>") && strings.HasSuffix(s, "</local-command-stdout>")
}

// ExtractFollowUp returns a prompt a person typed after their session's first
// one. It reads only what follows the last answer, and ok is false whenever
// unsure: the client's own side calls, such as prompt suggestions, look much
// like a person typing. index is the length of the conversation, to tell
// prompts apart.
func ExtractFollowUp(h http.Header, body []byte) (sessionID, humanText string, index int, ok bool) {
	refuse := func() (string, string, int, bool) { return "", "", 0, false }
	sessionID = h.Get("X-Claude-Code-Session-Id")
	if !sessionPattern.MatchString(sessionID) || len(body) == 0 || len(body) > maxFollowUpBody || !fromPerson(h) {
		return refuse()
	}
	var req request
	if json.Unmarshal(body, &req) != nil || len(req.Tools) == 0 || len(req.OutputConfig.Format) != 0 {
		return refuse()
	}
	start := 0
	for i, m := range req.Messages {
		if m.Role == "assistant" {
			start = i + 1
		}
	}
	found, count, last := "", 0, false
	compacted, interrupted, toolResult := false, false, false
	for _, m := range req.Messages[start:] {
		if m.Role == "system" {
			continue
		}
		if m.Role != "user" {
			return refuse()
		}
		list, ok := parts(m.Content)
		if !ok {
			return refuse()
		}
		image := false
		for _, p := range list {
			switch {
			case p.Type == "tool_result":
				toolResult = true
				continue
			case p.Type == "image" && last:
				image = true
				continue
			case p.Type != "text":
				return refuse()
			}
			s := strings.TrimSpace(p.Text)
			if image && imageSource.MatchString(s) {
				continue
			}
			last = false
			switch {
			case localCommand(s):
				compacted = compacted || strings.Contains(s, "<command-name>/compact</command-name>")
				continue
			case claudeContext(s), strings.HasPrefix(s, "This session is being continued"):
				continue
			case strings.HasPrefix(s, "[Request interrupted"):
				interrupted = true
				continue
			// Bracketed text is how the client words its own requests.
			case !typed(s), strings.HasPrefix(s, "[") && !strings.HasPrefix(s, "[Image #"),
				strings.HasPrefix(s, "The user stepped away"):
				return refuse()
			}
			found, count, last = s, count+1, true
		}
	}
	// Without an answer behind it this is a first prompt, unless history was
	// compacted away. Text beside a tool result is the client's, unless the
	// person interrupted the tool to type it.
	if start == 0 && !compacted || toolResult && !interrupted || count != 1 || !last {
		return refuse()
	}
	found = strings.TrimSpace(imageMark.ReplaceAllString(found, ""))
	if found == "" {
		return refuse()
	}
	return sessionID, found, len(req.Messages), true
}
