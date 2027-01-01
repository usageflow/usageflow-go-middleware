package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
}

type intent struct {
	Model, Effort, Plan string
	Quota               *int
	Session             string // thread id; empty unless session intent is on
	Label               string // what the prompt asks for; empty unless the workflow routes by intent
}

type policyDecision struct {
	PolicyID  string `json:"policyId"`
	TierIndex int    `json:"tierIndex"`
	Intent    string `json:"intent"` // set when intent routing, not a usage rule, decided
	Action    struct {
		Type   string                     `json:"type"`
		Params map[string]json.RawMessage `json:"params"`
	} `json:"action"`
}

type allocation struct {
	ID        string
	Payload   map[string]any
	Requested intent
	Effective intent
	Decision  *policyDecision
	Started   time.Time
	Tools     *turnTools // nil when tool activity is off
}

// reserve uses the actual published UsageFlow Vibe socket contract, not an invented HTTP API.
// No prompt, source, auth credential, or raw Codex message goes into a reservation. The one
// thing that sends a prompt is session intent (intent.go), which is opt-in.
func (p policyClient) reserve(v intent) (*allocation, error) {
	if v.Model == "" {
		return nil, errors.New("requested model is unknown")
	}
	id := uuid.NewString()
	endpoint := "vibe:chat:openai:" + v.Model
	body := map[string]any{"identity": p.identity, "source": "codex", "requestedEffort": v.Effort, "subscriptionPlan": v.Plan, "granularity": "turn"}
	if v.Quota != nil {
		body["quotaUsedPercent"] = *v.Quota
	}
	if v.Label != "" {
		body["intent"] = v.Label
	}
	meta := map[string]any{"type": "API_CALL", "method": "CHAT", "url": endpoint, "rawUrl": endpoint, "model": v.Model, "requestedModel": v.Model, "provider": "openai", "clientIP": "internal", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "headers": map[string]any{}, "queryParams": nil, "pathParams": nil, "body": body, "usageflowRequestId": id}
	if v.Session != "" {
		// Ids only. It is how the Console matches a turn to its session's intent.
		meta["agentTelemetry"] = map[string]any{"version": 1, "client": "codex", "session": v.Session, "root": id}
	}
	payload := map[string]any{"alias": p.identity, "amount": p.reserveTokens, "allocationId": id, "metadata": meta, "duration": p.hold.Milliseconds(), "allocationMetadata": map[string]any{"workflowId": p.workflow, "model": v.Model, "requestedModel": v.Model}}
	reply, err := p.transport.SendAsync(&socket.UsageFlowSocketMessage{Type: "request_for_allocation", Payload: payload})
	if err != nil {
		// The pinned SDK reports these errors as strings. Keep raw transport details out of the log.
		switch detail := err.Error(); {
		case detail == "WebSocket request timeout":
			return nil, errors.New("UsageFlow reservation timed out waiting for a WebSocket reply")
		case detail == "WebSocket not connected":
			return nil, errors.New("UsageFlow WebSocket disconnected before the reservation could be sent")
		case strings.HasPrefix(detail, "failed to send message:"):
			return nil, errors.New("UsageFlow WebSocket could not send the reservation")
		default:
			return nil, errors.New("UsageFlow reservation unavailable (transport error)")
		}
	}
	if reply == nil {
		return nil, errors.New("empty UsageFlow response")
	}
	if reply.Type == "error" || reply.Error != "" {
		return nil, errors.New("UsageFlow denied the reservation; check the Console")
	}
	var out struct {
		AllocationID string          `json:"allocationId"`
		VibePolicy   *policyDecision `json:"vibePolicy"`
	}
	data, err := json.Marshal(reply.Payload)
	if err != nil || json.Unmarshal(data, &out) != nil {
		return nil, errors.New("invalid UsageFlow reservation response")
	}
	// Vibe uses the client-generated allocation id when an explicit ok omits it.
	if out.AllocationID == "" {
		if reply.Type != "ok" {
			return nil, errors.New("UsageFlow response did not confirm an allocation")
		}
		out.AllocationID = id
	}
	return &allocation{ID: out.AllocationID, Payload: payload, Requested: v, Effective: v, Decision: out.VibePolicy, Started: time.Now()}, nil
}

type modelInfo struct {
	ID            string `json:"id"`
	Model         string `json:"model"`
	DefaultEffort string `json:"defaultReasoningEffort"`
	Hidden        bool   `json:"hidden"`
	Supported     []struct {
		Effort string `json:"reasoningEffort"`
	} `json:"supportedReasoningEfforts"`
}

func (m modelInfo) supports(e string) bool {
	for _, v := range m.Supported {
		if v.Effort == e {
			return true
		}
	}
	return false
}

