package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	sessionintent "github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
)

type rpc struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func key(id json.RawMessage) string      { return string(id) }
func hasID(id json.RawMessage) bool      { return len(id) > 0 && string(id) != "null" }
func rawString(v json.RawMessage) string { var s string; _ = json.Unmarshal(v, &s); return s }
func object(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return m
}
func setString(m map[string]json.RawMessage, k, v string)    { b, _ := json.Marshal(v); m[k] = b }
func rawObject(m map[string]json.RawMessage) json.RawMessage { b, _ := json.Marshal(m); return b }

type threadState struct {
	Model, Effort, Provider string
	Total                   tokens
	BaselineKnown           bool
	Fresh                   bool // new interactive thread that has had no turn: only then is a prompt the first
	Side                    bool // a title or other side thread: its turns are not typed
	// Routed is set while the app-server holds a model or effort that UsageFlow
	// chose in place of the developer's.
	Routed *routed
}
type routed struct{ From, To intent }
type activeTurn struct {
	Allocation                  *allocation
	ThreadID, TurnID, RequestID string
	Baseline, Latest            tokens
	SawUsage, InvalidUsage      bool
}

type bridge struct {
	ctx            context.Context
	conn           *websocket.Conn
	stdin          io.Writer
	policy         policyClient
	logger         *log.Logger
	mu             sync.Mutex
	pipeMu, wsMu   sync.Mutex
	internal       map[string]chan rpc
	internalPrefix string
	clientRequests map[string]string
	threads        map[string]*threadState
	active         map[string]*activeTurn
	prompts        *promptSender // nil unless session classification is on
	tui            bool          // the client said it is the interactive Codex TUI
	pendingFresh   map[string]bool
	router         *sessionintent.Sender // nil unless the key is a paired one
	notify         func([]byte) error    // messages the bridge itself adds for the TUI
	repeats        *repeats              // used only while reading the app-server
}

func newBridge(ctx context.Context, conn *websocket.Conn, stdin io.Writer, p policyClient, logger *log.Logger) *bridge {
	b := &bridge{ctx: ctx, conn: conn, stdin: stdin, policy: p, logger: logger, internal: map[string]chan rpc{}, internalPrefix: "uf-" + uuid.NewString() + "-", clientRequests: map[string]string{}, threads: map[string]*threadState{}, active: map[string]*activeTurn{}, pendingFresh: map[string]bool{}, repeats: newRepeats()}
	b.notify = b.downstream
	return b
}

func (b *bridge) upstream(data []byte) error {
	b.pipeMu.Lock()
	defer b.pipeMu.Unlock()
	_, err := b.stdin.Write(append(append([]byte(nil), data...), '\n'))
	return err
}
func (b *bridge) downstream(data []byte) error {
	b.wsMu.Lock()
	defer b.wsMu.Unlock()
	_ = b.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return b.conn.WriteMessage(websocket.TextMessage, data)
}
func (b *bridge) reject(id json.RawMessage, message string) error {
	payload, _ := json.Marshal(map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": "UsageFlow: " + message}})
	b.logger.Printf("turn blocked: %s", message)
	return b.downstream(payload)
}

// Private request IDs are intercepted, while all normal messages retain their IDs verbatim.
func (b *bridge) call(method string, params any, dest any) error {
	id := b.internalPrefix + uuid.NewString()
	idJSON, _ := json.Marshal(id)
	k := key(idJSON)
	ch := make(chan rpc, 1)
	b.mu.Lock()
	b.internal[k] = ch
	b.mu.Unlock()
	defer func() { b.mu.Lock(); delete(b.internal, k); b.mu.Unlock() }()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	bytes, _ := json.Marshal(msg)
	if err := b.upstream(bytes); err != nil {
		return err
	}
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case r := <-ch:
		if len(r.Error) > 0 && string(r.Error) != "null" {
			return fmt.Errorf("Codex %s failed", method)
		}
		if len(r.Result) == 0 {
			return errors.New("Codex RPC response missing result")
		}
		return json.Unmarshal(r.Result, dest)
	case <-b.ctx.Done():
		return b.ctx.Err()
	case <-timer.C:
		return fmt.Errorf("Codex %s timed out", method)
	}
}

