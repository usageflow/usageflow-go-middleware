package intent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func agentStream(description, prompt string) []string {
	input, _ := json.Marshal(map[string]string{"description": description, "prompt": prompt})
	half := len(input) / 2
	delta := func(s []byte) string {
		b, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 1,
			"delta": map[string]string{"type": "input_json_delta", "partial_json": string(s)}})
		return string(b)
	}
	return []string{
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"Agent","input":{}}}`,
		delta(input[:half]), delta(input[half:]),
		`{"type":"content_block_stop","index":1}`,
	}
}

func childBody(prompt string) []byte {
	b, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]string{"type": "text", "text": "<system-reminder>x</system-reminder>"},
		map[string]string{"type": "text", "text": prompt},
	}}}})
	return b
}

func TestSubAgentDescriptions(t *testing.T) {
	for _, consent := range []bool{true, false} {
		var mu sync.Mutex
		var sent []map[string]string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]bool{"active": true, "followUps": consent})
				return
			}
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if strings.HasSuffix(r.URL.Path, "/intent/agent") {
				mu.Lock()
				sent = append(sent, in)
				mu.Unlock()
			}
		}))
		s := New("ws"+strings.TrimPrefix(server.URL, "http"), "uf_codex_x")

		header := func(agent, parent string) http.Header {
			h := http.Header{}
			h.Set("X-Claude-Code-Session-Id", "sess")
			if agent != "" {
				h.Set("X-Claude-Code-Agent-Id", agent)
			}
			if parent != "" {
				h.Set("X-Claude-Code-Parent-Agent-Id", parent)
			}
			return h
		}
		start := func(parent, description, prompt string) {
			r := s.Spawns(header(parent, ""))
			for _, ev := range agentStream(description, prompt) {
				r.Event([]byte(ev))
			}
		}
		start("", "Coordinate check", "coordinate it")
		start("", "Other job", "do the other thing")
		s.Child(header("aaaaaaaa", ""), childBody("something else")) // no match
		s.Child(header("bbbbbbbb", ""), childBody("coordinate it"))
		s.Wait()
		s.Child(header("bbbbbbbb", ""), childBody("coordinate it")) // once only
		start("bbbbbbbb", "Say  hello\nonce", "say hello")
		s.Child(header("cccccccc", "bbbbbbbb"), childBody("say hello"))
		s.Wait()
		server.Close()

		if !consent {
			if len(sent) != 0 {
				t.Fatalf("sent without consent: %v", sent)
			}
			continue
		}
		if len(sent) != 2 || sent[0]["agentId"] != "bbbbbbbb" || sent[0]["description"] != "Coordinate check" ||
			sent[1]["agentId"] != "cccccccc" || sent[1]["description"] != "Say hello once" {
			t.Fatalf("sent %v", sent)
		}
		for _, in := range sent {
			if _, ok := in["prompt"]; ok {
				t.Fatal("prompt was sent")
			}
		}
	}
}
