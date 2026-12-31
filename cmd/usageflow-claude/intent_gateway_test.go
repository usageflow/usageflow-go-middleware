package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
)

// The gateway sends the prompt of an allowed request, and only of an allowed one.
func TestGatewayOffersThePromptOfAllowedRequestsOnly(t *testing.T) {
	const body = `{"model":"claude-x","tools":[{}],"messages":[{"role":"user","content":"HUMAN fix the bug"}]}`
	for _, tc := range []struct {
		name   string
		active bool
		deny   error
		want   int32
	}{
		{"active", true, nil, 1}, {"inactive", false, nil, 0}, {"denied", true, errDenied, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					w.WriteHeader(http.StatusAccepted)
					return
				}
				_, _ = io.WriteString(w, map[bool]string{true: `{"active":true}`, false: `{"active":false}`}[tc.active])
			}))
			defer ledger.Close()
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
			defer up.Close()
			u, _ := url.Parse(up.URL)
			var logs bytes.Buffer
			handler := newGateway(u, "tok", &fakePolicy{deny: tc.deny}, http.DefaultTransport, log.New(&logs, "", 0))
			handler.prompts = intent.New("ws"+strings.TrimPrefix(ledger.URL, "http")+"/ws", "uf_codex_test")
			gw := httptest.NewServer(handler)
			defer gw.Close()
			req, _ := http.NewRequest(http.MethodPost, gw.URL+"/tok/v1/messages", strings.NewReader(body))
			for k, v := range map[string]string{"User-Agent": "claude-cli/2.1.358 (external, cli)", "X-App": "cli", "X-Claude-Code-Session-Id": "s1"} {
				req.Header.Set(k, v)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			handler.prompts.Wait()
			if posts.Load() != tc.want || strings.Contains(logs.String(), "HUMAN") {
				t.Fatalf("posts %d, want %d (or the prompt was logged)", posts.Load(), tc.want)
			}
		})
	}
}
