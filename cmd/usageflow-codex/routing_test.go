package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	sessionintent "github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

// routeServer is UsageFlow's intent endpoint. It labels a prompt by its first word.
type routeServer struct {
	mu                          sync.Mutex
	routing, followUps, failing bool
	classified                  []string
}

func (s *routeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]bool{"active": true, "followUps": s.followUps, "routing": s.routing})
		return
	}
	var post struct{ Prompt string }
	_ = json.NewDecoder(r.Body).Decode(&post)
	s.classified = append(s.classified, post.Prompt)
	if s.failing {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	label, _, _ := strings.Cut(post.Prompt, " ")
	_ = json.NewEncoder(w).Encode(map[string]string{"intent": label})
}

// fakeCodex answers the bridge's private calls and records the forwarded turns.
type fakeCodex struct {
	b     *bridge
	turns []map[string]json.RawMessage
}

func (f *fakeCodex) Write(data []byte) (int, error) {
	m := object(bytes.TrimSpace(data))
	results := map[string]string{
		"account/read":            `{"account":{"type":"chatgpt","planType":"pro"},"requiresOpenaiAuth":true}`,
		"account/rateLimits/read": `{}`,
		"model/list":              `{"data":[{"model":"gpt-mine","supportedReasoningEfforts":[{"reasoningEffort":"high"}]},{"model":"gpt-impl","defaultReasoningEffort":"low","supportedReasoningEfforts":[{"reasoningEffort":"low"}]},{"model":"gpt-small","supportedReasoningEfforts":[{"reasoningEffort":"high"}]}]}`,
	}
	if method := rawString(m["method"]); method == "turn/start" {
		f.turns = append(f.turns, object(m["params"]))
	} else if result := results[method]; result != "" {
		_, _ = f.b.processUpstream([]byte(`{"id":` + string(m["id"]) + `,"result":` + result + `}`))
	}
	return len(data), nil
}

type routeHarness struct {
	t       *testing.T
	b       *bridge
	codex   *fakeCodex
	usage   *fakeSocket
	server  *routeServer
	logs    *bytes.Buffer
	notices []string
	turn    int
}

func newRouteHarness(t *testing.T, server *routeServer) *routeHarness {
	t.Helper()
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	h := &routeHarness{t: t, server: server, codex: &fakeCodex{}, logs: &bytes.Buffer{}, usage: &fakeSocket{}}
	h.b = newBridge(context.Background(), nil, h.codex, testPolicy(h.usage), log.New(h.logs, "", 0))
	h.codex.b = h.b
	h.b.notify = func(data []byte) error {
		h.notices = append(h.notices, rawString(object(object(data)["params"])["message"]))
		return nil
	}
	h.b.router = sessionintent.New("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", "uf_codex_test")
	h.b.router.SetWorkflow("w")
	h.b.router.Active()
	h.b.observeClient(rpc{Method: "initialize", Params: []byte(`{"clientInfo":{"name":"codex-tui"}}`)})
	h.b.observeClient(rpc{ID: []byte("1"), Method: "thread/start", Params: []byte(userStart)})
	h.b.clientRequests["1"] = "thread/start"
	feed(t, h.b, `{"id":1,"result":{"thread":`+userThread+`,"model":"gpt-mine","modelProvider":"openai","reasoningEffort":"high"}}`)
	return h
}

// send runs one turn and returns the model and effort Codex was asked for.
// params are the extra turn/start fields; decision is the server's.
func (h *routeHarness) send(prompt, params string, decision map[string]any) (string, string) {
	h.t.Helper()
	payload := map[string]any{"allocationId": "a"}
	if decision != nil {
		payload["vibePolicy"] = decision
	}
	h.usage.response = &socket.UsageFlowSocketResponse{Type: "ok", Payload: payload}
	text, _ := json.Marshal(prompt)
	h.turn++
	id := `"turn-` + string(rune('a'+h.turn)) + `"`
	raw := `{"id":` + id + `,"method":"turn/start","params":{"threadId":"t1","turnTrigger":"user",` + params + `"input":[{"type":"text","text":` + string(text) + `}]}}`
	var r rpc
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		h.t.Fatal(err)
	}
	before := len(h.codex.turns)
	if err := h.b.handleTurn(r, []byte(raw)); err != nil || len(h.codex.turns) != before+1 {
		h.t.Fatalf("turn not forwarded: %v %s", err, h.logs)
	}
	forwarded := h.codex.turns[before]
	feed(h.t, h.b, `{"id":`+id+`,"result":{"turn":{"id":"v"}}}`)
	feed(h.t, h.b, `{"method":"thread/tokenUsage/updated","params":{"threadId":"t1","turnId":"v","tokenUsage":{"total":{"totalTokens":1}}}}`)
	feed(h.t, h.b, `{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"v","status":"completed"}}}`)
	return rawString(forwarded["model"]), rawString(forwarded["effort"])
}

func (h *routeHarness) settledBody() map[string]any {
	return h.usage.settle.Payload.(map[string]any)["metadata"].(map[string]any)["body"].(map[string]any)
}

func (h *routeHarness) settledModel() any {
	return h.usage.settle.Payload.(map[string]any)["metadata"].(map[string]any)["model"]
}

