package intent

// Nothing here logs or stores a prompt, and errors are dropped, not reported:
// classification is optional and must never get in the user's way.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Notice is what the user is told at startup when classification is on.
const Notice = "UsageFlow: the first prompt of each session (and, if you agreed to it, each later prompt you type) is sent to UsageFlow and to Anthropic to say what the session is about, along with the title Claude Code gives the session; UsageFlow keeps a label and short goal and step titles, not your prompts or that title. With the same agreement, the short description each sub-agent is started with is sent to UsageFlow and kept."

const (
	maxPrompt   = 2048
	maxSessions = 10000
	activeFor   = 30 * time.Second
	timeout     = 2 * time.Second
)

// Sender talks to UsageFlow's intent endpoint. A nil Sender does nothing.
type Sender struct {
	endpoint, key string
	http          *http.Client

	check     sync.Mutex // one active check at a time
	active    bool
	followUps bool // the developer agreed to prompts after the first
	expires   time.Time

	mu       sync.Mutex
	sessions map[string]*tracked
	followed map[string]bool   // follow-ups already sent, against retries
	spawned  []spawn           // Agent calls waiting for their sub-agent
	children map[string]bool   // sub-agents already linked
	intents  map[string]string // session: the intent that routes it
	labelled map[string]string // prompts already labelled, against retries

	workflow   string
	routes     atomic.Bool // the workflow picks models by intent
	staleAt    atomic.Int64
	refreshing atomic.Bool
	wg         sync.WaitGroup
}