func (b *bridge) account() (string, error) {
	var v struct {
		Account *struct {
			Type string `json:"type"`
			Plan string `json:"planType"`
		} `json:"account"`
		Requires bool `json:"requiresOpenaiAuth"`
	}
	if err := b.call("account/read", map[string]any{"refreshToken": false}, &v); err != nil {
		return "", err
	}
	if v.Account == nil || v.Account.Type != "chatgpt" || !v.Requires {
		return "", errors.New("sign in with ChatGPT using codex login; API key/custom provider mode is not supported")
	}
	return v.Account.Plan, nil
}

func (b *bridge) quota() *int {
	type window struct {
		Used   *int   `json:"usedPercent"`
		Resets *int64 `json:"resetsAt"`
	}
	type snapshot struct{ Primary, Secondary *window }
	var out struct {
		RateLimits snapshot            `json:"rateLimits"`
		ByID       map[string]snapshot `json:"rateLimitsByLimitId"`
	}
	if b.call("account/rateLimits/read", nil, &out) != nil {
		return nil
	}
	s := out.RateLimits
	if main, ok := out.ByID["codex"]; ok {
		s = main
	}
	var max *int
	for _, w := range []*window{s.Primary, s.Secondary} {
		if w == nil || w.Used == nil || *w.Used < 0 || *w.Used > 100 || (w.Resets != nil && *w.Resets <= time.Now().Unix()) {
			continue
		}
		if max == nil || *w.Used > *max {
			n := *w.Used
			max = &n
		}
	}
	return max
}
func (b *bridge) catalog() ([]modelInfo, error) {
	var all []modelInfo
	var cursor string
	for i := 0; i < 10; i++ {
		var resp struct {
			Data []modelInfo `json:"data"`
			Next string      `json:"nextCursor"`
		}
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := b.call("model/list", params, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Data...)
		if resp.Next == "" {
			return all, nil
		}
		cursor = resp.Next
	}
	return nil, errors.New("model catalog pagination exceeded limit")
}

