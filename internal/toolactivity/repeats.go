package toolactivity

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Repeat says that a call did what an earlier call in the same conversation had
// already done, while that call's result was still in front of the model. It
// names the earlier call and nothing else: no path, command or hash.
type Repeat struct {
	Of string `json:"of"`
	// Same is nil when the results cannot be compared, for example because one
	// was cut short.
	Same *bool `json:"same,omitempty"`
	// Edited says whether a file edit came between the two: of the same file for
	// a read, of any file otherwise. It is nil when that cannot be known, for
	// example because another command ran that may have written files.
	Edited *bool `json:"edited,omitempty"`
}

const (
	maxConversations = 64
	maxKnownCalls    = 1024 // per conversation
	maxLookups       = 16   // earlier results checked per request
	// overlap is how long before a call another agent's last request may be for
	// its tools to still count as possibly running.
	overlap = 10 * time.Minute
)

type fingerprint [16]byte

// Repeats remembers keyed fingerprints of the reads and commands of recent
// conversations. They stay in memory: the key is random, is never written
// anywhere, and changes with every start.
type Repeats struct {
	key           [32]byte
	mu            sync.Mutex
	conversations map[[2]string]*conversation // session and agent
}

type conversation struct {
	id   [2]string
	tail chan struct{} // closed when the newest request was read
	used time.Time     // guarded by Repeats.mu

	// The rest belongs to the request whose turn it is.
	last       string // newest known result
	calls      map[string]*known
	latest     map[fingerprint]*known // newest finished call by what it did
	order      []string
	edits      map[fingerprint]int // step of each file's last edit
	lastEdit   int
	forgot     int     // step up to which edits holds no answers
	opaque     [2]mark // the two newest calls that may have written files
	moved      int     // step of the last command that may have changed directory
	step       int     // one per assistant message with calls
	count      int     // calls so far
	background bool    // a command may still be running
	agents     bool    // another agent was started
}

type mark struct {
	id   string
	step int
}

type known struct {
	id          string
	step, count int
	at          time.Time // zero when read from history
	result      fingerprint
	size        int
	comparable  bool
	answer      *Repeat
}

func NewRepeats() *Repeats {
	r := &Repeats{conversations: map[[2]string]*conversation{}}
	if _, err := rand.Read(r.key[:]); err != nil {
		return nil // no key, no fingerprints
	}
	return r
}

func (r *Repeats) sum(parts ...string) fingerprint {
	h := hmac.New(sha256.New, r.key[:])
	var length [8]byte
	for _, part := range parts {
		for i := range length {
			length[i] = byte(len(part) >> (8 * i))
		}
		h.Write(length[:])
		h.Write([]byte(part))
	}
	var full [sha256.Size]byte
	return fingerprint(h.Sum(full[:0])[:16])
}

// Turn keeps the requests of one conversation in the order they were sent.
type Turn struct {
	repeats *Repeats
	c       *conversation
	wait    <-chan struct{}
	done    chan struct{}
}

// Enter takes a request's place in its conversation. It does not block. The
// caller must call Leave.
func (r *Repeats) Enter(session, agent string, now time.Time) *Turn {
	if r == nil || session == "" || len(session)+len(agent) > 1024 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := [2]string{session, agent}
	c := r.conversations[id]
	if c == nil {
		if len(r.conversations) >= maxConversations {
			var oldest *conversation
			for _, other := range r.conversations {
				if oldest == nil || other.used.Before(oldest.used) {
					oldest = other
				}
			}
			delete(r.conversations, oldest.id)
		}
		c = &conversation{id: id}
		c.reset()
		r.conversations[id] = c
	}
	c.used = now
	t := &Turn{repeats: r, c: c, wait: c.tail, done: make(chan struct{})}
	c.tail = t.done
	return t
}

// Wait blocks until the conversation's earlier requests were read.
func (t *Turn) Wait() {
	if t != nil && t.wait != nil {
		<-t.wait
	}
}

func (t *Turn) Leave() {
	if t != nil {
		close(t.done)
	}
}

