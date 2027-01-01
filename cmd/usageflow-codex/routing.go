package main

// Model by intent. The label has to be known before the turn is reserved, so a
// typed prompt waits for it. Any failure leaves the turn on the requested model.
// Nothing here logs or stores a prompt.

import (
	"encoding/json"
	"strings"
)

// The message the Codex TUI sends when the person approves a plan.
const implementPlan = "Implement the plan."

// label is the intent that applies to a turn, or "".
func (b *bridge) label(thread string, state threadState, params json.RawMessage) (label string) {
	if b.router == nil || state.Side || !sessionID.MatchString(thread) {
		return ""
	}
	defer func() {
		if recover() != nil { // never take the bridge down
			label = ""
		}
	}()
	text, ok := routablePrompt(params)
	switch {
	case !ok:
		return b.router.Current(thread)
	case text == implementPlan:
		return b.router.Implement(thread)
	}
	return b.router.RouteTyped(thread, text, !state.Fresh)
}

// routablePrompt is typedPrompt for a turn that may also carry attachments.
func routablePrompt(params json.RawMessage) (string, bool) {
	var turn map[string]json.RawMessage
	var input []map[string]json.RawMessage
	if json.Unmarshal(params, &turn) != nil || json.Unmarshal(turn["input"], &input) != nil {
		return "", false
	}
	var texts []map[string]json.RawMessage
	for _, item := range input {
		switch rawString(item["type"]) {
		case "text":
			texts = append(texts, item)
		case "image", "localImage", "mention", "skill":
		default:
			return "", false
		}
	}
	only, err := json.Marshal(texts)
	if err != nil {
		return "", false
	}
	turn["input"] = only
	return typedPrompt(rawObject(turn))
}

// announce says in the TUI which model is answering. The TUI's footer keeps
// showing the developer's own choice.
func (b *bridge) announce(thread string, a *allocation) {
	parts := []string{"UsageFlow", a.Effective.Model}
	if a.Effective.Model == a.Requested.Model {
		parts = []string{"UsageFlow", a.Effective.Model + " at " + a.Effective.Effort + " effort"}
	}
	if a.Decision != nil && a.Decision.byIntent() {
		parts = append(parts, strings.ReplaceAll(a.Decision.Intent, "_", " "))
	}
	message := strings.Join(parts, " · ")
	if a.Effective.Model != a.Requested.Model {
		message += ", instead of " + a.Requested.Model
	}
	data, err := json.Marshal(map[string]any{"method": "warning", "params": map[string]any{"threadId": thread, "message": message}})
	if err == nil {
		err = b.notify(data)
	}
	if err != nil {
		b.logger.Printf("allocation=%s model notice not shown", a.ID)
	}
}

// restore keeps the developer's choice in the TUI. Codex echoes a turn's model
// override as the thread's settings, and the TUI would adopt it and send it back
// as the developer's own, so the next prompt could not return to their model.
func (b *bridge) restore(data []byte) []byte {
	top := object(data)
	if rawString(top["method"]) != "thread/settings/updated" {
		return data
	}
	params := object(top["params"])
	settings := object(params["threadSettings"])
	b.mu.Lock()
	t := b.threads[rawString(params["threadId"])]
	var r *routed
	if t != nil {
		r = t.Routed
	}
	b.mu.Unlock()
	if r == nil || settings == nil || rawString(settings["model"]) != r.To.Model {
		return data
	}
	put := func(m map[string]json.RawMessage, k, v string) {
		if v != "" {
			setString(m, k, v)
		}
	}
	put(settings, "model", r.From.Model)
	put(settings, "effort", r.From.Effort)
	if mode := object(settings["collaborationMode"]); mode != nil {
		if inner := object(mode["settings"]); inner != nil {
			put(inner, "model", r.From.Model)
			put(inner, "reasoning_effort", r.From.Effort)
			mode["settings"] = rawObject(inner)
			settings["collaborationMode"] = rawObject(mode)
		}
	}
	params["threadSettings"] = rawObject(settings)
	top["params"] = rawObject(params)
	return rawObject(top)
}
