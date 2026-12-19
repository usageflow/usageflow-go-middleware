package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

// Tests the actual UsageFlow SDK transport against a local mock service. No credentials or external calls.
func TestUsageFlowSocketWire(t *testing.T) {
	t.Setenv("USAGEFLOW_DISABLE_WS", "0")
	messages := make(chan socket.UsageFlowSocketMessage, 4)
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-usage-key") != "test-key" {
			http.Error(w, "bad key", 401)
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			var m socket.UsageFlowSocketMessage
			if ws.ReadJSON(&m) != nil {
				return
			}
			messages <- m
			if m.Type == "request_for_allocation" {
				if ws.WriteJSON(socket.UsageFlowSocketResponse{Type: "ok", ReplyTo: m.ID, Payload: map[string]any{"allocationId": "mock-allocation"}}) != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()
	manager := socket.NewUsageFlowSocketManagerWithURL("test-key", "ws"+strings.TrimPrefix(srv.URL, "http"), 1)
	defer manager.Destroy()
	if !manager.IsConnected() {
		t.Fatal("SDK did not establish local WebSocket connection")
	}
	p := policyClient{transport: manager, identity: "test", workflow: "codex", reserveTokens: 100, hold: time.Minute}
	a, err := p.reserve(intent{Model: "gpt-test"})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "mock-allocation" {
		t.Fatal(a.ID)
	}
	if err = p.settle(a, tokens{Input: 2, Output: 1, Total: 3}, "completed"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"request_for_allocation", "use_allocation"} {
		select {
		case m := <-messages:
			if m.Type != want {
				t.Fatalf("got %s, want %s", m.Type, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing wire message", want)
		}
	}
}