// Turn-start intercept. Never calls OpenAI API, reads auth files, or changes global Codex config.
func (b *bridge) handleTurn(r rpc, data []byte) error {
	params := object(r.Params)
	tid := rawString(params["threadId"])
	if tid == "" || !hasID(r.ID) {
		return b.reject(r.ID, "invalid turn/start")
	}
	// Reject extra standalone tool-output turns, which do not fit this version's accounting.
	if len(params["toolOutput"]) > 0 && string(params["toolOutput"]) != "null" {
		return b.reject(r.ID, "standalone tool-output turns are not supported by this version")
	}
	b.mu.Lock()
	t, ok := b.threads[tid]
	var state threadState
	if ok {
		state = *t
		t.Fresh = false
	}
	_, busy := b.active[tid]
	b.mu.Unlock()
	if !ok || !state.BaselineKnown {
		return b.reject(r.ID, "start a new Codex thread; token baseline for this resumed thread is unknown")
	}
	if busy {
		return b.reject(r.ID, "a reserved turn is already active in this thread")
	}
	if state.Provider != "openai" {
		return b.reject(r.ID, "only the native OpenAI provider is supported")
	}
	requested := intent{Model: rawString(params["model"]), Effort: rawString(params["effort"])}
	// Some Codex versions include collaboration-mode settings. Apply the same transform
	// to them when present; otherwise they can override the top-level model/effort.
	cm := object(params["collaborationMode"])
	settings := object(cm["settings"])
	if s := rawString(settings["model"]); s != "" {
		requested.Model = s
	}
	if s := rawString(settings["reasoning_effort"]); s != "" {
		requested.Effort = s
	}
	if requested.Model == "" {
		requested.Model = state.Model
	}
	if requested.Effort == "" {
		requested.Effort = state.Effort
	}
	plan, err := b.account()
	if err != nil {
		return b.reject(r.ID, err.Error())
	}
	if b.prompts != nil && sessionID.MatchString(tid) {
		requested.Session = tid
	}
	requested.Plan = plan
	requested.Quota = b.quota()
	requested.Label = b.label(tid, state, r.Params)
	a, err := b.policy.reserve(requested)
	if err != nil {
		return b.reject(r.ID, err.Error())
	}
	if a.Decision != nil {
		catalog, err := b.catalog()
		if err == nil {
			err = a.apply(catalog)
		}
		switch {
		case err != nil && a.Decision.byIntent():
			b.logger.Printf("allocation=%s intent=%s not applied, running the requested model: %v", a.ID, a.Decision.Intent, err)
		case err != nil:
			b.settle(a, tokens{}, "transform_rejected")
			return b.reject(r.ID, "server policy could not be applied to this Codex model/effort")
		}
	}
	a.Tools = turnToolBatch(tid)
	changed := a.Effective.Model != requested.Model || a.Effective.Effort != requested.Effort
	// A client that names no model would otherwise stay on the last routed one.
	if changed || state.Routed != nil {
		if a.Effective.Model != "" {
			setString(params, "model", a.Effective.Model)
		}
		if a.Effective.Effort != "" {
			setString(params, "effort", a.Effective.Effort)
		}
		if settings != nil {
			if a.Effective.Model != "" {
				setString(settings, "model", a.Effective.Model)
			}
			if a.Effective.Effort != "" {
				setString(settings, "reasoning_effort", a.Effective.Effort)
			}
			cm["settings"] = rawObject(settings)
			params["collaborationMode"] = rawObject(cm)
		}
		top := object(data)
		top["params"] = rawObject(params)
		data = rawObject(top)
	}
	b.mu.Lock()
	b.active[tid] = &activeTurn{Allocation: a, ThreadID: tid, RequestID: key(r.ID), Baseline: state.Total, Latest: state.Total}
	if t := b.threads[tid]; t != nil {
		// Set before forwarding: the app-server's echo can arrive at once.
		t.Routed = nil
		if changed {
			t.Routed = &routed{From: requested, To: a.Effective}
		}
	}
	b.mu.Unlock()
	q := "unknown"
	if requested.Quota != nil {
		q = fmt.Sprintf("%d%%", *requested.Quota)
	}
	policyID := "none"
	if a.Decision != nil {
		policyID = a.Decision.PolicyID
	}
	b.logger.Printf("reserved allocation=%s plan=%s quota=%s policy=%s requested=%s/%s effective=%s/%s", a.ID, plan, q, policyID, requested.Model, requested.Effort, a.Effective.Model, a.Effective.Effort)
	if err := b.upstream(data); err != nil { // Cannot establish that no part of the turn ran.
		b.logger.Printf("allocation=%s forwarding failed; hold will expire", a.ID)
		return err
	}
	if state.Fresh {
		b.prompts.offer(tid, r.Params)
	}
	if changed && b.tui {
		b.announce(tid, a)
	}
	return nil
}

func (b *bridge) settle(a *allocation, actual tokens, status string) {
	if err := b.policy.settle(a, actual, status); err != nil {
		b.logger.Printf("allocation=%s settlement write failed; reconcile before hold expiry", a.ID)
		return
	}
	b.logger.Printf("settlement sent allocation=%s status=%s observedTokens=%d (server confirmation not awaited)", a.ID, status, actual.Total)
}

