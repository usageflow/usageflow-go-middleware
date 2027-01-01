package main

// Release gate. The Console's Tools page is empty whenever this CLI stops
// sending toolTelemetry, which happened once: the CLI was copied into this
// repository without it. Do not delete, skip or weaken these tests.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

type ledgerSocket struct {
	mu      sync.Mutex
	settled []string // use_allocation payloads, as sent
}

func (l *ledgerSocket) SendAsync(m *socket.UsageFlowSocketMessage) (*socket.UsageFlowSocketResponse, error) {
	if m.Type == "use_allocation" {
		data, err := json.Marshal(m.Payload)
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		l.settled = append(l.settled, string(data))
		l.mu.Unlock()
	}
	return &socket.UsageFlowSocketResponse{Type: "success", Payload: map[string]any{}}, nil
}
func (l *ledgerSocket) Send(*socket.UsageFlowSocketMessage) error { return nil }

type reportedTool struct{ ID, Name string }

type reported struct {
	Source         string
	AvailableNames []string
	Calls, Results []reportedTool
}

// runRequest sends one request through the real gateway and returns the raw
// settlement that Ledger would get.
func runRequest(t *testing.T, contentType, request, answer string) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, answer)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	ledger := &ledgerSocket{}
	gw := httptest.NewServer(newGateway(u, "tok", policyClient{transport: ledger, identity: "i", workflow: "w"}, http.DefaultTransport, nil))
	defer gw.Close()
	res, err := http.Post(gw.URL+"/tok/v1/messages", "application/json", strings.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != answer {
		t.Fatalf("collecting tool activity changed the answer: %q", body)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		ledger.mu.Lock()
		n := len(ledger.settled)
		ledger.mu.Unlock()
		if n == 1 {
			return ledger.settled[0]
		}
	}
	t.Fatal("no settlement reached Ledger")
	return ""
}

func telemetry(t *testing.T, settlement string) *reported {
	t.Helper()
	var out struct {
		Metadata struct {
			ToolTelemetry *reported `json:"toolTelemetry"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(settlement), &out); err != nil {
		t.Fatal(err)
	}
	return out.Metadata.ToolTelemetry
}

const toolRequest = `{"model":"claude-sonnet-5-6","tools":[{"name":"Read"},{"name":"Bash"}],"messages":[` +
	`{"role":"user","content":"secret-prompt"},` +
	`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_first","name":"Read","input":{"file_path":"secret-path"}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_first","content":"secret-output"}]}]}`

func TestToolActivityIsReported(t *testing.T) {
	answers := map[string]struct{ contentType, body string }{
		"streamed": {"text/event-stream", "" +
			`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":3}}}` + "\n\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_next","name":"Bash","input":{}}}` + "\n\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"secret-command\"}"}}` + "\n\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}` + "\n\n" +
			`data: {"type":"message_stop"}` + "\n\n"},
		"whole": {"application/json", `{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_next","name":"Bash","input":{"command":"secret-command"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":5}}`},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			t.Setenv("USAGEFLOW_TOOL_ACTIVITY", "")
			settlement := runRequest(t, answer.contentType, toolRequest, answer.body)
			got := telemetry(t, settlement)
			if got == nil {
				t.Fatal("the settlement has no toolTelemetry: the Console will show no tools")
			}
			if got.Source != "proxy" || strings.Join(got.AvailableNames, ",") != "Read,Bash" {
				t.Errorf("offered tools: %+v", got)
			}
			if len(got.Calls) != 1 || got.Calls[0] != (reportedTool{"toolu_next", "Bash"}) {
				t.Errorf("calls: %+v", got.Calls)
			}
			if len(got.Results) != 1 || got.Results[0].ID != "toolu_first" {
				t.Errorf("results: %+v", got.Results)
			}
			for _, secret := range []string{"secret-prompt", "secret-path", "secret-output", "secret-command"} {
				if strings.Contains(settlement, secret) {
					t.Errorf("%s left the machine", secret)
				}
			}
		})
	}
}

func TestToolActivityCanBeTurnedOff(t *testing.T) {
	t.Setenv("USAGEFLOW_TOOL_ACTIVITY", "0")
	if got := telemetry(t, runRequest(t, "application/json", toolRequest, `{}`)); got != nil {
		t.Errorf("collected although turned off: %+v", got)
	}
}
