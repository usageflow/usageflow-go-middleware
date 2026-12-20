package main

import (
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

type socketTransport interface {
	SendAsync(*socket.UsageFlowSocketMessage) (*socket.UsageFlowSocketResponse, error)
	Send(*socket.UsageFlowSocketMessage) error
}

type policyClient struct {
	transport          socketTransport
	identity, workflow string
	reserveTokens      float64
	hold               time.Duration
	log                *log.Logger
	pending            *sync.WaitGroup // settlements in flight; nil means settle inline
}

// allocation is one reservation for one Anthropic Messages request.
type allocation struct {
	ID      string
	Payload map[string]any
	Model   string
	Effort  string
	Started time.Time
	once    sync.Once
}

// requestShape is the non-content shape of a request: reasoning settings only, never prompts.
type requestShape struct {
	Effort         string
	ThinkingType   string
	ThinkingBudget int64
}

// reserve uses the same Vibe socket contract as the Codex bridge, one hold per inference
// request. Only the model name and reasoning settings leave the machine: no prompt, tool payload or credential.
func (p policyClient) reserve(model string, shape requestShape) (*allocation, error) {
	if model == "" {
		return nil, errors.New("requested model is unknown")
	}
	id := uuid.NewString()
	endpoint := "vibe:chat:anthropic:" + model
	body := map[string]any{"identity": p.identity, "source": "claude-code", "granularity": "request"}
	if shape.Effort != "" {
		body["requestedEffort"] = shape.Effort
	}
	if shape.ThinkingType != "" {
		body["thinking"] = shape.ThinkingType
	}
	if shape.ThinkingBudget > 0 {
		body["thinkingBudgetTokens"] = shape.ThinkingBudget
	}
	meta := map[string]any{"type": "API_CALL", "method": "CHAT", "url": endpoint, "rawUrl": endpoint, "model": model, "requestedModel": model, "provider": "anthropic", "clientIP": "internal", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "headers": map[string]any{}, "queryParams": nil, "pathParams": nil, "body": body, "usageflowRequestId": id}
	payload := map[string]any{"alias": p.identity, "amount": p.reserveTokens, "allocationId": id, "metadata": meta, "duration": p.hold.Milliseconds(), "allocationMetadata": map[string]any{"workflowId": p.workflow, "model": model, "requestedModel": model}}
	reply, err := p.transport.SendAsync(&socket.UsageFlowSocketMessage{Type: "request_for_allocation", Payload: payload})
	if err != nil {
		switch detail := err.Error(); {
		case detail == "WebSocket request timeout":
			return nil, errors.New("UsageFlow reservation timed out")
		case detail == "WebSocket not connected":
			return nil, errors.New("UsageFlow WebSocket disconnected")
		case strings.HasPrefix(detail, "failed to send message:"):
			return nil, errors.New("UsageFlow WebSocket could not send the reservation")
		default:
			return nil, errors.New("UsageFlow reservation unavailable")
		}
	}
	if reply == nil {
		return nil, errors.New("empty UsageFlow response")
	}
	if reply.Type == "error" || reply.Error != "" {
		return nil, errDenied
	}
	return &allocation{ID: id, Payload: payload, Model: model, Effort: shape.Effort, Started: time.Now()}, nil
}

var errDenied = errors.New("UsageFlow denied this request")

type usage struct{ Input, Output, CacheCreate, CacheRead int64 }

func (u usage) total() int64 { return u.Input + u.Output + u.CacheCreate + u.CacheRead }

// settle sends use_allocation once per allocation, however the stream ends. Retries by the
// client are separate requests with separate reservations. On delivery failure the hold is left
// for the server to expire.
func (p policyClient) settle(a *allocation, u usage, status string) {
	a.once.Do(func() {
		if p.pending != nil {
			p.pending.Add(1)
			go func() { defer p.pending.Done(); p.sendSettle(a, u, status) }()
			return
		}
		p.sendSettle(a, u, status)
	})
}

func (p policyClient) sendSettle(a *allocation, u usage, status string) {
	{
		payload := map[string]any{}
		for k, v := range a.Payload {
			payload[k] = v
		}
		delete(payload, "duration")
		meta := map[string]any{}
		for k, v := range a.Payload["metadata"].(map[string]any) {
			meta[k] = v
		}
		meta["requestDuration"] = time.Since(a.Started).Milliseconds()
		meta["requestStatus"] = status
		if a.Effort != "" {
			meta["effectiveEffort"] = a.Effort // no policy rewriting yet: effective equals requested
		}
		meta["functionCalls"] = []any{map[string]any{"funcName": "anthropic.messages", "filePath": "usageflow-claude/request", "usage": map[string]any{
			"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.total(),
			"cache_creation_input_tokens": u.CacheCreate, "cache_read_input_tokens": u.CacheRead}}}
		payload["metadata"] = meta
		payload["amount"] = u.total()
		// Wait for Ledger's answer so a rejected settlement is visible in the log
		// instead of failing silently in the server's async consumer.
		payload["waitForConfirmation"] = true
		reply, err := p.transport.SendAsync(&socket.UsageFlowSocketMessage{Type: "use_allocation", Payload: payload})
		if p.log == nil {
			return
		}
		switch {
		case err != nil:
			p.log.Printf("use_allocation amount=%d transport error: %v", u.total(), err)
		case reply == nil:
			p.log.Printf("use_allocation amount=%d empty reply", u.total())
		case reply.Type == "error" || reply.Error != "":
			p.log.Printf("use_allocation amount=%d REJECTED by server: type=%s error=%q", u.total(), reply.Type, reply.Error)
		default:
			p.log.Printf("use_allocation amount=%d confirmed by server: type=%s", u.total(), reply.Type)
		}
	}
}
