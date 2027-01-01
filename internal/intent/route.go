package intent

// Some workflows choose the model by what a prompt asks for. The label has to be
// known before the request is sent, so here, and only for those workflows, the
// request waits for it. Any failure leaves the request on the model it asked for.

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// RoutingNotice is added at startup when the workflow picks models by intent.
const RoutingNotice = "UsageFlow: this workflow picks the model by what you ask for. Each prompt you type is labelled before it is sent, which makes that request wait for up to a few seconds."

const (
	unknown = "unknown"
	// classifyWait is a little longer than UsageFlow's own limit for the call.
	classifyWait = 3500 * time.Millisecond
)

// SetWorkflow names the workflow to ask about. Call it before the first use.
func (s *Sender) SetWorkflow(id string) {
	if s != nil {
		s.workflow = id
	}
}

func (s *Sender) statusURL() string {
	if s.workflow == "" {
		return s.endpoint
	}
	return s.endpoint + "?workflow=" + url.QueryEscape(s.workflow)
}

// Routing says whether the workflow picks models by intent. It never blocks: a
// stale answer is used while a fresh one is fetched.
func (s *Sender) Routing() bool {
	if s == nil {
		return false
	}
	if time.Now().UnixNano() >= s.staleAt.Load() && s.refreshing.CompareAndSwap(false, true) {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.refreshing.Store(false)
			s.Active()
		}()
	}
	return s.routes.Load()
}

// Route returns the intent that applies to a Claude Code request, or "" to leave
// the request as it is. A new prompt is labelled now; the requests that follow
// from it keep its label. Sub-agents and side calls are never labelled.
func (s *Sender) Route(h http.Header, body []byte) (label string) {
	if !s.Routing() {
		return ""
	}
	defer func() {
		if recover() != nil { // never take the gateway down
			label = ""
		}
	}()
	session, ok := claudeMain(h, body)
	if !ok {
		return ""
	}
	if planApproved(body) {
		return s.setIntent(session, "implementation")
	}
	id, text, index, followUp := "", "", 0, false
	if id, text, ok = Extract(h, body); !ok {
		id, text, index, ok = ExtractFollowUp(h, body)
		followUp = ok
	}
	if !ok || id != session {
		return s.intentOf(session)
	}
	if followUp && !s.followUpsAllowed() {
		// Not ours to read, and the last label may no longer fit.
		return s.setIntent(session, "")
	}
	sum := sha256.Sum256([]byte(text))
	key := session + "\x00" + strconv.Itoa(index) + "\x00" + string(sum[:])
	s.mu.Lock()
	seen, done := s.labelled[key]
	s.mu.Unlock()
	if done { // a retry of the same request
		return seen
	}
	label = s.relabel(session, text, followUp)
	s.mu.Lock()
	if len(s.labelled) < maxSessions {
		s.labelled[key] = label
	}
	s.mu.Unlock()
	return label
}

// RouteTyped is Route for a caller that already knows that a person typed text.
func (s *Sender) RouteTyped(session, text string, followUp bool) string {
	if !s.Routing() {
		return ""
	}
	if followUp && !s.followUpsAllowed() {
		return s.setIntent(session, "")
	}
	return s.relabel(session, text, followUp)
}

// Current is the label a session carries into a turn nobody typed.
func (s *Sender) Current(session string) string {
	if !s.Routing() {
		return ""
	}
	return s.intentOf(session)
}

// Implement records that the person approved a plan.
func (s *Sender) Implement(session string) string {
	if !s.Routing() {
		return ""
	}
	return s.setIntent(session, "implementation")
}

func (s *Sender) relabel(session, text string, followUp bool) string {
	got, ok := s.classify(truncate(text), followUp)
	switch {
	case !ok:
		return s.setIntent(session, "")
	case got == unknown: // "continue", "yes": the work has not changed
		return s.intentOf(session)
	}
	return s.setIntent(session, got)
}

func (s *Sender) classify(text string, followUp bool) (string, bool) {
	body, err := json.Marshal(struct {
		Prompt   string `json:"prompt"`
		FollowUp bool   `json:"followUp,omitempty"`
	}{text, followUp})
	if err != nil {
		return "", false
	}
	var reply struct {
		Intent string `json:"intent"`
	}
	client := *s.http
	client.Timeout = classifyWait
	status := s.doWith(&client, http.MethodPost, strings.TrimSuffix(s.endpoint, "runtime")+"classify", body, &reply)
	return reply.Intent, status == http.StatusOK && reply.Intent != ""
}

func (s *Sender) intentOf(session string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.intents[session]
}

func (s *Sender) setIntent(session, label string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if label == "" {
		delete(s.intents, session)
	} else if _, known := s.intents[session]; known || len(s.intents) < maxSessions {
		s.intents[session] = label
	}
	return label
}

// planApproved reports a request that carries the person's approval of a plan.
// From here on the work is implementation, though nothing new was typed.
func planApproved(body []byte) bool {
	var req request
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	type block struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Name    string `json:"name"`
		Use     string `json:"tool_use_id"`
		IsError bool   `json:"is_error"`
	}
	last := -1
	for i, m := range req.Messages {
		if m.Role == "assistant" {
			last = i
		}
	}
	if last < 0 {
		return false
	}
	var blocks []block
	_ = json.Unmarshal(req.Messages[last].Content, &blocks)
	plan := ""
	for _, b := range blocks {
		if b.Type == "tool_use" && b.Name == "ExitPlanMode" {
			plan = b.ID
		}
	}
	for _, m := range req.Messages[last+1:] {
		var results []block
		_ = json.Unmarshal(m.Content, &results)
		for _, b := range results {
			if plan != "" && b.Type == "tool_result" && b.Use == plan {
				return !b.IsError
			}
		}
	}
	return false
}