func (c *conversation) reset() {
	c.last, c.calls, c.latest, c.order = "", map[string]*known{}, map[fingerprint]*known{}, nil
	c.edits, c.lastEdit, c.forgot, c.opaque, c.moved = map[fingerprint]int{}, 0, 0, [2]mark{}, 0
	c.step, c.count, c.background, c.agents = 0, 0, false, false
}

// others reports whether another agent of the session may have run tools since at.
func (r *Repeats) others(id [2]string, at time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for other, c := range r.conversations {
		if other[0] == id[0] && other[1] != id[1] && c.used.After(at.Add(-overlap)) {
			return true
		}
	}
	return false
}

// action is what a call does, as far as repeats are concerned.
type action struct {
	id         string
	key        fingerprint
	tracked    bool
	read       bool        // of one file
	file       fingerprint // read or edited
	edits      bool
	opaque     bool // may write files
	background bool
	agent      bool
	moves      bool // may change the working directory
	anchored   bool // means the same in any working directory
	command    bool
}

func (r *Repeats) action(part block) action {
	a := action{id: part.ID}
	var in struct {
		File       string          `json:"file_path"`
		Notebook   string          `json:"notebook_path"`
		Path       string          `json:"path"`
		Offset     json.RawMessage `json:"offset"`
		Limit      json.RawMessage `json:"limit"`
		Pages      json.RawMessage `json:"pages"`
		Command    string          `json:"command"`
		Background bool            `json:"run_in_background"`
	}
	valid := json.Unmarshal(part.Input, &in) == nil
	switch part.Name {
	case "Read":
		a.tracked, a.read, a.anchored = valid && in.File != "", true, filepath.IsAbs(in.File)
		a.file = r.sum("file", in.File)
		a.key = r.sum(part.Name, in.File, string(in.Offset), string(in.Limit), string(in.Pages))
	case "Grep", "Glob":
		a.tracked, a.anchored = valid, filepath.IsAbs(in.Path)
		a.key = r.sum(part.Name, string(part.Input))
	case "Bash":
		a.command, a.background = true, in.Background
		a.tracked = valid && in.Command != "" && !in.Background
		a.key = r.sum(part.Name, in.Command)
		a.opaque = !readOnly(in.Command)
		a.moves = strings.Contains(in.Command, "cd ") || strings.Contains(in.Command, "pushd") || strings.Contains(in.Command, "popd")
		a.anchored = strings.HasPrefix(in.Command, "cd /") || strings.HasPrefix(in.Command, `cd "/`)
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		a.edits, a.opaque = true, !valid || in.File+in.Notebook == ""
		a.file = r.sum("file", first(in.File, in.Notebook))
	case "WebSearch", "WebFetch", "ToolSearch", "TodoWrite", "TaskCreate", "TaskUpdate", "TaskList", "TaskGet",
		"AskUserQuestion", "ListMcpResourcesTool", "ReadMcpResourceTool":
	case "Agent", "Task":
		a.agent, a.opaque = true, true
	default:
		a.opaque = true
	}
	return a
}