// New returns a Sender for the UsageFlow server behind a WebSocket URL, or nil
// when the key is not a paired one: consent belongs to a paired developer.
func New(serverURL, key string) *Sender {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" || !strings.HasPrefix(key, "uf_codex_") {
		return nil
	}
	scheme := map[string]string{"wss": "https", "ws": "http"}[u.Scheme]
	if scheme == "" {
		return nil
	}
	return &Sender{
		endpoint: scheme + "://" + u.Host + "/api/v1/intent/runtime",
		key:      key,
		sessions: map[string]*tracked{},
		followed: map[string]bool{},
		children: map[string]bool{},
		intents:  map[string]string{},
		labelled: map[string]string{},
		http: &http.Client{
			Timeout: timeout,
			// A redirect would resend the prompt and the key somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Active asks UsageFlow whether prompts may be sent. Any doubt is no.
func (s *Sender) Active() bool {
	if s == nil {
		return false
	}
	s.check.Lock()
	defer s.check.Unlock()
	if time.Now().Before(s.expires) {
		return s.active
	}
	var reply struct {
		Active    bool `json:"active"`
		FollowUps bool `json:"followUps"`
		Routing   bool `json:"routing"`
	}
	status := s.do(http.MethodGet, s.statusURL(), nil, &reply)
	s.active, s.expires = status == http.StatusOK && reply.Active, time.Now().Add(activeFor)
	s.followUps = s.active && reply.FollowUps
	s.routes.Store(s.active && reply.Routing)
	s.staleAt.Store(s.expires.UnixNano())
	return s.active
}

func (s *Sender) followUpsAllowed() bool {
	if !s.Active() {
		return false
	}
	s.check.Lock()
	defer s.check.Unlock()
	return s.followUps
}

// followUp sends a later prompt once. Its retries are byte-identical.
func (s *Sender) followUp(session, text string, index int) {
	if !s.followUpsAllowed() {
		return
	}
	sum := sha256.Sum256([]byte(text))
	key := session + "\x00" + strconv.Itoa(index) + "\x00" + string(sum[:])
	s.mu.Lock()
	sent := s.followed[key] || len(s.followed) >= maxSessions
	s.followed[key] = true
	s.mu.Unlock()
	if sent {
		return
	}
	body, err := json.Marshal(struct {
		Session  string `json:"sessionId"`
		Client   string `json:"client"`
		Prompt   string `json:"prompt"`
		FollowUp bool   `json:"followUp"`
	}{session, "claude-code", truncate(text), true})
	if err == nil {
		s.do(http.MethodPost, s.endpoint, body, nil)
	}
}

func (s *Sender) do(method, endpoint string, body []byte, out any) int {
	return s.doWith(s.http, method, endpoint, body, out)
}

func (s *Sender) doWith(client *http.Client, method, endpoint string, body []byte, out any) int {
	req, err := http.NewRequest(method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header.Set("x-usage-key", s.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if out != nil && json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(out) != nil {
		return 0
	}
	return res.StatusCode
}

// Offer looks at a provider request in the background and sends the prompt it
// carries, if it is provably the first one a person typed. body must not be
// written to afterwards. codex says which wire format the request must have.
func (s *Sender) Offer(h http.Header, body []byte, codex bool) {
	if s == nil {
		return
	}
	session, client := h.Get("X-Claude-Code-Session-Id"), "claude-code"
	if codex {
		if session != "" {
			return
		}
		session, client = codexSession(h), "codex"
	} else if session == "" {
		return
	}
	h = h.Clone()
	if !codex {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { _ = recover() }()
			if !s.followUpsAllowed() {
				return
			}
			if id, text, index, ok := ExtractFollowUp(h, body); ok {
				s.followUp(id, text, index)
			}
		}()
	}
	if !s.open(session, client) {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { _ = recover() }() // never take the gateway down
		defer s.close(session)
		if !s.Active() {
			return
		}
		if id, text, ok := Extract(h, body); ok {
			s.send(id, client, text)
		}
	}()
}

// tracked is one session's prompt and the end of its first turn.
type tracked struct {
	client    string
	offers    int  // looks at a request that have not finished
	claimed   bool // its prompt was sent, or is being sent
	accepted  bool // UsageFlow is holding the prompt
	ended     bool // the turn ended before UsageFlow answered
	signalled bool
	title     string // Claude's own name for the session, if seen
}

// open registers a look at a request before it starts, so that a turn ending
// meanwhile is not missed. It is false once the session's prompt was sent.
func (s *Sender) open(session, client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.sessions[session]
	if t == nil {
		if len(s.sessions) >= maxSessions {
			return false
		}
		t = &tracked{client: client}
		s.sessions[session] = t
	}
	if t.claimed {
		return false
	}
	t.offers++
	return true
}

// close forgets a session that turned out to have no prompt to send.
func (s *Sender) close(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.sessions[session]; t != nil {
		if t.offers--; t.offers <= 0 && !t.claimed && t.title == "" {
			delete(s.sessions, session)
		}
	}
}

// claim marks a session as handled. It is never given back: no retries.
func (s *Sender) claim(session, client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.sessions[session]
	if t == nil {
		if len(s.sessions) >= maxSessions {
			return false
		}
		t = &tracked{client: client}
		s.sessions[session] = t
	}
	if t.claimed {
		return false
	}
	t.claimed = true
	return true
}

func (s *Sender) send(session, client, text string) {
	if !s.claim(session, client) {
		return
	}
	body, err := json.Marshal(struct {
		Session string `json:"sessionId"`
		Client  string `json:"client"`
		Prompt  string `json:"prompt"`
	}{session, client, truncate(text)})
	if err != nil {
		return
	}
	switch s.do(http.MethodPost, s.endpoint, body, nil) {
	case http.StatusOK, http.StatusAccepted:
		s.mu.Lock()
		t := s.sessions[session]
		t.accepted = true
		ended := t.ended
		s.mu.Unlock()
		if ended {
			s.TurnEnded(session)
		}
	case http.StatusForbidden:
		s.check.Lock()
		s.active, s.expires = false, time.Now().Add(activeFor)
		s.routes.Store(false)
		s.staleAt.Store(s.expires.UnixNano())
		s.check.Unlock()
	}
}

// Waiting reports a session whose first turn has not been signalled yet.
func (s *Sender) Waiting(session string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.sessions[session]
	return t != nil && !t.signalled
}

// TurnEnded tells UsageFlow, once, that the first turn of a session with a held
// prompt is over, with Claude's title for it if known. It does not block.
func (s *Sender) TurnEnded(session string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	t := s.sessions[session]
	if t == nil || t.signalled {
		s.mu.Unlock()
		return
	}
	if !t.accepted {
		t.ended = true
		s.mu.Unlock()
		return
	}
	t.signalled = true
	s.signalLocked(session, t)
	s.mu.Unlock()
}

// signalLocked sends turn-complete in the background. The caller holds mu.
func (s *Sender) signalLocked(session string, t *tracked) {
	client, title := t.client, t.title
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		body, err := json.Marshal(struct {
			Session string `json:"sessionId"`
			Client  string `json:"client"`
			Title   string `json:"claudeTitle,omitempty"`
		}{session, client, title})
		if err == nil {
			s.do(http.MethodPost, strings.TrimSuffix(s.endpoint, "runtime")+"turn-complete", body, nil)
		}
	}()
}

// truncate cuts text to maxPrompt bytes without splitting a character.
func truncate(text string) string {
	text = strings.ToValidUTF8(text, "")
	if len(text) <= maxPrompt {
		return text
	}
	end := maxPrompt
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// Wait waits for sends in flight.
func (s *Sender) Wait() {
	if s != nil {
		s.wg.Wait()
	}
}

// WaitFor gives sends in flight up to d to finish before the program exits.
func (s *Sender) WaitFor(d time.Duration) {
	done := make(chan struct{})
	go func() { s.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

func codexSession(h http.Header) string {
	if v := h.Get("Session-Id"); v != "" {
		return v
	}
	var m struct {
		Session string `json:"session_id"`
	}
	_ = json.Unmarshal([]byte(h.Get("X-Codex-Turn-Metadata")), &m)
	return m.Session
}
