package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

// decidingSocket answers a reservation the way Ledger does for a workflow that
// routes planning and implementation.
type decidingSocket struct {
	mu   sync.Mutex
	sent []map[string]any
	rule string // a usage rule's model; it beats intent, as in Ledger
	kind string // the rule's action type
}

func (d *decidingSocket) SendAsync(m *socket.UsageFlowSocketMessage) (*socket.UsageFlowSocketResponse, error) {
	data, _ := json.Marshal(m.Payload)
	var p map[string]any
	_ = json.Unmarshal(data, &p)
	d.mu.Lock()
	d.sent = append(d.sent, p)
	d.mu.Unlock()
	reply := map[string]any{}
	intentLabel, _ := p["metadata"].(map[string]any)["body"].(map[string]any)["intent"].(string)
	if model := map[string]string{"planning": "claude-fable-5-2", "implementation": "claude-opus-5-6"}[intentLabel]; model != "" && m.Type == "request_for_allocation" {
		reply["vibePolicy"] = map[string]any{"tierIndex": -1, "intent": intentLabel,
			"action": map[string]any{"type": "ROUTE_MODEL", "params": map[string]any{"model": model}}}
	}
	if d.rule != "" && m.Type == "request_for_allocation" {
		reply["vibePolicy"] = map[string]any{"tierIndex": 0,
			"action": map[string]any{"type": d.kind, "params": map[string]any{"model": d.rule}}}
	}
	return &socket.UsageFlowSocketResponse{Type: "success", Payload: reply}, nil
}
func (d *decidingSocket) Send(*socket.UsageFlowSocketMessage) error { return nil }

func (d *decidingSocket) settledModel() any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sent[len(d.sent)-1]["metadata"].(map[string]any)["model"]
}

type routing struct {
	t        *testing.T
	gw       *httptest.Server
	handler  *gateway
	socket   *decidingSocket
	mu       sync.Mutex
	upstream []string
	asked    []string // prompts sent for a label
	refusal  int      // the status a refused model answers
}