// readOnly recognizes a few commands that cannot write files. Anything else,
// and anything with shell syntax beyond a pipe, may.
func readOnly(command string) bool {
	if strings.ContainsAny(command, ">`$&;\n(") || strings.Contains(command, "--output") {
		return false
	}
	for _, segment := range strings.Split(command, "|") {
		words := strings.Fields(segment)
		if len(words) == 0 {
			return false
		}
		switch words[0] {
		case "ls", "cat", "head", "tail", "wc", "pwd", "grep", "echo":
		case "git":
			if len(words) < 2 || words[1] != "status" && words[1] != "diff" && words[1] != "log" && words[1] != "show" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// outcome reads a result. ran is false when the tool did not run or that cannot
// be told; comparable is false when the text is not the tool's whole output.
func (r *Repeats) outcome(part block, command bool) (print fingerprint, size int, ran, comparable bool) {
	var text string
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(part.Content, &text) != nil {
		if json.Unmarshal(part.Content, &parts) != nil {
			return print, 0, false, false
		}
		var all strings.Builder
		for _, p := range parts {
			if p.Type != "text" { // an image or document: compare it as sent
				return r.sum("raw", string(part.Content)), len(part.Content), !part.IsError, true
			}
			all.WriteString(p.Text)
			all.WriteByte(0)
		}
		text = all.String()
	}
	// A refusal and an interruption are errors too. Only a command's own failure
	// says that it ran.
	if part.IsError && !(command && strings.HasPrefix(text, "Exit code ")) {
		return print, 0, false, false
	}
	// Claude Code appends notes of its own to results.
	for {
		text = strings.TrimRight(text, " \n\x00")
		start := strings.LastIndex(text, "<system-reminder>")
		if start < 0 || !strings.HasSuffix(text, "</system-reminder>") {
			break
		}
		text = text[:start]
	}
	comparable = !strings.Contains(text, "<persisted-output>") && !strings.Contains(text, "<truncated-output>") &&
		!strings.Contains(text, "[Old tool result content cleared]") && !strings.Contains(text, "output truncated")
	status := "ok"
	if part.IsError {
		status = "failed"
	}
	return r.sum(status, text), len(text), true, comparable
}

// kept is how many of the newest tool results the provider is sure to show the
// model, when the client asked it to clear older ones. ok is false when the
// conversation is edited in a way not known here.
func kept(raw json.RawMessage) (n int, limited, ok bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false, true
	}
	var management struct {
		Edits []struct {
			Type string `json:"type"`
			Keep struct {
				Type  string `json:"type"`
				Value int    `json:"value"`
			} `json:"keep"`
		} `json:"edits"`
	}
	// keep may be a word for some edits; the fields that do decode are enough.
	_ = json.Unmarshal(raw, &management)
	for _, edit := range management.Edits {
		switch {
		case strings.HasPrefix(edit.Type, "clear_thinking"):
		case strings.HasPrefix(edit.Type, "clear_tool_uses"):
			limited = true
			if edit.Keep.Type == "tool_uses" {
				n = edit.Keep.Value
			}
		default:
			return 0, true, false
		}
	}
	return n, limited, true
}

// observe reads the calls and results that are new since the conversation's last
// request and returns the answers for the newest results.
func (t *Turn) observe(messages []block, management json.RawMessage, now time.Time) map[string]*Repeat {
	r, c := t.repeats, t.c
	from, seeded := 0, true
	if c.last != "" {
		from = -1
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == "user" && bytes.Contains(messages[i].Content, []byte(c.last)) {
				from, seeded = i+1, false
				break
			}
		}
		if from < 0 {
			// Compacted, rewound, or a request was not read. What was known is not
			// what the model sees now: start again from this request.
			c.reset()
			from = 0
		}
	}
	keep, limited, clear := kept(management)
	lookups := 0
	var uses []action
	for i := from; i < len(messages); i++ {
		m := messages[i]
		if !bytes.Contains(m.Content, []byte(`"tool_`)) {
			continue
		}
		var parts []block
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		if m.Role == "assistant" {
			uses = uses[:0]
			for _, part := range parts {
				if part.Type == "tool_use" && id(part.ID) != "" {
					uses = append(uses, r.action(part))
				}
			}
			if len(uses) > 0 {
				c.step++
			}
			continue
		}
		if m.Role != "user" {
			continue
		}
		results := map[string]block{}
		for _, part := range parts {
			if part.Type == "tool_result" {
				results[part.ToolUseID] = part
				if id(part.ToolUseID) != "" {
					c.last = part.ToolUseID
				}
			}
		}
		at := now
		if seeded && i < len(messages)-4 {
			at = time.Time{} // history: when it ran is not known
		}
		c.batch(r, messages[:i], uses, results, at, func(earlier *known, first int) bool {
			if !clear || limited && first-earlier.count > keep || lookups >= maxLookups {
				return false
			}
			lookups++
			return true
		})
		uses = uses[:0]
	}
	answers := map[string]*Repeat{}
	for i := len(messages) - 1; i >= 0 && messages[i].Role != "assistant"; i-- {
		if messages[i].Role != "user" || !bytes.Contains(messages[i].Content, []byte(`"tool_result"`)) {
			continue
		}
		var parts []block
		if json.Unmarshal(messages[i].Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if k := c.calls[part.ToolUseID]; k != nil && k.answer != nil {
				answers[part.ToolUseID] = k.answer
			}
		}
	}
	return answers
}

// batch records the calls of one assistant message with their results. The
// calls may have run at the same time, so their order is not known.
func (c *conversation) batch(r *Repeats, before []block, uses []action, results map[string]block, at time.Time, visible func(*known, int) bool) {
	type finished struct {
		action
		call *known
	}
	var done []finished
	first := c.count + 1
	editsNow, opaqueNow, movesNow := 0, 0, false
	filesNow := map[fingerprint]bool{}
	for _, use := range uses {
		c.count++
		c.background = c.background || use.background
		c.agents = c.agents || use.agent
		movesNow = movesNow || use.moves
		if use.opaque {
			opaqueNow++
		}
		result, ok := results[use.id]
		if use.edits && !(ok && result.IsError) {
			editsNow++
			filesNow[use.file] = true
		}
		if !ok || !use.tracked {
			continue
		}
		k := &known{id: use.id, step: c.step, count: c.count, at: at}
		var ran bool
		if k.result, k.size, ran, k.comparable = r.outcome(result, use.command); ran {
			done = append(done, finished{use, k})
		}
	}
	for _, f := range done {
		x := c.latest[f.key]
		if x == nil || x.step >= c.step || !visible(x, first) || !shown(r, before, x, f.command) {
			continue
		}
		if !f.anchored && (c.moved >= x.step || movesNow) {
			continue // the same words, maybe in another directory
		}
		answer := &Repeat{Of: x.id}
		if same := x.result == f.call.result; x.comparable && f.call.comparable &&
			// Claude Code can answer a repeated read with a short note instead.
			(same || !f.read || f.call.size > 400 || x.size < f.call.size) {
			answer.Same = &same
		}
		edit, editNow := c.lastEdit, editsNow > 0
		if f.read {
			edit, editNow = c.edits[f.file], filesNow[f.file]
		}
		others := opaqueNow
		if f.opaque {
			others--
		}
		opaque := c.opaque[0]
		if opaque.id == x.id {
			opaque = c.opaque[1]
		}
		yes, no := true, false
		switch {
		case edit > x.step:
			answer.Edited = &yes
		case editNow, edit == x.step && edit > 0, others > 0, opaque.step >= x.step, c.background, f.read && c.forgot >= x.step && c.forgot > 0,
			x.at.IsZero() && c.agents, r.others(c.id, x.at):
			// Something may have written files, or ran at the same moment.
		default:
			answer.Edited = &no
		}
		f.call.answer = answer
	}
	for _, f := range done {
		c.latest[f.key] = f.call
		c.calls[f.id] = f.call
		c.order = append(c.order, f.id)
	}
	for _, use := range uses {
		if use.opaque {
			c.opaque[0], c.opaque[1] = mark{use.id, c.step}, c.opaque[0]
		}
		if use.moves {
			c.moved = c.step
		}
	}
	if editsNow > 0 {
		c.lastEdit = c.step
		for file := range filesNow {
			c.edits[file] = c.step
		}
	}
	for len(c.order) > maxKnownCalls {
		delete(c.calls, c.order[0])
		c.order = c.order[1:]
	}
	if len(c.latest) > 2*maxKnownCalls {
		for key, k := range c.latest {
			if c.calls[k.id] == nil {
				delete(c.latest, key)
			}
		}
	}
	if len(c.edits) > maxKnownCalls {
		c.edits, c.forgot = map[fingerprint]int{}, c.step
	}
}

// shown checks that the earlier result is still in the request as it was.
func shown(r *Repeats, messages []block, x *known, command bool) bool {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" || !bytes.Contains(messages[i].Content, []byte(x.id)) {
			continue
		}
		var parts []block
		if json.Unmarshal(messages[i].Content, &parts) != nil {
			return false
		}
		for _, part := range parts {
			if part.Type == "tool_result" && part.ToolUseID == x.id {
				print, _, ran, _ := r.outcome(part, command)
				return ran && print == x.result
			}
		}
	}
	return false
}
