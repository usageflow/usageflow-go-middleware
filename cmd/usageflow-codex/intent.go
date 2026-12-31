package main

// Session intent: when the account and the developer turned it on, the first
// prompt of a new session goes to UsageFlow for classification. Nothing here
// logs or stores it, and errors are dropped: classification is optional and
// must never get in the user's way.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	intentNotice = "UsageFlow: the first prompt of each session is sent to UsageFlow and to Anthropic for classification; UsageFlow keeps a label and a short title, not the prompt."

	maxPrompt   = 2048
	maxSessions = 10000
	activeFor   = 30 * time.Second
	timeout     = 2 * time.Second
)

var sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// promptSender talks to UsageFlow's intent endpoint. A nil promptSender does nothing.
type promptSender struct {
	endpoint, key string
	http          *http.Client

	check   sync.Mutex // one active check at a time
	active  bool
	expires time.Time

	mu       sync.Mutex
	sessions map[string]*tracked
	wg       sync.WaitGroup
}

// newPromptSender returns a sender for the UsageFlow server behind a WebSocket URL, or nil
// when the key is not a paired one: consent belongs to a paired developer.
func newPromptSender(serverURL, key string) *promptSender {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" || !strings.HasPrefix(key, "uf_codex_") {
		return nil
	}
	scheme := map[string]string{"wss": "https", "ws": "http"}[u.Scheme]
	if scheme == "" {
		return nil
	}
	return &promptSender{
		endpoint: scheme + "://" + u.Host + "/api/v1/intent/runtime",
		key:      key,
		sessions: map[string]*tracked{},
		http: &http.Client{
			Timeout: timeout,
			// A redirect would resend the prompt and the key somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Active asks UsageFlow whether prompts may be sent. Any doubt is no.
func (s *promptSender) Active() bool {
	if s == nil {
		return false
	}
	s.check.Lock()
	defer s.check.Unlock()
	if time.Now().Before(s.expires) {
		return s.active
	}
	var reply struct {
		Active bool `json:"active"`
	}
	status := s.do(http.MethodGet, s.endpoint, nil, &reply)
	s.active, s.expires = status == http.StatusOK && reply.Active, time.Now().Add(activeFor)
	return s.active
}

func (s *promptSender) do(method, endpoint string, body []byte, out any) int {
	req, err := http.NewRequest(method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header.Set("x-usage-key", s.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.http.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if out != nil && json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(out) != nil {
		return 0
	}
	return res.StatusCode
}

// turnStart is the part of a turn/start request that says who wrote it.
type turnStart struct {
	Input []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"input"`
	Trigger string          `json:"turnTrigger"`
	Parent  string          `json:"parentTurnId"`
	Schema  json.RawMessage `json:"outputSchema"`
	Tool    json.RawMessage `json:"toolOutput"`
}

// Text Codex puts in a turn as if a person typed it. /init is one of them.
var synthetic = []string{
	"[Request interrupted",
	"This session is being continued",
	"CRITICAL: Respond with TEXT ONLY",
	"Caveat:",
	"Generate a file named AGENTS.md that serves as a contributor guide",
	"Generate a concise, single-line task title",
}

func absent(v json.RawMessage) bool { return len(v) == 0 || string(v) == "null" }

// typedPrompt returns the text of a turn a person typed, and false when unsure.
func typedPrompt(params json.RawMessage) (string, bool) {
	var turn turnStart
	if json.Unmarshal(params, &turn) != nil || turn.Trigger != "user" || turn.Parent != "" ||
		!absent(turn.Schema) || !absent(turn.Tool) || len(turn.Input) != 1 || turn.Input[0].Type != "text" {
		return "", false
	}
	text := strings.TrimSpace(turn.Input[0].Text)
	if text == "" || strings.HasPrefix(text, "<") {
		return "", false
	}
	for _, prefix := range synthetic {
		if strings.HasPrefix(text, prefix) {
			return "", false
		}
	}
	return text, true
}

// offer sends, in the background, the first turn of a new thread if a person
// typed it. The caller decides that the thread is new and the turn its first.
func (s *promptSender) offer(thread string, params json.RawMessage) {
	if s == nil || !sessionID.MatchString(thread) {
		return
	}
	if !s.open(thread, "codex") {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { _ = recover() }() // never take the bridge down
		defer s.close(thread)
		if !s.Active() {
			return
		}
		if text, ok := typedPrompt(params); ok {
			s.send(thread, "codex", text)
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
}

// open registers a look at a request before it starts, so that a turn ending
// meanwhile is not missed. It is false once the session's prompt was sent.
func (s *promptSender) open(session, client string) bool {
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
func (s *promptSender) close(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.sessions[session]; t != nil {
		if t.offers--; t.offers <= 0 && !t.claimed {
			delete(s.sessions, session)
		}
	}
}

// claim marks a session as handled. It is never given back: no retries.
func (s *promptSender) claim(session, client string) bool {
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

func (s *promptSender) send(session, client, text string) {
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
			s.turnEnded(session)
		}
	case http.StatusForbidden:
		s.check.Lock()
		s.active, s.expires = false, time.Now().Add(activeFor)
		s.check.Unlock()
	}
}

// waiting reports a session whose first turn has not been signalled yet.
func (s *promptSender) waiting(session string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.sessions[session]
	return t != nil && !t.signalled
}

// turnEnded tells UsageFlow, once and without any text, that the first
// turn of a session with a held prompt is over. It does not block.
func (s *promptSender) turnEnded(session string) {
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
	client := t.client
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		body, err := json.Marshal(map[string]string{"sessionId": session, "client": client})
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
func (s *promptSender) Wait() {
	if s != nil {
		s.wg.Wait()
	}
}

// WaitFor gives sends in flight up to d to finish before the program exits.
func (s *promptSender) WaitFor(d time.Duration) {
	done := make(chan struct{})
	go func() { s.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}
