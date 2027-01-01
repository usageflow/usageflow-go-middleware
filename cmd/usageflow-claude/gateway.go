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
	"time"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/agentflow"
	"github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
	"github.com/usageflow/usageflow-go-middleware/v2/internal/toolactivity"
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
// What is reported about tools is in tools.go.
//
// Prompts are read only when session intent is on (see internal/intent), which takes both the
// account admin and the developer. With prompts nil the gateway reads no message content.
type gateway struct {
	token string
	pol   reserver
	proxy *httputil.ReverseProxy
	log   *log.Logger

	prompts    *intent.Sender // nil unless session classification is on
	flow       agentflow.Tracker
	stripHints bool // the upstream is not Anthropic and the user did not ask for hint headers
	refused    refusedModels
	status     statusBoard
	tools      toolCollector
}

func (g *gateway) logf(format string, args ...any) {
	if g.log != nil {
		g.log.Printf(format, args...)
	}
}

type allocKey struct{}

func newGateway(upstream *url.URL, token string, pol reserver, rt http.RoundTripper, logger *log.Logger) *gateway {
	g := &gateway{token: token, pol: pol, log: logger, tools: newToolCollector()}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.URL.Path = singleJoin(upstream.Path, pr.In.URL.Path)
			pr.Out.URL.RawPath = ""
			pr.Out.Host = upstream.Host
			if g.stripHints {
				for _, h := range agentflow.HintHeaders {
					pr.Out.Header.Del(h)
				}
			}
			if _, ok := pr.In.Context().Value(allocKey{}).(*allocation); ok {
				// Let the transport negotiate gzip and decode it, so usage stays readable.
				pr.Out.Header.Del("Accept-Encoding")
			}
		},
		FlushInterval: -1, // stream SSE incrementally
		Transport:     routeFallback{rt: rt, logf: g.logf, refused: &g.refused},
		ModifyResponse: func(resp *http.Response) error {
			if a, ok := resp.Request.Context().Value(allocKey{}).(*allocation); ok {
				served := a.served()
				g.logf("upstream %d for %s", resp.StatusCode, served)
				if resp.StatusCode/100 == 2 {
					g.status.set(a)
				}
				m := newMeter(resp.Body, resp, func(u usage, status string) {
					g.logf("settle model=%s status=%s input=%d output=%d cache_create=%d cache_read=%d", served, status, u.Input, u.Output, u.CacheCreate, u.CacheRead)
					g.pol.settle(a, u, status)
				})
				m.spawns = a.Spawns
				m.observeTools(a.Tools)
				if session := a.TurnSession; session != "" {
					m.turnEnded = func() { g.prompts.TurnEnded(session) }
				}
				resp.Body = m
				if a.TitleSession != "" && resp.StatusCode/100 == 2 {
					resp.Body = g.prompts.ReadTitle(a.TitleSession, resp.Body)
				}
			} else {
				g.logf("upstream %d %s %s (not metered)", resp.StatusCode, resp.Request.Method, resp.Request.URL.Path)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if a, ok := r.Context().Value(allocKey{}).(*allocation); ok {
				g.logf("upstream error for %s: %v", a.Model, err)
				if a.Tools != nil {
					a.Tools.Partial = true
				}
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
	if r.Method == http.MethodGet && r.URL.Path == statusPath {
		_, _ = io.WriteString(w, g.status.line(r.URL.Query().Get("session")))
		return
	}
	g.logf("request %s %s", r.Method, r.URL.Path)
	if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		req := parseRequestInfo(body)
		shape := requestShape{Effort: req.Effort, ThinkingType: req.Thinking, ThinkingBudget: req.ThinkingBudget}
		if g.prompts != nil {
			// Ids only. It is how the Console matches a request to its session's intent.
			shape.Flow = g.flow.Claude(r.Header, body)
			// Before the hold, because the workflow decides the model from it.
			// Only workflows with intent routing make this wait.
			shape.Intent = g.prompts.Route(r.Header, body)
		}
		a, err := g.pol.reserve(req.Model, shape)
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
		// Only a request that is going ahead, as the client sent it. A nil sender does nothing.
		g.prompts.Offer(r.Header, body, false)
		g.prompts.Child(r.Header, body)
		a.Spawns = g.prompts.Spawns(r.Header)
		if session, ok := g.prompts.TitleCall(r.Header, body); ok {
			a.TitleSession = session
		}
		if session, ok := g.prompts.MainThread(r.Header, body, false); ok {
			a.TurnSession = session
		}
		if mainRequest(r.Header, req.Fields) {
			a.Session = r.Header.Get("X-Claude-Code-Session-Id")
		}
		if a.Route != "" && !a.Rule && a.Route != req.Model && g.refused.has(a.Route) {
			a.Refused, a.Route = a.Route, ""
		}
		if a.Route == req.Model {
			a.Route = ""
		}
		if a.Route != "" {
			if rewritten, ok := routeModel(body, a.Route); ok {
				g.logf("%s: routing %s -> %s", routeReason(a, shape), req.Model, a.Route)
				a.Original, body = body, rewritten
				a.Reason = routeReason(a, shape)
			} else {
				g.logf("%s: route to %q not applied to %s", routeReason(a, shape), a.Route, req.Model)
				a.Route = ""
			}
		}
		g.tools.watch(a, body, r.Header)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r = r.WithContext(context.WithValue(r.Context(), allocKey{}, a))
	}
	g.proxy.ServeHTTP(w, r)
}

func routeReason(a *allocation, shape requestShape) string {
	if a.Rule {
		return "usage rule"
	}
	return "intent " + shape.Intent
}

// routeModel changes the model of a request, and for an older one the settings it
// cannot take; prompts, tools and history pass through as sent. A Claude request is never pointed at another provider.
func routeModel(body []byte, model string) ([]byte, bool) {
	var raw map[string]json.RawMessage
	if !strings.HasPrefix(model, "claude-") || json.Unmarshal(body, &raw) != nil {
		return nil, false
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // keep history text as the client sent it
	name, err := json.Marshal(model)
	if err != nil {
		return nil, false
	}
	raw["model"] = name
	fit(model, raw)
	if enc.Encode(raw) != nil {
		return nil, false
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), true
}

// routeFallback resends a rerouted request as the client wrote it when the
// chosen model refuses it: a setting it does not accept, a plan that does not
// include it (Anthropic answers 429 for that), or a model that is overloaded.
// Routing must never break a working session.
//
// A usage rule is a limit, not a preference: a busy or rate-limited model is
// answered to the client, which retries, so that waiting does not lift the rule.
type routeFallback struct {
	rt      http.RoundTripper
	logf    func(string, ...any)
	refused *refusedModels
}

func (f routeFallback) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.rt.RoundTrip(req)
	a, ok := req.Context().Value(allocKey{}).(*allocation)
	if err != nil || !ok || a.Original == nil {
		return resp, err
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
	case http.StatusTooManyRequests, 529:
		if a.Rule {
			return resp, nil
		}
	default:
		return resp, nil
	}
	model, code := a.Route, resp.StatusCode
	f.logf("%s answered %d (%s); sending the request to %s instead", model, code, apiError(resp), a.Model)
	_ = resp.Body.Close()
	retry := req.Clone(req.Context())
	retry.Body = io.NopCloser(bytes.NewReader(a.Original))
	retry.ContentLength = int64(len(a.Original))
	a.Route, a.Refused = "", model
	resp, err = f.rt.RoundTrip(retry)
	// The original went through, so the refusal was about the chosen model.
	if err == nil && resp.StatusCode/100 == 2 && !a.Rule {
		f.logf("not routing to %s for %s", model, refusedFor)
		f.refused.add(model)
	}
	return resp, err
}

// apiError is Anthropic's short reason for a refusal. It names the setting or
// the limit at fault.
func apiError(resp *http.Response) string {
	var out struct {
		Error struct{ Message string } `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out)
	if m := []rune(out.Error.Message); len(m) > 200 {
		return string(m[:200])
	}
	return out.Error.Message
}

// refusedFor is how long a model that refused a request is left alone, so that
// every later request does not pay for another refusal.
const refusedFor = 10 * time.Minute

type refusedModels struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (r *refusedModels) add(model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.until == nil {
		r.until = map[string]time.Time{}
	}
	r.until[model] = time.Now().Add(refusedFor)
}

func (r *refusedModels) has(model string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(r.until[model])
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

	stopReason string
	turnEnded  func()
	spawns     *intent.SpawnReader // nil unless sub-agents are being named

	tools     *toolactivity.Batch  // nil when tool activity is off
	stream    *toolactivity.Stream // set for a streamed answer
	truncated bool                 // the answer was too long to keep whole
}

func newMeter(rc io.ReadCloser, resp *http.Response, done func(usage, string)) *meter {
	return &meter{rc: rc, done: done, ok: resp.StatusCode/100 == 2,
		sse: strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")}
}

// observeTools has the answer's tool calls recorded into batch.
func (m *meter) observeTools(batch *toolactivity.Batch) {
	m.tools = batch
	if m.sse && m.ok && batch != nil {
		m.stream = toolactivity.NewStream(batch, toolactivity.Anthropic)
	}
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
			if m.ok && m.tools != nil && complete && !m.truncated {
				m.tools.JSON(m.json.Bytes(), toolactivity.Anthropic, time.Now())
			}
		}
		if m.stream != nil {
			m.stream.Finish()
		}
		if m.tools != nil && (m.truncated || !m.ok || status == "aborted") {
			m.tools.Partial = true
			if m.truncated {
				m.tools.Dropped++
			}
		}
		m.done(m.u, status)
		// The turn is over when the client waits for the person again.
		if m.turnEnded != nil && status == "ok" && m.stopReason != "" && m.stopReason != "tool_use" && m.stopReason != "pause_turn" {
			m.turnEnded()
		}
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
	m.spawns.Event(data)
	var ev struct {
		Delta      json.RawMessage `json:"delta"`
		StopReason string          `json:"stop_reason"`
		Type       string          `json:"type"`
		Message    struct {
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
	var delta struct {
		StopReason string `json:"stop_reason"`
	}
	if ev.Type == "message_delta" && json.Unmarshal(ev.Delta, &delta) == nil && delta.StopReason != "" {
		m.stopReason = delta.StopReason
	}
	if ev.StopReason != "" { // a message that was not streamed
		m.stopReason = ev.StopReason
	}
	m.take(ev.Message.Usage) // message_start, or a non-streaming message has Usage at top level
	m.take(ev.Usage)
}

func (m *meter) feed(b []byte) {
	if !m.sse {
		if m.json.Len() < 4<<20 {
			m.json.Write(b)
		} else {
			m.truncated = true
		}
		return
	}
	if m.stream != nil {
		m.stream.Feed(b)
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
