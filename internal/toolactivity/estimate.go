package toolactivity

import (
	"encoding/json"
	"strings"
)

// Providers report tokens per request, not per tool. These estimates split the
// request's real input usage by each part's share of the request's bytes.

// imageBytes stands in for an inline image or document, whose base64 length has
// little to do with what it costs (roughly 1,500 tokens).
const imageBytes = 6000

type Tokens struct {
	Definitions int `json:"definitions"`
	History     int `json:"history"`
	Arguments   int `json:"arguments"`
	Input       int `json:"input"` // the request's whole input, for shares
}

// Size is the byte shape of one request. It holds no content.
type Size struct{ Total, Definitions, History int }

func Measure(wire []byte) Size {
	var req map[string]any
	if len(wire) > maxSize || json.Unmarshal(wire, &req) != nil {
		return Size{}
	}
	var size Size
	dropDeferred(req)
	// system/messages/tools for Anthropic and Chat, instructions/input/tools for
	// Responses, where Codex may declare its tools as an input item instead.
	declared := 0
	if items, ok := req["input"].([]any); ok {
		kept := items[:0]
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && m["type"] == "additional_tools" {
				ignored := 0
				declared += weigh(m["tools"], &ignored)
				continue
			}
			kept = append(kept, item)
		}
		req["input"] = kept
	}
	size.Total, size.Definitions = declared, declared
	for _, key := range []string{"system", "instructions", "messages", "input", "tools"} {
		n := weigh(req[key], &size.History)
		size.Total += n
		if key == "tools" {
			size.Definitions += n
		}
	}
	return size
}

// dropDeferred leaves out the definitions of deferred tools the conversation
// never loaded: they travel in the request but not in the model's input.
func dropDeferred(req map[string]any) {
	tools, _ := req["tools"].([]any)
	deferred := false
	for _, tool := range tools {
		m, _ := tool.(map[string]any)
		deferred = deferred || m["defer_loading"] == true
	}
	if !deferred {
		return
	}
	loaded := map[string]bool{}
	references(req["messages"], loaded)
	kept := make([]any, 0, len(tools))
	for _, tool := range tools {
		m, _ := tool.(map[string]any)
		name, _ := m["name"].(string)
		if m["defer_loading"] != true || loaded[name] {
			kept = append(kept, tool)
		}
	}
	req["tools"] = kept
}

// references collects the tools named by tool_reference blocks.
func references(v any, loaded map[string]bool) {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			references(item, loaded)
		}
	case map[string]any:
		if v["type"] == "tool_reference" {
			name, _ := v["tool_name"].(string)
			loaded[name] = true
			return
		}
		if content, ok := v["content"]; ok { // messages and results nest here only
			references(content, loaded)
		}
	}
}

// weigh returns a value's approximate encoded length and adds tool calls and
// results found inside it to history.
func weigh(v any, history *int) int {
	switch v := v.(type) {
	case string:
		return len(v) + 2
	case []any:
		n := 2
		for _, item := range v {
			n += weigh(item, history) + 1
		}
		return n
	case map[string]any:
		if v["type"] == "base64" {
			return imageBytes
		}
		n := 2
		for key, item := range v {
			n += len(key) + 3 + weigh(item, history)
		}
		t, _ := v["type"].(string)
		// Anthropic blocks, Responses call items and Chat tool messages.
		if t == "tool_use" || t == "tool_result" || strings.HasSuffix(t, "_call") || strings.HasSuffix(t, "_call_output") || v["role"] == "tool" || v["tool_calls"] != nil {
			*history += n
		}
		return n
	}
	return 4
}

// Estimate records this request's token split on the batch.
func (b *Batch) Estimate(size Size, inputTokens, outputTokens int64) {
	if size.Total <= 0 || inputTokens <= 0 {
		return
	}
	share := func(n int) int { return int(inputTokens * int64(n) / int64(size.Total)) }
	for i, result := range b.Results {
		if result.Bytes != nil {
			b.Results[i].Tokens = share(min(*result.Bytes, size.History))
		}
	}
	args := 0
	for _, call := range b.Calls {
		if call.Bytes != nil {
			args += *call.Bytes / 4
		}
	}
	b.Tokens = &Tokens{Definitions: share(size.Definitions), History: share(size.History), Arguments: int(min(int64(args), outputTokens)), Input: int(inputTokens)}
}
