package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
)

const maxRequestBody = 64 << 20

type reserver interface {
	reserve(model string, shape requestShape) (*allocation, error)
	settle(a *allocation, u usage, status string)
}

// gateway is a loopback Anthropic-compatible reverse proxy. Claude Code is pointed at
// http://127.0.0.1:PORT/<token> through ANTHROPIC_BASE_URL, so the credential Claude Code already
// holds is forwarded untouched. The token only keeps other local processes from spending the
// user's UsageFlow allocation. Nothing about prompts, tools or credentials is logged.
type gateway struct {
	token string
	pol   reserver
	proxy *httputil.ReverseProxy
	log   *log.Logger
}

func (g *gateway) logf(format string, args ...any) {
	if g.log != nil {
		g.log.Printf(format, args...)
	}
}

type allocKey struct{}

func newGateway(upstream *url.URL, token string, pol reserver, rt http.RoundTripper, logger *log.Logger) *gateway {
	g := &gateway{token: token, pol: pol, log: logger}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.URL.Path = singleJoin(upstream.Path, pr.In.URL.Path)
			pr.Out.URL.RawPath = ""
			pr.Out.Host = upstream.Host
			if _, ok := pr.In.Context().Value(allocKey{}).(*allocation); ok {
				// Let the transport negotiate gzip and decode it, so usage stays readable.
				pr.Out.Header.Del("Accept-Encoding")
			}
		},
		FlushInterval: -1, // stream SSE incrementally
		Transport:     rt,
		ModifyResponse: func(resp *http.Response) error {
			if a, ok := resp.Request.Context().Value(allocKey{}).(*allocation); ok {
				g.logf("upstream %d for %s", resp.StatusCode, a.Model)
				resp.Body = newMeter(resp.Body, resp, func(u usage, status string) {
					g.logf("settle model=%s status=%s input=%d output=%d cache_create=%d cache_read=%d", a.Model, status, u.Input, u.Output, u.CacheCreate, u.CacheRead)
					g.pol.settle(a, u, status)
				})
			} else {
				g.logf("upstream %d %s %s (not metered)", resp.StatusCode, resp.Request.Method, resp.Request.URL.Path)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if a, ok := r.Context().Value(allocKey{}).(*allocation); ok {
				g.logf("upstream error for %s: %v", a.Model, err)
				g.pol.settle(a, usage{}, "upstream_error")
			} else {
				g.logf("upstream error %s %s: %v", r.Method, r.URL.Path, err)
			}
			if r.Context().Err() != nil {
				return // client went away
			}
			writeError(w, http.StatusBadGateway, "api_error", "UsageFlow could not reach the upstream model API")
		},
	}
	return g
}

