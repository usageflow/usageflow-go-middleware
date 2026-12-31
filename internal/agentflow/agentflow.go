// Package agentflow says which agent sent a model request and which user request
// it serves, from identifiers the coding agent already puts on the wire. It emits
// ids and fixed vocabularies only, never a prompt, task description or agent name.
// Descriptions are a separate, consented path: see internal/intent.
package agentflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
)

// Key is the metadata field UsageFlow reads this from.
const Key = "agentTelemetry"

// HintEnv makes Claude Code (2.1.273+) send the optional headers below to a
// custom base URL. Without it only session, agent and parent ids arrive.
const HintEnv = "CLAUDE_CODE_GATEWAY_HINT_HEADERS"

// HintHeaders are the headers HintEnv turns on.
var HintHeaders = []string{
	"X-Claude-Code-Request-Class", "X-Claude-Code-Agent-Type", "X-Claude-Code-Compaction",
	"X-Claude-Code-Context-Compacted", "X-Claude-Code-Prev-Tool-Durations", "X-Claude-Code-Prompt-Id",
}

type Info struct {
	Version int    `json:"version"`
	Client  string `json:"client"`
	Session string `json:"session,omitempty"`
	// Root is the user request this work belongs to. It is empty when the client
	// does not say, and is never guessed.
	Root string `json:"root,omitempty"`
	// Agent is empty for the main conversation. Parent is empty when the main
	// conversation started the agent.
	Agent  string `json:"agent,omitempty"`
	Parent string `json:"parent,omitempty"`
	Type   string `json:"type,omitempty"`
	Class  string `json:"class,omitempty"`
	// Wake marks a turn the client started itself because background work
	// finished. No person typed anything.
	Wake bool `json:"wake,omitempty"`
	// Compaction is what triggered the compaction this request performs, and
	// Compacted the one that happened just before this request: "auto", "manual"
	// or "reactive".
	Compaction string `json:"compaction,omitempty"`
	Compacted  string `json:"contextCompacted,omitempty"`
	// ClientVersion is the coding agent's version, GatewayVersion this program's.
	ClientVersion  string `json:"clientVersion,omitempty"`
	GatewayVersion string `json:"gatewayVersion,omitempty"`
}

// Version is this program's version, when the build recorded one.
var Version = sync.OnceValue(func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return match(build, info.Main.Version)
	}
	return ""
})

const maxTracked = 20000

// Tracker links turns that Claude Code numbers separately. When a background
// agent finishes, the main conversation continues under a new prompt id, and the
// tracker maps that id back to the user request that started the agent.
type Tracker struct {
	mu      sync.Mutex
	roots   map[string]string // session + prompt id
	agents  map[string]string // session + agent id
	last    map[string]string // session
	threads map[string]bool   // Codex threads a person talks to
}

func (t *Tracker) reset() {
	if t.roots == nil || len(t.roots)+len(t.agents)+len(t.threads) > maxTracked {
		t.roots, t.agents, t.threads = map[string]string{}, map[string]string{}, map[string]bool{}
		if t.last == nil {
			t.last = map[string]string{}
		}
	}
}

