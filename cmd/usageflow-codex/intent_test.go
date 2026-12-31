package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

type fakeIntent struct {
	mu     sync.Mutex
	active bool
	posts  []map[string]string
	turns  int
}

func (f *fakeIntent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]bool{"active": f.active})
		return
	}
	var post map[string]string
	_ = json.NewDecoder(r.Body).Decode(&post)
	if strings.HasSuffix(r.URL.Path, "/turn-complete") {
		if post["prompt"] == "" && post["client"] == "codex" {
			f.turns++
		}
	} else {
		f.posts = append(f.posts, post)
	}
	w.WriteHeader(http.StatusAccepted)
}

func intentBridge(t *testing.T, f *fakeIntent) (*bridge, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	logs := &bytes.Buffer{}
	b := newBridge(context.Background(), nil, io.Discard, testPolicy(&fakeSocket{response: &socket.UsageFlowSocketResponse{Type: "ok", Payload: map[string]any{}}}), log.New(logs, "", 0))
	b.prompts = newPromptSender("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", "uf_codex_test")
	return b, logs
}

// startThread replays what the Codex 0.179 TUI and app-server exchange.
func startThread(t *testing.T, b *bridge, client, method, params, result string) {
	t.Helper()
	b.observeClient(rpc{ID: []byte("0"), Method: "initialize", Params: []byte(`{"clientInfo":{"name":"` + client + `"}}`)})
	b.clientRequests["1"] = method
	b.observeClient(rpc{ID: []byte("1"), Method: method, Params: []byte(params)})
	feed(t, b, `{"id":1,"result":{"thread":`+result+`,"model":"m","modelProvider":"openai"}}`)
}

const (
	userStart   = `{"threadSource":"user","ephemeral":false}`
	userThread  = `{"id":"t1","threadSource":"user","forkedFromId":null,"parentThreadId":null}`
	typedParams = `{"threadId":"t1","turnTrigger":"user","input":[{"type":"text","text":"HUMAN fix the bug","text_elements":[]}]}`
)

func TestOnlyAFirstTypedTurnIsOffered(t *testing.T) {
	cases := []struct {
		name, client, method, start, thread, turn string
		want                                      int
	}{
		{"first typed turn", "codex-tui", "thread/start", userStart, userThread, typedParams, 1},
		{"another client", "codex_exec", "thread/start", userStart, userThread, typedParams, 0},
		{"title thread", "codex-tui", "thread/start", `{"threadSource":"thread_title","ephemeral":true}`, `{"id":"t1","threadSource":"thread_title"}`, typedParams, 0},
		{"no source", "codex-tui", "thread/start", `{}`, `{"id":"t1"}`, typedParams, 0},
		{"resume", "codex-tui", "thread/resume", userStart, userThread, typedParams, 0},
		{"fork", "codex-tui", "thread/fork", userStart, userThread, typedParams, 0},
		{"no trigger", "codex-tui", "thread/start", userStart, userThread, strings.Replace(typedParams, `"turnTrigger":"user",`, "", 1), 0},
		{"structured", "codex-tui", "thread/start", userStart, userThread, strings.Replace(typedParams, "{", `{"outputSchema":{"type":"object"},`, 1), 0},
		{"init", "codex-tui", "thread/start", userStart, userThread, strings.Replace(typedParams, "HUMAN fix the bug", "Generate a file named AGENTS.md that serves as a contributor guide for this repository.", 1), 0},
		{"attachment", "codex-tui", "thread/start", userStart, userThread, strings.Replace(typedParams, "}]}", `},{"type":"localImage","path":"/x"}]}`, 1), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeIntent{active: true}
			b, _ := intentBridge(t, f)
			startThread(t, b, tc.client, tc.method, tc.start, tc.thread)
			th := b.threads["t1"]
			if th == nil {
				t.Fatal("thread not tracked")
			}
			first := th.Fresh
			th.Fresh = false // as handleTurn does
			if first {
				b.prompts.offer("t1", []byte(tc.turn))
			}
			b.prompts.Wait()
			if len(f.posts) != tc.want {
				t.Fatalf("posts %d, want %d", len(f.posts), tc.want)
			}
			if tc.want == 1 && (f.posts[0]["sessionId"] != "t1" || f.posts[0]["client"] != "codex" || f.posts[0]["prompt"] != "HUMAN fix the bug") {
				t.Fatal("wrong fields")
			}
		})
	}
}

func TestInactiveSendsNothing(t *testing.T) {
	f := &fakeIntent{}
	b, logs := intentBridge(t, f)
	b.prompts.offer("t1", []byte(typedParams))
	b.prompts.Wait()
	if len(f.posts) != 0 || strings.Contains(logs.String(), "HUMAN") {
		t.Fatal("sent or logged while inactive")
	}
}

func TestSentOncePerThreadAndTruncated(t *testing.T) {
	f := &fakeIntent{active: true}
	b, _ := intentBridge(t, f)
	long := strings.Replace(typedParams, "HUMAN fix the bug", strings.Repeat("é", maxPrompt), 1)
	b.prompts.offer("t1", []byte(long))
	b.prompts.Wait()
	b.prompts.offer("t1", []byte(typedParams))
	b.prompts.Wait()
	if len(f.posts) != 1 || len(f.posts[0]["prompt"]) != maxPrompt {
		t.Fatal("want one truncated post")
	}
}

func TestTurnCompletedSignalsOnce(t *testing.T) {
	for _, status := range []string{"completed", "failed", "interrupted"} {
		f := &fakeIntent{active: true}
		b, _ := intentBridge(t, f)
		done := `{"method":"turn/completed","params":{"threadId":"t1","turn":{"id":"v","status":"` + status + `"}}}`
		feed(t, b, done) // nothing is held yet
		b.prompts.offer("t1", []byte(typedParams))
		feed(t, b, done)
		feed(t, b, done)
		b.prompts.Wait()
		if len(f.posts) != 1 || f.turns != 1 {
			t.Fatalf("%s: posts %d turns %d", status, len(f.posts), f.turns)
		}
	}
}

func TestSessionIdIsReservedOnlyWhenSet(t *testing.T) {
	for _, session := range []string{"", "thread-1"} {
		f := &fakeSocket{response: &socket.UsageFlowSocketResponse{Type: "ok"}}
		a, err := testPolicy(f).reserve(intent{Model: "gpt-big", Session: session})
		if err != nil {
			t.Fatal(err)
		}
		_, ok := a.Payload["metadata"].(map[string]any)["agentTelemetry"]
		if ok != (session != "") {
			t.Fatalf("session %q: agentTelemetry present=%v", session, ok)
		}
	}
}
