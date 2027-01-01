package main

// Release gate. The Console's Tools page is empty whenever this CLI stops
// sending toolTelemetry, which happened once: the CLI was copied into this
// repository without it. Do not delete, skip or weaken this test.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

// A whole turn, from turn/start to the settlement Ledger gets.
func TestToolActivityIsReported(t *testing.T) {
	t.Setenv("USAGEFLOW_TOOL_ACTIVITY", "")
	h := newRouteHarness(t, &routeServer{})
	h.usage.response = &socket.UsageFlowSocketResponse{Type: "ok", Payload: map[string]any{"allocationId": "a"}}
	raw := `{"id":"turn","method":"turn/start","params":{"threadId":"t1","input":[{"type":"text","text":"secret-prompt"}]}}`
	var r rpc
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	if err := h.b.handleTurn(r, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{
		`{"id":"turn","result":{"turn":{"id":"v"}}}`,
		`{"method":"item/started","params":{"threadId":"t1","turnId":"v","item":{"type":"commandExecution","id":"call_1","command":"secret-command","cwd":"secret-path","status":"inProgress"}}}`,
		`{"method":"item/completed","params":{"threadId":"t1","turnId":"v","item":{"type":"commandExecution","id":"call_1","command":"secret-command","aggregatedOutput":"secret-output","status":"completed","exitCode":0,"durationMs":12}}}`,
		`{"method":"thread/tokenUsage/updated","params":{"threadId":"t1","turnId":"v","tokenUsage":{"total":{"totalTokens":1}}}}`,
		`{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"v","status":"completed"}}}`,
	} {
		feed(t, h.b, event)
	}
	if h.usage.settle == nil {
		t.Fatal("no settlement reached Ledger")
	}
	data, err := json.Marshal(h.usage.settle.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Metadata struct {
			ToolTelemetry *turnTools `json:"toolTelemetry"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	got := out.Metadata.ToolTelemetry
	if got == nil {
		t.Fatal("the settlement has no toolTelemetry: the Console will show no tools")
	}
	if len(got.Calls) != 1 || got.Calls[0].Name != "exec_command" || len(got.Results) != 1 || got.Results[0].ID != "call_1" {
		t.Errorf("tool activity: %s", data)
	}
	for _, secret := range []string{"secret-prompt", "secret-command", "secret-path", "secret-output"} {
		if strings.Contains(string(data), secret) {
			t.Errorf("%s left the machine", secret)
		}
	}
}