func intentRoute(label, model string) map[string]any {
	return map[string]any{"policyId": "p", "tierIndex": -1, "intent": label, "action": map[string]any{"type": "ROUTE_MODEL", "params": map[string]any{"model": model}}}
}

const mine = `"model":"gpt-mine","effort":"high",`

func TestIntentRoutesAndReturns(t *testing.T) {
	h := newRouteHarness(t, &routeServer{routing: true, followUps: true})
	model, effort := h.send("implementation SECRET", mine, intentRoute("implementation", "gpt-impl"))
	if model != "gpt-impl" || effort != "low" || h.settledModel() != "gpt-impl" || h.settledBody()["intent"] != "implementation" {
		t.Fatalf("not routed: %s %s %v", model, effort, h.settledBody())
	}
	if len(h.notices) != 1 || h.notices[0] != "UsageFlow · gpt-impl · implementation, instead of gpt-mine" {
		t.Fatalf("notices %q", h.notices)
	}
	// A client that names no model must still get the developer's model back.
	if model, effort = h.send("testing it", "", nil); model != "gpt-mine" || effort != "high" {
		t.Fatalf("stayed routed: %s %s", model, effort)
	}
	if strings.Contains(h.logs.String(), "SECRET") {
		t.Fatal("prompt logged")
	}
}

func TestUsageRuleWins(t *testing.T) {
	h := newRouteHarness(t, &routeServer{routing: true})
	rule := map[string]any{"policyId": "p", "tierIndex": 0, "action": map[string]any{"type": "ROUTE_MODEL", "params": map[string]any{"model": "gpt-small"}}}
	if model, _ := h.send("implementation", mine, rule); model != "gpt-small" {
		t.Fatal(model)
	}
}

func TestUnavailableIntentModelRunsRequested(t *testing.T) {
	h := newRouteHarness(t, &routeServer{routing: true})
	model, effort := h.send("planning", mine, intentRoute("planning", "claude-opus"))
	if model != "" && model != "gpt-mine" || effort != "" && effort != "high" || h.settledModel() != "gpt-mine" || len(h.notices) != 0 {
		t.Fatalf("%s %s %v %q", model, effort, h.settledModel(), h.notices)
	}
}

func TestClassifyFailureAndNoRules(t *testing.T) {
	for _, server := range []*routeServer{{routing: true, failing: true}, {routing: false}} {
		h := newRouteHarness(t, server)
		if model, _ := h.send("implementation", mine, nil); model != "gpt-mine" || h.settledBody()["intent"] != nil {
			t.Fatal(model, h.settledBody())
		}
		if !server.routing && len(server.classified) != 0 {
			t.Fatal("classified without intent rules")
		}
	}
}

func TestLabelsAcrossTurns(t *testing.T) {
	server := &routeServer{routing: true, followUps: true}
	h := newRouteHarness(t, server)
	step := func(prompt string, want any) {
		t.Helper()
		h.send(prompt, mine, nil)
		if got := h.settledBody()["intent"]; got != want {
			t.Fatalf("%q: intent %v, want %v", prompt, got, want)
		}
	}
	step("planning", "planning")
	step("unknown yes", "planning")           // a follow-up that says nothing new
	step("<environment_context>", "planning") // nobody typed this
	step(implementPlan, "implementation")
	if len(server.classified) != 2 {
		t.Fatal(server.classified)
	}
}

func TestFollowUpsNeedConsent(t *testing.T) {
	server := &routeServer{routing: true}
	h := newRouteHarness(t, server)
	h.send("planning", mine, nil)
	h.send("testing", mine, nil)
	if len(server.classified) != 1 || h.settledBody()["intent"] != nil {
		t.Fatal(server.classified, h.settledBody())
	}
}

func TestSideThreadsAreNotLabelled(t *testing.T) {
	server := &routeServer{routing: true}
	h := newRouteHarness(t, server)
	h.b.threads["t1"].Side = true
	h.send("implementation", mine, nil)
	if len(server.classified) != 0 {
		t.Fatal(server.classified)
	}
}

func TestEchoKeepsTheDevelopersModel(t *testing.T) {
	h := newRouteHarness(t, &routeServer{routing: true})
	echo := []byte(`{"method":"thread/settings/updated","params":{"threadId":"t1","threadSettings":{"model":"gpt-impl","effort":"low","cwd":"/x","collaborationMode":{"mode":"default","settings":{"model":"gpt-impl","reasoning_effort":"low"}}}}}`)
	if !bytes.Equal(h.b.restore(echo), echo) {
		t.Fatal("changed without routing")
	}
	h.send("implementation", mine, intentRoute("implementation", "gpt-impl"))
	got := string(h.b.restore(echo))
	if strings.Contains(got, "gpt-impl") || strings.Contains(got, `"low"`) || !strings.Contains(got, `"cwd":"/x"`) {
		t.Fatal(got)
	}
	// Once the developer picks that model, its echo is theirs.
	h.b.observeClient(rpc{Method: "thread/settings/update", Params: []byte(`{"threadId":"t1","model":"gpt-impl"}`)})
	if !bytes.Equal(h.b.restore(echo), echo) {
		t.Fatal("rewrote the developer's own choice")
	}
}
