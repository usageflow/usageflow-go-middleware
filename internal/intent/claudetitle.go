package intent

// Claude Code names each session with a small call of its own, made through the
// gateway. That title is read from the reply and passed on as context for
// UsageFlow's own classification. No extra model call is made for it.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const (
	maxTitle      = 300      // bytes; a longer one is dropped
	maxTitleReply = 32 << 10 // bytes of the reply that are looked at
)

// TitleCall returns the session of Claude Code's own request for a session
// title: no tools, and a reply that must be exactly {"title": string}.
func (s *Sender) TitleCall(h http.Header, body []byte) (string, bool) {
	session := h.Get("X-Claude-Code-Session-Id")
	if s == nil || session == "" || h.Get("X-Claude-Code-Agent-Id") != "" {
		return "", false
	}
	var req struct {
		Tools        []json.RawMessage `json:"tools"`
		Messages     []message         `json:"messages"`
		OutputConfig struct {
			Format struct {
				Schema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Tools) != 0 || len(req.Messages) != 1 {
		return "", false
	}
	props := req.OutputConfig.Format.Schema.Properties
	if _, ok := props["title"]; !ok || len(props) != 1 {
		return "", false
	}
	list, ok := parts(req.Messages[0].Content)
	if !ok {
		return "", false
	}
	for _, p := range list {
		if p.Type == "text" && strings.Contains(p.Text, "<session>") {
			return session, true
		}
	}
	return "", false
}

// ReadTitle passes a title call's reply through unchanged and keeps the title
// once the whole reply was read.
func (s *Sender) ReadTitle(session string, rc io.ReadCloser) io.ReadCloser {
	return &titleReader{ReadCloser: rc, done: func(reply []byte) { s.SetTitle(session, parseTitle(reply)) }}
}

type titleReader struct {
	io.ReadCloser
	buf  []byte
	done func([]byte)
}

func (r *titleReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.buf = append(r.buf, p[:min(n, maxTitleReply-len(r.buf))]...)
	if err == io.EOF && r.done != nil {
		r.done(r.buf)
		r.done, r.buf = nil, nil
	}
	return n, err
}

// parseTitle reads {"title": …} from a streamed or a plain reply.
func parseTitle(reply []byte) string {
	type block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var text strings.Builder
	var whole struct {
		Content []block `json:"content"`
	}
	if json.Unmarshal(reply, &whole) == nil {
		for _, b := range whole.Content {
			if b.Type == "text" {
				text.WriteString(b.Text)
			}
		}
	} else {
		for _, line := range bytes.Split(reply, []byte("\n")) {
			data, ok := bytes.CutPrefix(line, []byte("data:"))
			var event struct {
				Delta block `json:"delta"`
			}
			if ok && json.Unmarshal(data, &event) == nil && event.Delta.Type == "text_delta" {
				text.WriteString(event.Delta.Text)
			}
		}
	}
	var out struct {
		Title string `json:"title"`
	}
	if json.Unmarshal([]byte(text.String()), &out) != nil {
		return ""
	}
	title := strings.Join(strings.Fields(out.Title), " ")
	if len(title) > maxTitle {
		return ""
	}
	return title
}

// SetTitle keeps Claude's title to send with the end of the first turn. If that
// was already signalled, it signals again, now with the title.
func (s *Sender) SetTitle(session, title string) {
	if s == nil || title == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.sessions[session]
	if t == nil {
		// The reply can beat the prompt it names.
		if len(s.sessions) >= maxSessions {
			return
		}
		t = &tracked{client: "claude-code"}
		s.sessions[session] = t
	}
	if t.title != "" { // the first one names the first prompt
		return
	}
	t.title = title
	if t.signalled {
		s.signalLocked(session, t)
	}
}