func singleJoin(a, b string) string {
	return strings.TrimSuffix(a, "/") + "/" + strings.TrimPrefix(b, "/")
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := "/" + g.token
	if r.Header.Get("Origin") != "" || !(r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/")) ||
		subtle.ConstantTimeCompare([]byte(r.URL.Path[:len(prefix)]), []byte(prefix)) != 1 {
		g.logf("rejected %s %s: missing gateway token in path", r.Method, r.URL.Path[:min(len(r.URL.Path), 12)])
		writeError(w, http.StatusUnauthorized, "authentication_error", "not a UsageFlow gateway request")
		return
	}
	r.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
	if r.URL.Path == "" {
		r.URL.Path = "/"
	}
	g.logf("request %s %s", r.Method, r.URL.Path)
	if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		req := parseRequestInfo(body)
		a, err := g.pol.reserve(req.Model, requestShape{Effort: req.Effort, ThinkingType: req.Thinking, ThinkingBudget: req.ThinkingBudget})
		g.logf("reserve model=%q effort=%q thinking=%q budget=%d fields=%v err=%v", req.Model, req.Effort, req.Thinking, req.ThinkingBudget, req.Fields, err)
		if err != nil {
			// Fail closed: nothing is forwarded to Anthropic without a hold.
			if err == errDenied {
				writeError(w, http.StatusForbidden, "permission_error", "UsageFlow policy denied this request. Check the Console.")
			} else {
				writeError(w, http.StatusServiceUnavailable, "api_error", "UsageFlow policy check unavailable: "+err.Error())
			}
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r = r.WithContext(context.WithValue(r.Context(), allocKey{}, a))
	}
	g.proxy.ServeHTTP(w, r)
}

// meter passes the body through unchanged and extracts token usage from it.
type meter struct {
	rc      io.ReadCloser
	done    func(usage, string)
	sse     bool
	ok      bool
	line    []byte
	skip    bool
	json    bytes.Buffer
	u       usage
	stopped bool
	once    sync.Once
}

func newMeter(rc io.ReadCloser, resp *http.Response, done func(usage, string)) *meter {
	return &meter{rc: rc, done: done, ok: resp.StatusCode/100 == 2,
		sse: strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")}
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.rc.Read(p)
	if n > 0 {
		m.feed(p[:n])
	}
	if err == io.EOF {
		m.finish(true)
	}
	return n, err
}

func (m *meter) Close() error {
	m.finish(false)
	return m.rc.Close()
}

func (m *meter) finish(complete bool) {
	m.once.Do(func() {
		status := "ok"
		switch {
		case !m.ok:
			status = "error"
		case !complete && !m.stopped:
			status = "aborted"
		}
		if !m.sse && m.json.Len() > 0 {
			m.parse(m.json.Bytes())
		}
		m.done(m.u, status)
	})
}

type usageBody struct {
	Input       int64 `json:"input_tokens"`
	Output      int64 `json:"output_tokens"`
	CacheCreate int64 `json:"cache_creation_input_tokens"`
	CacheRead   int64 `json:"cache_read_input_tokens"`
}

func (m *meter) take(b usageBody) {
	if b.Input > 0 {
		m.u.Input = b.Input
	}
	if b.Output > 0 {
		m.u.Output = b.Output // cumulative in message_delta
	}
	if b.CacheCreate > 0 {
		m.u.CacheCreate = b.CacheCreate
	}
	if b.CacheRead > 0 {
		m.u.CacheRead = b.CacheRead
	}
}

func (m *meter) parse(data []byte) {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Usage usageBody `json:"usage"`
		} `json:"message"`
		Usage usageBody `json:"usage"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	if ev.Type == "message_stop" {
		m.stopped = true
	}
	m.take(ev.Message.Usage) // message_start, or a non-streaming message has Usage at top level
	m.take(ev.Usage)
}

func (m *meter) feed(b []byte) {
	if !m.sse {
		if m.json.Len() < 4<<20 {
			m.json.Write(b)
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if !m.skip {
				if len(m.line)+len(b) > 1<<20 {
					m.skip, m.line = true, nil
				} else {
					m.line = append(m.line, b...)
				}
			}
			return
		}
		if !m.skip {
			m.line = append(m.line, b[:i]...)
			if d, ok := bytes.CutPrefix(bytes.TrimRight(m.line, "\r"), []byte("data:")); ok {
				m.parse(bytes.TrimSpace(d))
			}
		}
		m.line, m.skip, b = m.line[:0], false, b[i+1:]
	}
}

// requestInfo is what the gateway reports to UsageFlow about a request. It is limited to the
// model and reasoning settings; no prompt, message, system text or tool content is read.
type requestInfo struct {
	Model          string
	Effort         string   // output_config.effort (or reasoning_effort) when the client sets one
	Thinking       string   // "enabled", "adaptive", "disabled" as sent, empty when absent
	ThinkingBudget int64    // thinking.budget_tokens
	Fields         []string // top-level field names only, to see what the client sends
}

func parseRequestInfo(body []byte) requestInfo {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil {
		return requestInfo{}
	}
	var r requestInfo
	for k := range raw {
		r.Fields = append(r.Fields, k)
	}
	sort.Strings(r.Fields)
	_ = json.Unmarshal(raw["model"], &r.Model)
	var oc struct {
		Effort string `json:"effort"`
	}
	if json.Unmarshal(raw["output_config"], &oc) == nil {
		r.Effort = oc.Effort
	}
	if r.Effort == "" {
		_ = json.Unmarshal(raw["reasoning_effort"], &r.Effort)
	}
	var th struct {
		Type   string `json:"type"`
		Budget int64  `json:"budget_tokens"`
	}
	if json.Unmarshal(raw["thinking"], &th) == nil {
		r.Thinking, r.ThinkingBudget = th.Type, th.Budget
	}
	return r
}
