package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
)

// Only the answer that ends the first turn tells UsageFlow, and the client gets
// every answer unchanged.
func TestTurnCompleteFollowsTheLastAnswer(t *testing.T) {
	stream := func(stop string) string {
		return "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":1}}` + "\n\n" +
			"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	}
	var mu sync.Mutex
	var calls []string
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"active":true}`)
			return
		}
		mu.Lock()
		calls = append(calls, strings.TrimPrefix(r.URL.Path, "/api/v1/intent/"))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer ledger.Close()
	answer := ""
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, answer)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	handler := newGateway(u, "tok", &fakePolicy{}, http.DefaultTransport, nil)
	handler.prompts = intent.New("ws"+strings.TrimPrefix(ledger.URL, "http")+"/ws", "uf_codex_test")
	gw := httptest.NewServer(handler)
	defer gw.Close()

	send := func(body, stop string, agent bool) int {
		answer = stream(stop)
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/tok/v1/messages", strings.NewReader(body))
		for k, v := range map[string]string{"User-Agent": "claude-cli/2.1.358 (external, cli)", "X-App": "cli", "X-Claude-Code-Session-Id": "s1"} {
			req.Header.Set(k, v)
		}
		if agent {
			req.Header.Set("X-Claude-Code-Agent-Id", "a1")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(got) != answer {
			t.Fatal("answer changed")
		}
		handler.prompts.Wait()
		mu.Lock()
		defer mu.Unlock()
		return len(calls)
	}
	first := `{"tools":[{}],"messages":[{"role":"user","content":"HUMAN fix it"}]}`
	more := `{"tools":[{}],"messages":[{"role":"user","content":"HUMAN fix it"},{"role":"assistant","content":"."},{"role":"user","content":"."}]}`
	if n := send(first, "tool_use", false); n != 1 {
		t.Fatalf("after the first answer: %d calls", n)
	}
	if n := send(more, "end_turn", true); n != 1 {
		t.Fatal("a subagent ended the turn")
	}
	if n := send(more, "pause_turn", false); n != 1 {
		t.Fatal("a paused turn is not over")
	}
	if n := send(more, "end_turn", false); n != 2 || calls[1] != "turn-complete" {
		t.Fatalf("after end_turn: %v", calls)
	}
	if n := send(more, "end_turn", false); n != 2 {
		t.Fatal("signalled twice")
	}
}
