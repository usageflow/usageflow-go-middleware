package intent

// Sub-agent descriptions (USA-237). A sub-agent's requests carry only ids, so
// the short description it was started with is read from its parent's Agent
// tool call, and linked to the child by the child's first message, which holds
// the same prompt. Only the description is sent, and only with the same consent
// as later prompts. The prompt stays in memory as a hash.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/agentflow"
)

const (
	maxSpawns      = 1000 // started and not yet seen
	maxSpawnInput  = 64 << 10
	maxDescription = 200
)

// spawn is one Agent call that no sub-agent has claimed yet.
type spawn struct {
	session, parent, description string
	prompt                       [sha256.Size]byte
}

// SpawnReader watches one answer for calls that start sub-agents. It is not
// safe for concurrent use. A nil SpawnReader does nothing.
type SpawnReader struct {
	s               *Sender
	session, parent string
	calls           map[int]*bytes.Buffer // input of open Agent calls, by block index
}

// Spawns returns a reader for the answer to this Claude Code request.
func (s *Sender) Spawns(h http.Header) *SpawnReader {
	session := h.Get("X-Claude-Code-Session-Id")
	if s == nil || !sessionPattern.MatchString(session) || h.Get("X-Claude-Code-Compaction") != "" {
		return nil
	}
	return &SpawnReader{s: s, session: session, parent: agentflow.AgentID(session, h.Get("X-Claude-Code-Agent-Id"))}
}

type toolUse struct {
	Type  string          `json:"type"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// The tool is called Agent; older versions called it Task.
func startsAgent(t toolUse) bool {
	return t.Type == "tool_use" && (t.Name == "Agent" || t.Name == "Task")
}

// Event reads one SSE data payload, or a whole answer that was not streamed.
func (r *SpawnReader) Event(data []byte) {
	if r == nil || len(r.calls) == 0 && !bytes.Contains(data, []byte("tool_use")) {
		return
	}
	var ev struct {
		Type    string    `json:"type"`
		Index   int       `json:"index"`
		Block   toolUse   `json:"content_block"`
		Content []toolUse `json:"content"`
		Delta   struct {
			Partial string `json:"partial_json"`
		} `json:"delta"`
	}
	// Some events have a string delta or content; those are not tool calls.
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	switch ev.Type {
	case "content_block_start":
		if startsAgent(ev.Block) && len(r.calls) < 64 {
			if r.calls == nil {
				r.calls = map[int]*bytes.Buffer{}
			}
			r.calls[ev.Index] = &bytes.Buffer{}
		}
	case "content_block_delta":
		if b := r.calls[ev.Index]; b != nil && b.Len() <= maxSpawnInput {
			b.WriteString(ev.Delta.Partial)
		}
	case "content_block_stop":
		if b := r.calls[ev.Index]; b != nil {
			delete(r.calls, ev.Index)
			r.add(b.Bytes())
		}
	case "message":
		for _, block := range ev.Content {
			if startsAgent(block) {
				r.add(block.Input)
			}
		}
	}
}

func (r *SpawnReader) add(input []byte) {
	var in struct {
		Description string `json:"description"`
		Prompt      string `json:"prompt"`
	}
	if len(input) > maxSpawnInput || json.Unmarshal(input, &in) != nil {
		return
	}
	description, prompt := strings.Join(strings.Fields(in.Description), " "), strings.TrimSpace(in.Prompt)
	if description == "" || len(description) > maxDescription || prompt == "" {
		return
	}
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if len(r.s.spawned) >= maxSpawns { // drop the oldest
		r.s.spawned = r.s.spawned[1:]
	}
	r.s.spawned = append(r.s.spawned, spawn{r.session, r.parent, description, sha256.Sum256([]byte(prompt))})
}

// Child looks at a sub-agent's request and, the first time it can be linked to
// the call that started it, sends that description. It does not block. body
// must not be written to afterwards.
func (s *Sender) Child(h http.Header, body []byte) {
	if s == nil {
		return
	}
	session := h.Get("X-Claude-Code-Session-Id")
	if !sessionPattern.MatchString(session) || h.Get("X-Claude-Code-Compaction") != "" || len(body) > maxFollowUpBody {
		return
	}
	agent := agentflow.AgentID(session, h.Get("X-Claude-Code-Agent-Id"))
	if agent == "" {
		return
	}
	parent := agentflow.AgentID(session, h.Get("X-Claude-Code-Parent-Agent-Id"))
	key := session + "\x00" + agent
	s.mu.Lock()
	wanted := !s.children[key] && s.waitingSpawn(session, parent)
	s.mu.Unlock()
	if !wanted {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { _ = recover() }() // never take the gateway down
		description, ok := s.claimSpawn(session, parent, key, body)
		if !ok || !s.followUpsAllowed() {
			return
		}
		out, err := json.Marshal(map[string]string{
			"sessionId": session, "client": "claude-code", "agentId": agent, "description": description})
		if err == nil {
			s.do(http.MethodPost, strings.TrimSuffix(s.endpoint, "runtime")+"agent", out, nil)
		}
	}()
}

// waitingSpawn must be called with s.mu held.
func (s *Sender) waitingSpawn(session, parent string) bool {
	for _, p := range s.spawned {
		if p.session == session && p.parent == parent {
			return true
		}
	}
	return false
}

// claimSpawn matches the child's first message with a waiting call.
func (s *Sender) claimSpawn(session, parent, key string, body []byte) (string, bool) {
	var req request
	if json.Unmarshal(body, &req) != nil {
		return "", false
	}
	var hashes [][sha256.Size]byte
	for _, m := range req.Messages {
		if m.Role == "system" {
			continue
		}
		if m.Role != "user" {
			break
		}
		list, _ := parts(m.Content)
		for _, p := range list {
			if p.Type == "text" {
				hashes = append(hashes, sha256.Sum256([]byte(strings.TrimSpace(p.Text))))
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.children[key] {
		return "", false
	}
	for i, p := range s.spawned {
		if p.session != session || p.parent != parent {
			continue
		}
		for _, hash := range hashes {
			if hash == p.prompt {
				s.spawned = append(s.spawned[:i], s.spawned[i+1:]...)
				if len(s.children) >= maxSessions {
					clear(s.children)
				}
				s.children[key] = true
				return p.description, true
			}
		}
	}
	return "", false
}
