package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

// olderModels predate effort and adaptive thinking. Claude Code writes its
// request for the model the person picked, so these refuse it as it stands.
var olderModels = []string{"claude-haiku-4-", "claude-sonnet-4-5", "claude-opus-4-1", "claude-3-"}

const olderMaxTokens = 64000

func olderModel(model string) bool {
	for _, prefix := range olderModels {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// fit drops the settings an older model cannot take. The system prompt, tools
// and what was said stay as sent.
func fit(model string, raw map[string]json.RawMessage) {
	if !olderModel(model) {
		return
	}
	delete(raw, "thinking")
	delete(raw, "context_management") // it manages thinking, which is now off
	var config map[string]json.RawMessage
	if json.Unmarshal(raw["output_config"], &config) == nil && config != nil {
		delete(config, "effort")
		if len(config) == 0 {
			delete(raw, "output_config")
		} else if data, err := json.Marshal(config); err == nil {
			raw["output_config"] = data
		}
	}
	var limit int
	if json.Unmarshal(raw["max_tokens"], &limit) == nil && limit > olderMaxTokens {
		raw["max_tokens"], _ = json.Marshal(olderMaxTokens)
	}
	fitMessages(raw)
}

type toolChange struct {
	Type string `json:"type"`
	Tool struct {
		Type       string          `json:"type"`
		Name       string          `json:"name"`
		Definition json.RawMessage `json:"definition"`
	} `json:"tool"`
}

// fitMessages turns system messages partway through the conversation into user
// ones. Tools they add or remove are applied to the tools list instead, so the
// model is offered what the original one was.
func fitMessages(raw map[string]json.RawMessage) {
	var messages, tools []map[string]json.RawMessage
	if json.Unmarshal(raw["messages"], &messages) != nil {
		return
	}
	_ = json.Unmarshal(raw["tools"], &tools)
	added, removed := map[string]bool{}, map[string]bool{}
	kept := messages[:0]
	changed := false
	for _, message := range messages {
		if string(message["role"]) != `"system"` {
			kept = append(kept, message)
			continue
		}
		changed = true
		message["role"] = json.RawMessage(`"user"`)
		delete(message, "output_config")
		var blocks []json.RawMessage
		if json.Unmarshal(message["content"], &blocks) != nil { // plain text
			kept = append(kept, message)
			continue
		}
		text := blocks[:0]
		for _, block := range blocks {
			var change toolChange
			_ = json.Unmarshal(block, &change)
			switch change.Type {
			case "tool_addition":
				name := change.Tool.Name
				if change.Tool.Type == "tool_definition" {
					var definition map[string]json.RawMessage
					if json.Unmarshal(change.Tool.Definition, &definition) != nil || json.Unmarshal(definition["name"], &name) != nil {
						continue
					}
					tools = append(without(tools, name), definition)
				}
				added[name], removed[name] = true, false
			case "tool_removal":
				removed[change.Tool.Name] = true
			default:
				text = append(text, block)
			}
		}
		if len(text) > 0 {
			message["content"] = encode(text)
			kept = append(kept, message)
		}
	}
	offered := []map[string]json.RawMessage{}
	for _, tool := range tools {
		var name string
		_ = json.Unmarshal(tool["name"], &name)
		deferred := string(tool["defer_loading"]) == "true"
		if removed[name] || (deferred && !added[name]) {
			changed = true
			continue
		}
		if _, ok := tool["defer_loading"]; ok {
			delete(tool, "defer_loading")
			changed = true
		}
		offered = append(offered, tool)
	}
	if !changed {
		return
	}
	raw["messages"] = encode(kept)
	if len(offered) > 0 {
		raw["tools"] = encode(offered)
	}
}

func without(tools []map[string]json.RawMessage, name string) []map[string]json.RawMessage {
	out := tools[:0]
	for _, tool := range tools {
		var n string
		if json.Unmarshal(tool["name"], &n) != nil || n != name {
			out = append(out, tool)
		}
	}
	return out
}

// encode writes JSON keeping <, > and & as the client sent them.
func encode(v any) json.RawMessage {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return nil
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}
