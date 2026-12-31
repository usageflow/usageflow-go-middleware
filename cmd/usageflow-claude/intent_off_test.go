package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

type recorder struct {
	sent []*socket.UsageFlowSocketMessage
}

func (r *recorder) SendAsync(m *socket.UsageFlowSocketMessage) (*socket.UsageFlowSocketResponse, error) {
	r.sent = append(r.sent, m)
	return &socket.UsageFlowSocketResponse{Type: "ok"}, nil
}
func (r *recorder) Send(m *socket.UsageFlowSocketMessage) error {
	r.sent = append(r.sent, m)
	return nil
}

// With session intent off, UsageFlow gets no session id and the provider gets the
// request as it was. With it on, the reservation and settlement carry ids only.
func TestSessionIdsGoToUsageFlowOnlyWhileIntentIsOn(t *testing.T) {
	const body = `{"model":"claude-x","tools":[{}],"messages":[{"role":"user","content":"HUMAN fix the bug"}]}`
	for name, on := range map[string]bool{"off": false, "on": true} {
		t.Run(name, func(t *testing.T) {
			ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"active":true}`)
			}))
			defer ledger.Close()
			var forwarded string
			var hint string
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				forwarded, hint = string(b), r.Header.Get("X-Claude-Code-Prompt-Id")
				_, _ = io.WriteString(w, `{}`)
			}))
			defer up.Close()
			u, _ := url.Parse(up.URL)
			transport := &recorder{}
			handler := newGateway(u, "tok", policyClient{transport: transport, identity: "i", workflow: "w"}, http.DefaultTransport, nil)
			if on {
				handler.prompts = intent.New("ws"+strings.TrimPrefix(ledger.URL, "http")+"/ws", "uf_codex_test")
			}
			gw := httptest.NewServer(handler)
			defer gw.Close()
			req, _ := http.NewRequest(http.MethodPost, gw.URL+"/tok/v1/messages", strings.NewReader(body))
			req.Header.Set("X-Claude-Code-Session-Id", "sess-1")
			req.Header.Set("X-Claude-Code-Prompt-Id", "prompt-1")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			handler.prompts.Wait()
			if forwarded != body || hint != "prompt-1" {
				t.Fatalf("request changed: %q, hint header %q", forwarded, hint)
			}
			if len(transport.sent) != 2 {
				t.Fatalf("sent %d messages, want a reservation and a settlement", len(transport.sent))
			}
			for _, m := range transport.sent {
				meta := m.Payload.(map[string]any)["metadata"].(map[string]any)
				if _, ok := meta["agentTelemetry"]; ok != on {
					t.Fatalf("%s: agentTelemetry present=%v, want %v", m.Type, ok, on)
				}
			}
		})
	}
}