func catalogModel(catalog []modelInfo, name string) (modelInfo, bool) {
	for _, m := range catalog {
		if !m.Hidden && (m.Model == name || m.ID == name) {
			return m, true
		}
	}
	return modelInfo{}, false
}

// byIntent reports a choice made from the prompt's label. It is a preference, so
// a turn that cannot follow it runs as the developer asked.
func (d *policyDecision) byIntent() bool { return d.Intent != "" && d.TierIndex < 0 }

// The server is the policy authority. The bridge validates feasibility only.
// Model routing is part of the published Vibe contract. Effort aliases are optional
// extension mappings: verify which your actual server returns before configuring rules.
func (a *allocation) apply(catalog []modelInfo) error {
	if a.Decision == nil {
		return nil
	}
	switch a.Decision.Action.Type {
	case "ROUTE_MODEL", "DEGRADE":
	default:
		return fmt.Errorf("unsupported UsageFlow policy action")
	}
	effective := a.Requested
	var model, effort string
	for k, raw := range a.Decision.Action.Params {
		var value string
		switch k {
		case "model", "reasoningEffort", "reasoning_effort", "effort", "reasoning":
			if json.Unmarshal(raw, &value) != nil || value == "" {
				return errors.New("invalid model/effort policy parameter")
			}
			if k == "model" {
				model = value
			} else {
				if effort != "" && effort != value {
					return errors.New("conflicting effort policy parameters")
				}
				effort = value
			}
		case "provider":
			if json.Unmarshal(raw, &value) != nil || value != "openai" {
				return errors.New("subscription bridge supports only OpenAI models")
			}
		default:
			// Never silently allow an action whose restrictions this bridge cannot enforce.
			return errors.New("policy contains unsupported parameters (e.g. tools or token caps)")
		}
	}
	if model != "" {
		effective.Model = model
	}
	if effort != "" {
		effective.Effort = effort
	}
	if model == "" && effort == "" {
		return errors.New("policy did not provide a supported transform")
	}
	m, ok := catalogModel(catalog, effective.Model)
	if !ok {
		return errors.New("policy-selected model is not in Codex's available model catalog")
	}
	if m.Model != "" {
		effective.Model = m.Model
	}
	if effort != "" && !m.supports(effort) {
		return errors.New("policy-selected effort is unsupported by selected model")
	}
	if model != "" && effort == "" && (effective.Effort == "" || !m.supports(effective.Effort)) {
		effective.Effort = m.DefaultEffort
	}
	a.Effective = effective
	return nil
}

type tokens struct {
	Input     int64 `json:"inputTokens"`
	Output    int64 `json:"outputTokens"`
	Cached    int64 `json:"cachedInputTokens"`
	Reasoning int64 `json:"reasoningOutputTokens"`
	Total     int64 `json:"totalTokens"`
}

func (t tokens) delta(b tokens) (tokens, bool) {
	d := tokens{Input: t.Input - b.Input, Output: t.Output - b.Output, Cached: t.Cached - b.Cached, Reasoning: t.Reasoning - b.Reasoning, Total: t.Total - b.Total}
	return d, d.Input >= 0 && d.Output >= 0 && d.Cached >= 0 && d.Reasoning >= 0 && d.Total >= 0
}

// Settles one Codex turn using observed token delta, not an estimate of subscription dollars.
// On delivery failure the hold is left for the server to expire; reconcile in the Console.
func (p policyClient) settle(a *allocation, actual tokens, status string) error {
	payload := map[string]any{}
	for k, v := range a.Payload {
		payload[k] = v
	}
	delete(payload, "duration")
	meta := map[string]any{}
	for k, v := range a.Payload["metadata"].(map[string]any) {
		meta[k] = v
	}
	endpoint := "vibe:chat:openai:" + a.Effective.Model
	meta["url"] = endpoint
	meta["rawUrl"] = endpoint
	meta["model"] = a.Effective.Model
	meta["requestedModel"] = a.Requested.Model
	meta["requestDuration"] = time.Since(a.Started).Milliseconds()
	meta["turnStatus"] = status
	meta["effectiveEffort"] = a.Effective.Effort
	if a.Tools != nil {
		meta["toolTelemetry"] = a.Tools
	}
	meta["functionCalls"] = []any{map[string]any{"funcName": "openai.chat", "filePath": "usageflow-codex/turn", "usage": map[string]any{"prompt_tokens": actual.Input, "completion_tokens": actual.Output, "total_tokens": actual.Total, "cached_input_tokens": actual.Cached, "reasoning_tokens": actual.Reasoning}}}
	payload["metadata"] = meta
	payload["amount"] = actual.Total
	payload["allocationId"] = a.ID
	payload["waitForConfirmation"] = false
	return p.transport.Send(&socket.UsageFlowSocketMessage{Type: "use_allocation", Payload: payload})
}
