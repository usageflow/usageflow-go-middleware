package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakePolicy struct {
	mu      sync.Mutex
	deny    error
	models  []string
	settled []usage
	status  []string
}

func (f *fakePolicy) reserve(m string, _ requestShape) (*allocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models = append(f.models, m)
	if f.deny != nil {
		return nil, f.deny
	}
	return &allocation{ID: "a1", Model: m}, nil
}
func (f *fakePolicy) settle(_ *allocation, u usage, s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled, f.status = append(f.settled, u), append(f.status, s)
}

const sse = "event: message_start\n" +
	`data: {"type":"message_start","message":{"usage":{"input_tokens":25,"cache_read_input_tokens":7,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","usage":{"output_tokens":15}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

func setup(t *testing.T, pol *fakePolicy) (*httptest.Server, *int, *http.Header) {
	t.Helper()
	hits := 0
	var seen http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		seen = r.Header.Clone()
		if r.URL.Path == "/v1/messages" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
			return
		}
		_, _ = io.WriteString(w, `{"input_tokens":3}`)
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	gw := httptest.NewServer(newGateway(u, "tok", pol, http.DefaultTransport, nil))
	t.Cleanup(gw.Close)
	return gw, &hits, &seen
}

func post(t *testing.T, url, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer provider-cred")
	req.Header.Set("anthropic-beta", "x-beta")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestAllowedRequestStreamsAndSettlesUsage(t *testing.T) {
	pol := &fakePolicy{}
	gw, hits, seen := setup(t, pol)
	resp, body := post(t, gw.URL+"/tok/v1/messages", `{"model":"claude-sonnet-5-5","stream":true}`)
	if resp.StatusCode != 200 || body != sse {
		t.Fatalf("response not passed through unchanged: %d", resp.StatusCode)
	}
	if *hits != 1 || pol.models[0] != "claude-sonnet-5-5" {
		t.Fatalf("hits=%d models=%v", *hits, pol.models)
	}
	if (*seen).Get("Authorization") != "Bearer provider-cred" || (*seen).Get("anthropic-beta") != "x-beta" {
		t.Fatal("provider credential and beta headers must be forwarded untouched")
	}
	want := usage{Input: 25, Output: 15, CacheRead: 7}
	if len(pol.settled) != 1 || pol.settled[0] != want || pol.status[0] != "ok" {
		t.Fatalf("settled=%+v status=%v", pol.settled, pol.status)
	}
}

func TestDeniedRequestNeverReachesUpstream(t *testing.T) {
	pol := &fakePolicy{deny: errDenied}
	gw, hits, _ := setup(t, pol)
	resp, body := post(t, gw.URL+"/tok/v1/messages", `{"model":"m"}`)
	if resp.StatusCode != 403 || !strings.Contains(body, `"type":"permission_error"`) {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if *hits != 0 || len(pol.settled) != 0 {
		t.Fatalf("upstream hit=%d settled=%d", *hits, len(pol.settled))
	}
}

func TestPolicyOutageFailsClosed(t *testing.T) {
	pol := &fakePolicy{deny: io.ErrUnexpectedEOF}
	gw, hits, _ := setup(t, pol)
	resp, _ := post(t, gw.URL+"/tok/v1/messages", `{"model":"m"}`)
	if resp.StatusCode != 503 || *hits != 0 {
		t.Fatalf("status=%d hits=%d", resp.StatusCode, *hits)
	}
}

func TestWrongTokenRejected(t *testing.T) {
	pol := &fakePolicy{}
	gw, hits, _ := setup(t, pol)
	for _, p := range []string{"/v1/messages", "/bad/v1/messages", "/to", ""} {
		if resp, _ := post(t, gw.URL+p, `{}`); resp.StatusCode != 401 {
			t.Fatalf("%q: %d", p, resp.StatusCode)
		}
	}
	if *hits != 0 || len(pol.models) != 0 {
		t.Fatal("unauthenticated request reached policy or upstream")
	}
}

func TestOtherRoutesAreNotMetered(t *testing.T) {
	pol := &fakePolicy{}
	gw, hits, _ := setup(t, pol)
	resp, body := post(t, gw.URL+"/tok/v1/messages/count_tokens", `{"model":"m"}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "input_tokens") || *hits != 1 || len(pol.models) != 0 {
		t.Fatalf("count_tokens must pass through unmetered: %d hits=%d", resp.StatusCode, *hits)
	}
}

func TestAbortedStreamSettlesOnce(t *testing.T) {
	pol := &fakePolicy{}
	gw, _, _ := setup(t, pol)
	req, _ := http.NewRequest("POST", gw.URL+"/tok/v1/messages", strings.NewReader(`{"model":"m"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = resp.Body.Read(make([]byte, 8)) // read a little, then cancel
	resp.Body.Close()
	// Closing is racy with the proxy goroutine; settle must have fired exactly once at most.
	pol.mu.Lock()
	defer pol.mu.Unlock()
	if len(pol.settled) > 1 {
		t.Fatalf("settled %d times", len(pol.settled))
	}
}

func TestFindClaudeSkipsItself(t *testing.T) {
	dir := t.TempDir()
	self, _ := os.Executable()
	data, _ := os.ReadFile(self)
	fake := filepath.Join(dir, "claude") // a copy of this test binary, like `go install` would create
	if err := os.WriteFile(fake, data, 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(t.TempDir(), "claude")
	_ = os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+filepath.Dir(real))
	got, err := findClaude("claude")
	if err != nil || got != real {
		t.Fatalf("got %q %v, want %q", got, err, real)
	}
}

func TestParseRequestInfoReadsOnlySettings(t *testing.T) {
	body := `{"model":"claude-sonnet-5-5","max_tokens":8,"messages":[{"role":"user","content":"SECRET PROMPT"}],` +
		`"thinking":{"type":"enabled","budget_tokens":4096},"output_config":{"effort":"high"}}`
	r := parseRequestInfo([]byte(body))
	if r.Model != "claude-sonnet-5-5" || r.Effort != "high" || r.Thinking != "enabled" || r.ThinkingBudget != 4096 {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(strings.Join(r.Fields, ","), "SECRET") {
		t.Fatal("field names only")
	}
	if got := parseRequestInfo([]byte(`not json`)); got.Model != "" {
		t.Fatalf("%+v", got)
	}
}
