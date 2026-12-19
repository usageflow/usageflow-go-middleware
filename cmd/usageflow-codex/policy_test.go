package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

type fakeSocket struct {
	request, settle *socket.UsageFlowSocketMessage
	response        *socket.UsageFlowSocketResponse
	err             error
}

func (f *fakeSocket) SendAsync(m *socket.UsageFlowSocketMessage) (*socket.UsageFlowSocketResponse, error) {
	f.request = m
	return f.response, f.err
}
func (f *fakeSocket) Send(m *socket.UsageFlowSocketMessage) error { f.settle = m; return nil }
func testPolicy(f *fakeSocket) policyClient {
	return policyClient{transport: f, identity: "local-dev", workflow: "codex-poc", reserveTokens: 10000, hold: 30 * time.Minute}
}
func testCatalog() []modelInfo {
	var out []modelInfo
	_ = json.Unmarshal([]byte(`[{"model":"gpt-fast","defaultReasoningEffort":"low","supportedReasoningEfforts":[{"reasoningEffort":"low"}]},{"model":"gpt-big","defaultReasoningEffort":"high","supportedReasoningEfforts":[{"reasoningEffort":"high"}]}]`), &out)
	return out
}
func TestReserveApplySettle(t *testing.T) {
	f := &fakeSocket{response: &socket.UsageFlowSocketResponse{Type: "ok", Payload: map[string]any{"allocationId": "server-id", "vibePolicy": map[string]any{"policyId": "policy-1", "action": map[string]any{"type": "DEGRADE", "params": map[string]any{"model": "gpt-fast"}}}}}}
	p := testPolicy(f)
	quota := 78
	a, err := p.reserve(intent{Model: "gpt-big", Effort: "high", Plan: "plus", Quota: &quota})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "server-id" || f.request.Type != "request_for_allocation" {
		t.Fatal("reservation was not correlated")
	}
	payload := f.request.Payload.(map[string]any)
	if payload["alias"] != "local-dev" || payload["amount"] != float64(10000) {
		t.Fatal("invalid reservation")
	}
	md := payload["allocationMetadata"].(map[string]any)
	if md["workflowId"] != "codex-poc" || md["model"] != "gpt-big" {
		t.Fatal("missing workflow/model")
	}
	body := payload["metadata"].(map[string]any)["body"].(map[string]any)
	if body["quotaUsedPercent"] != 78 {
		t.Fatal("missing quota metadata")
	}
	if err = a.apply(testCatalog()); err != nil {
		t.Fatal(err)
	}
	if a.Effective.Model != "gpt-fast" || a.Effective.Effort != "low" {
		t.Fatal(a.Effective)
	}
	if err = p.settle(a, tokens{Input: 10, Output: 5, Total: 15}, "completed"); err != nil {
		t.Fatal(err)
	}
	if f.settle.Type != "use_allocation" {
		t.Fatal(f.settle)
	}
	s := f.settle.Payload.(map[string]any)
	if s["allocationId"] != "server-id" || s["amount"] != int64(15) {
		t.Fatal(s)
	}
	if s["metadata"].(map[string]any)["model"] != "gpt-fast" {
		t.Fatal("incorrect effective model")
	}
	bytes, _ := json.Marshal(f.settle)
	if strings.Contains(string(bytes), "apiKey") || strings.Contains(string(bytes), "promptText") {
		t.Fatal("unexpected secrets")
	}
}
func TestRejectAndTransportFailure(t *testing.T) {
	for _, tc := range []struct {
		socket fakeSocket
		want   string
	}{
		{fakeSocket{response: &socket.UsageFlowSocketResponse{Type: "error", Error: "denied"}}, "UsageFlow denied the reservation; check the Console"},
		{fakeSocket{err: errors.New("WebSocket request timeout")}, "UsageFlow reservation timed out waiting for a WebSocket reply"},
		{fakeSocket{err: errors.New("WebSocket not connected")}, "UsageFlow WebSocket disconnected before the reservation could be sent"},
		{fakeSocket{err: errors.New("failed to send message: private network detail")}, "UsageFlow WebSocket could not send the reservation"},
		{fakeSocket{err: errors.New("private network detail")}, "UsageFlow reservation unavailable (transport error)"},
		{fakeSocket{response: &socket.UsageFlowSocketResponse{Type: "unexpected"}}, "UsageFlow response did not confirm an allocation"},
	} {
		allocation, err := testPolicy(&tc.socket).reserve(intent{Model: "gpt-big"})
		if allocation != nil || err == nil || err.Error() != tc.want {
			t.Fatalf("expected rejected allocation with %q, got %v, %v", tc.want, allocation, err)
		}
	}
}
func TestAllowWithoutPolicy(t *testing.T) {
	f := &fakeSocket{response: &socket.UsageFlowSocketResponse{Type: "ok"}}
	a, err := testPolicy(f).reserve(intent{Model: "gpt-big", Effort: "high"})
	if err != nil || a.ID == "" {
		t.Fatal(err)
	}
	if a.apply(nil) != nil || a.Effective.Model != "gpt-big" {
		t.Fatal("should preserve request")
	}
}
func TestUnsupportedTransform(t *testing.T) {
	for _, params := range []string{`{"model":"claude-opus"}`, `{"model":"gpt-fast","effort":"high"}`, `{"maxTokens":1}`, `{"provider":"anthropic"}`} {
		var d policyDecision
		_ = json.Unmarshal([]byte(`{"action":{"type":"DEGRADE","params":`+params+`}}`), &d)
		a := allocation{Requested: intent{Model: "gpt-big", Effort: "high"}, Decision: &d}
		if a.apply(testCatalog()) == nil {
			t.Fatal("unsupported transform allowed", params)
		}
	}
}
func TestTokenDelta(t *testing.T) {
	base := tokens{Input: 40, Output: 5, Total: 45}
	d, ok := (tokens{Input: 100, Output: 20, Total: 120}).delta(base)
	if !ok || d.Total != 75 || d.Input != 60 || d.Output != 15 {
		t.Fatal(d, ok)
	}
	if _, ok := base.delta(tokens{Total: 100}); ok {
		t.Fatal("counter reset must not be settled")
	}
}
func TestServerURL(t *testing.T) {
	for _, v := range []string{"wss://api.usageflow.io/ws", "ws://127.0.0.1:1234/ws"} {
		if !allowedServer(v) {
			t.Fatal(v)
		}
	}
	for _, v := range []string{"ws://example.com/ws", "https://example.com/ws", "wss://key@example.com/ws"} {
		if allowedServer(v) {
			t.Fatal(v)
		}
	}
}
