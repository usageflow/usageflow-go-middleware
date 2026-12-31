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
)

// Claude Code's own title reaches UsageFlow with the end of the turn, whichever
// request comes first, and the client gets every answer unchanged.
func TestSessionTitleIsSentWithTurnComplete(t *testing.T) {
	title := "event: content_block_delta\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"{\""}}` + "\n\n" +
		"event: content_block_delta\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"title\": \"Missing intent in session rows\"}"}}` + "\n\n"
	titleRequest := `{"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}},` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"<session>\nHUMAN fix it\n</session>"}]}]}`
	prompt := `{"tools":[{}],"messages":[{"role":"user","content":"HUMAN fix it"}]}`
	for name, order := range map[string][]string{"title first": {titleRequest, prompt}, "prompt first": {prompt, titleRequest}} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			var sent map[string]string
			ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"active":true}`)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				path := strings.TrimPrefix(r.URL.Path, "/api/v1/intent/")
				calls = append(calls, path)
				if path == "turn-complete" {
					_ = json.NewDecoder(r.Body).Decode(&sent)
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer ledger.Close()
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "json_schema") {
					_, _ = io.WriteString(w, title)
				} else {
					_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
				}
			}))
			defer up.Close()
			u, _ := url.Parse(up.URL)
			handler := newGateway(u, "tok", &fakePolicy{}, http.DefaultTransport, nil)
			handler.prompts = intent.New("ws"+strings.TrimPrefix(ledger.URL, "http")+"/ws", "uf_codex_test")
			gw := httptest.NewServer(handler)
			defer gw.Close()

			for _, body := range order {
				req, _ := http.NewRequest(http.MethodPost, gw.URL+"/tok/v1/messages", strings.NewReader(body))
				for k, v := range map[string]string{"User-Agent": "claude-cli/2.1.358 (external, cli)", "X-App": "cli", "X-Claude-Code-Session-Id": "s1"} {
					req.Header.Set(k, v)
				}
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				got, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if body == titleRequest && string(got) != title {
					t.Fatal("answer changed")
				}
				handler.prompts.Wait()
			}
			mu.Lock()
			defer mu.Unlock()
			// A turn that ends before the title is read is signalled twice.
			if calls[0] != "runtime" || sent["claudeTitle"] != "Missing intent in session rows" || sent["sessionId"] != "s1" {
				t.Fatalf("calls %v, sent %v", calls, sent)
			}
		})
	}
}