var (
	token   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	word    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`)
	opaque  = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
	build   = regexp.MustCompile(`^[A-Za-z0-9_.+-]{1,64}$`)
	agentUA = regexp.MustCompile(`^(?:claude-cli|codex[a-z_-]{0,24})/([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,6}(?:-[A-Za-z0-9.]{1,24})?)(?: |$)`)
	taskRef = regexp.MustCompile(`<task-id>([^<]{1,160})</task-id>`)
)

// clientVersion reads only the version from a coding agent's User-Agent, which
// also names the operating system and terminal.
func clientVersion(h http.Header) string {
	if m := agentUA.FindStringSubmatch(h.Get("User-Agent")); m != nil {
		return m[1]
	}
	return ""
}

func match(re *regexp.Regexp, s string) string {
	if re.MatchString(s) {
		return s
	}
	return ""
}

// AgentID is how an agent header value is reported.
func AgentID(session, raw string) string { return agentID(session, raw) }

// agentID keeps a random id and hashes anything else: ids of named agents and
// teammates are built from a name the user chose.
func agentID(session, raw string) string {
	if raw == "" || len(raw) > 512 {
		return ""
	}
	if opaque.MatchString(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte(session + "\x00" + raw))
	return "n" + hex.EncodeToString(sum[:12])
}

// Claude reads a Claude Code request. body is inspected only on the first turn of
// a new prompt id, only to tell a background wake-up from a person's prompt.
func (t *Tracker) Claude(h http.Header, body []byte) *Info {
	in := &Info{Version: 1, Client: "claude-code",
		Session: match(token, h.Get("X-Claude-Code-Session-Id")),
		Type:    match(word, h.Get("X-Claude-Code-Agent-Type")),
		Class:   match(word, h.Get("X-Claude-Code-Request-Class")),

		Compaction: match(word, h.Get("X-Claude-Code-Compaction")),
		Compacted:  match(word, h.Get("X-Claude-Code-Context-Compacted")),

		ClientVersion: clientVersion(h), GatewayVersion: Version(),
	}
	if in.Session == "" {
		return nil
	}
	in.Agent = agentID(in.Session, h.Get("X-Claude-Code-Agent-Id"))
	in.Parent = agentID(in.Session, h.Get("X-Claude-Code-Parent-Agent-Id"))
	prompt := match(token, h.Get("X-Claude-Code-Prompt-Id"))

	t.mu.Lock()
	defer t.mu.Unlock()
	t.reset()
	key := func(id string) string { return in.Session + "/" + id }
	if prompt == "" {
		if in.Agent != "" {
			in.Root = t.agents[key(in.Agent)]
		}
		return in
	}
	root, seen := t.roots[key(prompt)]
	if !seen {
		root = prompt
		if in.Agent == "" {
			if wake, tasks := wakeUp(body); wake {
				in.Wake = true
				root = t.last[in.Session]
				for _, task := range tasks {
					if from := t.agents[key(agentID(in.Session, task))]; from != "" {
						root = from
						break
					}
				}
				if root == "" {
					root = prompt // the request that started it was not seen here
				}
			}
		}
		t.roots[key(prompt)] = root
	}
	in.Root = root
	if in.Agent != "" {
		t.agents[key(in.Agent)] = root
	} else {
		t.last[in.Session] = root
	}
	return in
}

// wakeUp reports whether the newest user turn holds only automated
// notifications, and the ids of the tasks they are about.
func wakeUp(body []byte) (bool, []string) {
	if !bytes.Contains(body, []byte("task-notification")) {
		return false, nil
	}
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false, nil
	}
	notified := false
	var tasks []string
	for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role != "assistant"; i-- {
		if request.Messages[i].Role != "user" {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if raw := request.Messages[i].Content; json.Unmarshal(raw, &parts) != nil {
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return false, nil
			}
			parts = append(parts, struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{"text", text})
		}
		for _, part := range parts {
			if part.Type != "text" {
				return false, nil // a tool result or image: not a bare notification
			}
			text := strings.TrimSpace(part.Text)
			reminder := strings.HasPrefix(text, "<system-reminder>")
			inner := strings.TrimSpace(strings.TrimPrefix(text, "<system-reminder>"))
			switch {
			case strings.HasPrefix(inner, "<task-notification>"),
				strings.HasPrefix(inner, "[SYSTEM NOTIFICATION") && strings.Contains(inner, "<task-notification>"):
				notified = true
				for _, m := range taskRef.FindAllStringSubmatch(inner, 64) {
					tasks = append(tasks, strings.TrimSpace(m[1]))
				}
			case text != "" && !reminder:
				return false, nil // a person also typed something
			}
		}
	}
	return notified, tasks
}

// Codex reads the turn metadata header Codex CLI sends with each Responses
// request. The header also has an installation id and an agent path built from a
// task name; neither is read.
func (t *Tracker) Codex(h http.Header) *Info {
	raw := h.Get("X-Codex-Turn-Metadata")
	if raw == "" || len(raw) > 16<<10 {
		return nil
	}
	var m struct {
		Session string `json:"session_id"`
		Thread  string `json:"thread_id"`
		Root    string `json:"root_turn_id"`
		Turn    string `json:"turn_id"`
		Parent  string `json:"parent_thread_id"`
		Kind    string `json:"subagent_kind"`
		Request string `json:"request_kind"`
	}
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	in := &Info{Version: 1, Client: "codex", Session: match(token, m.Session), Root: match(token, m.Root),
		Type: match(word, m.Kind), Class: match(word, m.Request),
		ClientVersion: clientVersion(h), GatewayVersion: Version()}
	thread, parent := match(token, m.Thread), match(token, m.Parent)
	if in.Session == "" || thread == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reset()
	if parent == "" && in.Type == "" {
		t.threads[thread] = true
		if in.Root == "" {
			in.Root = match(token, m.Turn)
		}
		return in
	}
	in.Agent = thread
	if parent != in.Session && !t.threads[parent] {
		in.Parent = parent
	}
	return in
}