// Handle trusted app-server replies and notifications while forwarding raw messages to the native TUI.
func (b *bridge) processUpstream(data []byte) (bool, error) {
	var r rpc
	if err := json.Unmarshal(data, &r); err != nil {
		return false, err
	}
	if r.Method == "" && hasID(r.ID) {
		k := key(r.ID)
		b.mu.Lock()
		ch := b.internal[k]
		method := b.clientRequests[k]
		delete(b.clientRequests, k)
		b.mu.Unlock()
		if ch != nil {
			select {
			case ch <- r:
			default:
			}
			return false, nil
		}
		// Discard late responses to timed-out private requests, not UI responses.
		if s := rawString(r.ID); len(s) >= len(b.internalPrefix) && s[:len(b.internalPrefix)] == b.internalPrefix {
			return false, nil
		}
		if method == "thread/start" || method == "thread/resume" || method == "thread/fork" {
			var res struct {
				Thread struct {
					ID     string `json:"id"`
					Source string `json:"threadSource"`
					Forked string `json:"forkedFromId"`
					Parent string `json:"parentThreadId"`
				} `json:"thread"`
				Model    string `json:"model"`
				Provider string `json:"modelProvider"`
				Effort   string `json:"reasoningEffort"`
			}
			if json.Unmarshal(r.Result, &res) == nil && res.Thread.ID != "" {
				b.mu.Lock()
				prior := b.threads[res.Thread.ID]
				if prior == nil {
					prior = &threadState{BaselineKnown: method == "thread/start"}
					b.threads[res.Thread.ID] = prior
				}
				// A resumed or forked thread has history; only a new one is marked.
				if method != "thread/start" {
					prior.Fresh = false
				} else if b.pendingFresh[k] && res.Thread.Source == "user" && res.Thread.Forked == "" && res.Thread.Parent == "" {
					prior.Fresh = true
				}
				prior.Side = res.Thread.Parent != "" || (res.Thread.Source != "" && res.Thread.Source != "user") ||
					(method == "thread/start" && !b.pendingFresh[k])
				delete(b.pendingFresh, k)
				prior.Model = res.Model
				prior.Provider = res.Provider
				prior.Effort = res.Effort
				b.mu.Unlock()
			}
		}
		// A turn/start error means it was not accepted; release this reservation with zero usage.
		var release *allocation
		b.mu.Lock()
		for tid, a := range b.active {
			if a.RequestID == k {
				if len(r.Error) > 0 && string(r.Error) != "null" && a.TurnID == "" {
					release = a.Allocation
					delete(b.active, tid)
				} else if len(r.Result) > 0 {
					var v struct {
						Turn struct {
							ID string `json:"id"`
						} `json:"turn"`
					}
					_ = json.Unmarshal(r.Result, &v)
					if v.Turn.ID != "" {
						a.TurnID = v.Turn.ID
					}
					if t := b.threads[tid]; t != nil {
						t.Model = a.Allocation.Requested.Model
						t.Effort = a.Allocation.Requested.Effort
					}
				}
				break
			}
		}
		b.mu.Unlock()
		if release != nil {
			b.settle(release, tokens{}, "turn_rejected")
		}
	}
	switch r.Method {
	case "item/started", "item/completed":
		if v := readItem(r.Params); v != nil {
			b.observeToolItem(v, r.Method == "item/completed")
			// Compaction drops earlier outputs from the model's view.
			if v.Item.Type == "contextCompaction" && r.Method == "item/completed" {
				b.repeats.forget(v.ThreadID)
			}
		}
	case "thread/reverted":
		if v := readItem(r.Params); v != nil {
			b.repeats.forget(v.ThreadID)
		}
	case "turn/started":
		var v struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(r.Params, &v) == nil {
			b.mu.Lock()
			if a := b.active[v.ThreadID]; a != nil {
				a.TurnID = v.Turn.ID
			}
			b.mu.Unlock()
		}
	case "thread/tokenUsage/updated":
		var v struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			Usage    struct {
				Total *tokens `json:"total"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(r.Params, &v) == nil && v.Usage.Total != nil {
			b.mu.Lock()
			if t := b.threads[v.ThreadID]; t != nil {
				if a := b.active[v.ThreadID]; a != nil && (a.TurnID == "" || a.TurnID == v.TurnID) {
					if _, valid := v.Usage.Total.delta(a.Latest); !valid {
						a.InvalidUsage = true
					}
					a.SawUsage = true
					a.Latest = *v.Usage.Total
				}
				t.Total = *v.Usage.Total
				t.BaselineKnown = true
			}
			b.mu.Unlock()
		}
	case "model/rerouted":
		var v struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ToModel  string `json:"toModel"`
		}
		if json.Unmarshal(r.Params, &v) == nil && v.ToModel != "" {
			b.mu.Lock()
			if a := b.active[v.ThreadID]; a != nil && (a.TurnID == "" || a.TurnID == v.TurnID) {
				a.Allocation.Effective.Model = v.ToModel
				b.logger.Printf("Codex rerouted allocation=%s to=%s (provider decision)", a.Allocation.ID, v.ToModel)
			}
			b.mu.Unlock()
		}
	case "turn/completed":
		var v struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turn"`
		}
		if json.Unmarshal(r.Params, &v) == nil {
			b.prompts.turnEnded(v.ThreadID)
			b.mu.Lock()
			a := b.active[v.ThreadID]
			if a != nil && (a.TurnID == "" || a.TurnID == v.Turn.ID) {
				delete(b.active, v.ThreadID)
			} else {
				a = nil
			}
			b.mu.Unlock()
			if a != nil {
				a.Allocation.Tools.finish(v.Turn.Status)
				d, valid := a.Latest.delta(a.Baseline)
				if a.SawUsage && !a.InvalidUsage && valid {
					b.settle(a.Allocation, d, v.Turn.Status)
				} else {
					b.logger.Printf("allocation=%s usage missing or non-monotonic; hold will expire; reconcile manually", a.Allocation.ID)
					b.mu.Lock()
					if t := b.threads[v.ThreadID]; t != nil {
						t.BaselineKnown = false
					}
					b.mu.Unlock()
				}
			}
		}
	}
	return true, nil
}