// newRouting wires a gateway to a fake Ledger and Anthropic. label maps a
// prompt to the intent Ledger answers with; "" makes the call fail.
func newRouting(t *testing.T, status string, label map[string]string, refuse string) *routing {
	r := &routing{t: t, socket: &decidingSocket{}, refusal: http.StatusBadRequest}
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet:
			if req.URL.Query().Get("workflow") != "wf" {
				t.Errorf("workflow not named: %s", req.URL)
			}
			_, _ = io.WriteString(w, status)
		case strings.HasSuffix(req.URL.Path, "/classify"):
			var in struct{ Prompt string }
			_ = json.NewDecoder(req.Body).Decode(&in)
			r.mu.Lock()
			r.asked = append(r.asked, in.Prompt)
			r.mu.Unlock()
			if label[in.Prompt] == "" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.WriteString(w, `{"intent":"`+label[in.Prompt]+`"}`)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(ledger.Close)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.upstream = append(r.upstream, string(b))
		r.mu.Unlock()
		if refuse != "" && strings.Contains(string(b), `"model":"`+refuse+`"`) {
			w.WriteHeader(r.refusal)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	r.handler = newGateway(u, "tok", policyClient{transport: r.socket, identity: "i", workflow: "wf"}, http.DefaultTransport, nil)
	r.handler.prompts = intent.New("ws"+strings.TrimPrefix(ledger.URL, "http")+"/ws", "uf_codex_test")
	r.handler.prompts.SetWorkflow("wf")
	r.handler.prompts.Active()
	r.gw = httptest.NewServer(r.handler)
	t.Cleanup(r.gw.Close)
	return r
}

// send posts a main-thread request and returns what reached Anthropic last.
func (r *routing) send(messages string, header ...string) (sent string, status int) {
	body := `{"model":"claude-sonnet-5-6","tools":[{"name":"Read"}],"messages":[` + messages + `]}`
	req, _ := http.NewRequest(http.MethodPost, r.gw.URL+"/tok/v1/messages", strings.NewReader(body))
	for k, v := range map[string]string{"User-Agent": "claude-cli/2.1.358 (external, cli)", "X-App": "cli", "X-Claude-Code-Session-Id": "s1"} {
		req.Header.Set(k, v)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	r.handler.prompts.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.upstream[len(r.upstream)-1], res.StatusCode
}

func model(body string) string {
	var m struct{ Model string }
	_ = json.Unmarshal([]byte(body), &m)
	return m.Model
}

func user(text string) string { return `{"role":"user","content":` + quote(text) + `}` }
func answer(blocks string) string {
	return `{"role":"assistant","content":[` + blocks + `]}`
}
func result(id string, isError bool) string {
	e := "false"
	if isError {
		e = "true"
	}
	return `{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":` + e + `,"content":"ok"}]}`
}
func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

const (
	routingOn = `{"active":true,"followUps":true,"routing":true}`
	text      = `{"type":"text","text":"done"}`
	readCall  = `{"type":"tool_use","id":"t1","name":"Read","input":{}}`
	planCall  = `{"type":"tool_use","id":"p1","name":"ExitPlanMode","input":{}}`
)

func TestIntentChoosesTheModel(t *testing.T) {
	r := newRouting(t, routingOn, map[string]string{
		"design the cache": "planning", "now build it": "implementation", "continue": "unknown", "write tests": "testing"}, "")
	history := user("design the cache")
	expect := func(messages, want string) {
		t.Helper()
		sent, _ := r.send(messages)
		if model(sent) != want {
			t.Fatalf("model %s, want %s", model(sent), want)
		}
		if got := r.socket.settledModel(); got != want {
			t.Fatalf("metered %v, want %s", got, want)
		}
	}
	expect(history, "claude-fable-5-2")
	expect(history, "claude-fable-5-2") // a retry is not labelled again
	history += "," + answer(readCall) + "," + result("t1", false)
	expect(history, "claude-fable-5-2") // the tool loop keeps the label
	history += "," + answer(text) + "," + user("now build it")
	expect(history, "claude-opus-5-6")
	history += "," + answer(text) + "," + user("continue")
	expect(history, "claude-opus-5-6") // nothing new to say
	history += "," + answer(text) + "," + user("write tests")
	expect(history, "claude-sonnet-5-6") // no rule for testing
	if got := strings.Join(r.asked, "|"); got != "design the cache|now build it|continue|write tests" {
		t.Fatalf("labelled %q", got)
	}
}

func TestApprovedPlanIsImplemented(t *testing.T) {
	r := newRouting(t, routingOn, map[string]string{"design the cache": "planning"}, "")
	history := user("design the cache")
	r.send(history)
	history += "," + answer(planCall)
	if sent, _ := r.send(history + "," + result("p1", true)); model(sent) != "claude-fable-5-2" {
		t.Fatalf("a rejected plan is still planning, got %s", model(sent))
	}
	history += "," + result("p1", false)
	if sent, _ := r.send(history); model(sent) != "claude-opus-5-6" {
		t.Fatalf("got %s", model(sent))
	}
	history += "," + answer(readCall) + "," + result("t1", false)
	if sent, _ := r.send(history); model(sent) != "claude-opus-5-6" {
		t.Fatalf("got %s", model(sent))
	}
}

func TestFailedLabelKeepsTheRequestedModel(t *testing.T) {
	r := newRouting(t, routingOn, map[string]string{"design the cache": "planning"}, "")
	r.send(user("design the cache"))
	sent, status := r.send(user("design the cache") + "," + answer(text) + "," + user("unlabelled"))
	if status != 200 || model(sent) != "claude-sonnet-5-6" {
		t.Fatalf("%d %s", status, model(sent))
	}
}

func TestSideRequestsAreNotRouted(t *testing.T) {
	r := newRouting(t, routingOn, map[string]string{"design the cache": "planning"}, "")
	r.send(user("design the cache"))
	for _, h := range [][]string{{"X-Claude-Code-Agent-Id", "a1"}, {"X-Claude-Code-Compaction", "auto"}, {"X-Claude-Code-Request-Class", "background"}} {
		if sent, _ := r.send(user("design the cache"), h...); model(sent) != "claude-sonnet-5-6" {
			t.Fatalf("%v routed to %s", h, model(sent))
		}
	}
}

// A workflow without rules, and a Ledger that predates routing, change nothing.
func TestNoRulesLeaveRequestsByteForByte(t *testing.T) {
	for _, status := range []string{`{"active":true,"followUps":true,"routing":false}`, `{"active":true,"followUps":true}`} {
		r := newRouting(t, status, map[string]string{"a <b> & c": "planning"}, "")
		sent, _ := r.send(user("a <b> & c"))
		if want := `{"model":"claude-sonnet-5-6","tools":[{"name":"Read"}],"messages":[` + user("a <b> & c") + `]}`; sent != want {
			t.Fatalf("changed: %s", sent)
		}
		if len(r.asked) != 0 {
			t.Fatalf("asked for %v", r.asked)
		}
	}
}

func TestRefusedRouteFallsBackToTheRequestedModel(t *testing.T) {
	// 429 is what Anthropic answers when a plan does not include the model.
	for _, code := range []int{400, 403, 404, 429, 529} {
		r := newRouting(t, routingOn, map[string]string{"design the cache": "planning"}, "claude-fable-5-2")
		r.refusal = code
		sent, status := r.send(user("design the cache"))
		if status != 200 || model(sent) != "claude-sonnet-5-6" || len(r.upstream) != 2 {
			t.Fatalf("%d: %d %s after %d calls", code, status, model(sent), len(r.upstream))
		}
		if got := r.socket.settledModel(); got != "claude-sonnet-5-6" {
			t.Fatalf("metered %v", got)
		}
		// The refused model is not tried again for a while.
		r.send(user("design the cache") + "," + answer(readCall) + "," + result("t1", false))
		if len(r.upstream) != 3 {
			t.Fatalf("%d: %d calls", code, len(r.upstream))
		}
	}
}

func TestRouteNeverLeavesClaude(t *testing.T) {
	if _, ok := routeModel([]byte(`{"model":"claude-sonnet-5-6"}`), "gpt-5"); ok {
		t.Fatal("routed to another provider")
	}
}

func (r *routing) rule(kind, model string) { r.socket.kind, r.socket.rule = kind, model }

const haiku = "claude-haiku-4-5-20251001"

func TestUsageRuleSwitchesTheModel(t *testing.T) {
	for _, kind := range []string{"ROUTE_MODEL", "DEGRADE"} {
		// With no intent rules, and without session intent at all.
		for _, intentOn := range []bool{true, false} {
			r := newRouting(t, `{"active":true,"followUps":true}`, nil, "")
			if !intentOn {
				r.handler.prompts = nil
			}
			r.rule(kind, haiku)
			body := user("fix it")
			sent, status := r.send(body)
			r.handler.prompts.Wait()
			if status != 200 || model(sent) != haiku || !strings.Contains(sent, body) {
				t.Fatalf("%s %v: %d %s", kind, intentOn, status, sent)
			}
			if got := r.socket.settledModel(); got != haiku {
				t.Fatalf("metered %v", got)
			}
		}
	}
}

// Sub-agents and side calls spend the same budget, so a rule moves them too.
func TestUsageRuleAppliesToEveryRequest(t *testing.T) {
	r := newRouting(t, routingOn, nil, "")
	r.rule("ROUTE_MODEL", haiku)
	if sent, _ := r.send(user("look around"), "X-Claude-Code-Agent-Id", "a1"); model(sent) != haiku {
		t.Fatalf("sub-agent on %s", model(sent))
	}
}

func TestUsageRuleBeatsIntent(t *testing.T) {
	r := newRouting(t, routingOn, map[string]string{"build it": "implementation"}, "")
	if sent, _ := r.send(user("build it")); model(sent) != "claude-opus-5-6" {
		t.Fatalf("under the limit: %s", model(sent))
	}
	r.rule("ROUTE_MODEL", haiku)
	if sent, _ := r.send(user("build it") + "," + answer(readCall) + "," + result("t1", false)); model(sent) != haiku {
		t.Fatalf("over the limit: %s", model(sent))
	}
}

// Waiting out a busy model must not lift a limit; a model that cannot take the
// request at all must not break the session.
func TestRefusedRuleModel(t *testing.T) {
	for code, want := range map[int]string{429: haiku, 529: haiku, 400: "claude-sonnet-5-6", 403: "claude-sonnet-5-6", 404: "claude-sonnet-5-6"} {
		r := newRouting(t, routingOn, nil, haiku)
		r.rule("ROUTE_MODEL", haiku)
		r.refusal = code
		sent, status := r.send(user("fix it"))
		if model(sent) != want || (want == haiku) != (status == code) {
			t.Fatalf("%d: %d %s", code, status, model(sent))
		}
		// The rule is tried again on the next request, never set aside.
		calls := len(r.upstream)
		r.send(user("fix it"))
		if model(r.upstream[calls]) != haiku {
			t.Fatalf("%d: rule skipped, sent %s", code, model(r.upstream[calls]))
		}
	}
}

// The body Claude Code writes for a newer model, moved to Haiku.
func TestOlderModelGetsSettingsItTakes(t *testing.T) {
	body := `{"model":"claude-sonnet-5-6","max_tokens":128000,"thinking":{"type":"adaptive"},` +
		`"context_management":{"edits":[]},"output_config":{"effort":"medium"},` +
		`"messages":[{"role":"user","content":"a <b>"},{"role":"system","content":"note","output_config":{"effort":"low"}}]}`
	sent, ok := routeModel([]byte(body), haiku)
	want := `{"max_tokens":64000,"messages":[{"content":"a <b>","role":"user"},{"content":"note","role":"user"}],"model":"` + haiku + `"}`
	if !ok || string(sent) != want {
		t.Fatalf("%s", sent)
	}
	// Other output settings stay, and a newer model gets the request unchanged.
	sent, _ = routeModel([]byte(`{"output_config":{"effort":"max","format":{"type":"json_schema"}}}`), haiku)
	if !strings.Contains(string(sent), `"output_config":{"format":{"type":"json_schema"}}`) {
		t.Fatalf("%s", sent)
	}
	sent, _ = routeModel([]byte(body), "claude-opus-5-6")
	for _, kept := range []string{`"effort":"medium"`, `"adaptive"`, `128000`, `"role":"system"`} {
		if !strings.Contains(string(sent), kept) {
			t.Fatalf("lost %s: %s", kept, sent)
		}
	}
}

// Haiku is told its tools up front, not partway through the conversation.
func TestOlderModelGetsToolChangesInTheToolList(t *testing.T) {
	body := `{"tools":[{"name":"Read"},{"name":"Old"},{"name":"Later","defer_loading":true},{"name":"Never","defer_loading":true}],` +
		`"messages":[{"role":"user","content":"go"},{"role":"system","content":[` +
		`{"type":"tool_addition","tool":{"type":"tool_reference","name":"Later"}},` +
		`{"type":"tool_removal","tool":{"type":"tool_reference","name":"Old"}},` +
		`{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"New"}}}]},` +
		`{"role":"system","content":[{"type":"text","text":"x <y>"}]}]}`
	sent, ok := routeModel([]byte(body), haiku)
	want := `{"messages":[{"content":"go","role":"user"},{"content":[{"type":"text","text":"x <y>"}],"role":"user"}],` +
		`"model":"` + haiku + `","tools":[{"name":"Read"},{"name":"Later"},{"name":"New"}]}`
	if !ok || string(sent) != want {
		t.Fatalf("%s", sent)
	}
}