func (b *bridge) readUpstream(stdout io.Reader) error {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		data := append([]byte(nil), scanner.Bytes()...)
		forward, err := b.processUpstream(data)
		if err != nil {
			return err
		}
		if forward {
			if err := b.downstream(b.restore(data)); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}
func (b *bridge) readClient() error {
	b.conn.SetReadLimit(64 * 1024 * 1024)
	for {
		kind, data, err := b.conn.ReadMessage()
		if err != nil {
			return err
		}
		if kind != websocket.TextMessage {
			continue
		}
		var r rpc
		if json.Unmarshal(data, &r) != nil {
			return errors.New("invalid JSON-RPC request")
		}
		if r.Method == "turn/start" {
			if err := b.handleTurn(r, data); err != nil {
				return err
			}
			continue
		}
		b.observeClient(r)
		if r.Method != "" && hasID(r.ID) {
			switch r.Method {
			case "thread/start", "thread/resume", "thread/fork":
				b.mu.Lock()
				b.clientRequests[key(r.ID)] = r.Method
				b.mu.Unlock()
			}
		}
		if err := b.upstream(data); err != nil {
			return err
		}
	}
}

// observeClient notes, from what the client sends, which new threads can still
// carry a first typed prompt.
func (b *bridge) observeClient(r rpc) {
	params := object(r.Params)
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.Method {
	case "initialize":
		b.tui = rawString(object(params["clientInfo"])["name"]) == "codex-tui"
	case "thread/start":
		// Title and other side threads are ephemeral or have another source.
		if b.tui && hasID(r.ID) && rawString(params["threadSource"]) == "user" && string(params["ephemeral"]) != "true" {
			b.pendingFresh[key(r.ID)] = true
		}
	case "thread/settings/update":
		// The developer is choosing a model: the echo of it is theirs.
		if t := b.threads[rawString(params["threadId"])]; t != nil && (rawString(params["model"]) != "" || !absent(params["collaborationMode"])) {
			t.Routed = nil
		}
	case "review/start", "thread/compact/start", "thread/inject_items":
		if t := b.threads[rawString(params["threadId"])]; t != nil {
			t.Fresh = false
		}
	}
}

func runBridge(ctx context.Context, conn *websocket.Conn, binary string, p policyClient, prompts *promptSender, router *sessionintent.Sender, logger *log.Logger) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer conn.Close()
	args := append([]string{"app-server"}, addVibeHooks(ctx, binary, nil)...)
	cmd := exec.CommandContext(ctx, binary, append(args, "--listen", "stdio://")...)
	cmd.Env = childEnv()
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		logger.Print("app-server stdin setup failed")
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logger.Print("app-server stdout setup failed")
		return
	}
	if err = cmd.Start(); err != nil {
		logger.Print("unable to start codex app-server")
		return
	}
	b := newBridge(ctx, conn, stdin, p, logger)
	b.prompts, b.router = prompts, router
	done := make(chan error, 2)
	go func() { done <- b.readUpstream(stdout) }()
	go func() { done <- b.readClient() }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	cancel()
	_ = conn.Close()
	_ = stdin.Close()
	_ = cmd.Wait()
	b.mu.Lock()
	for _, a := range b.active {
		logger.Printf("allocation=%s session ended before settlement; hold will expire", a.Allocation.ID)
	}
	b.mu.Unlock()
}
