package vibe

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"time"
)

var telemetryID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
var telemetryName = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func toolByteCount(input any) (int, bool) {
	if input == nil {
		return 0, false
	}
	if text, ok := input.(string); ok {
		return len(text), true
	}
	encoded, err := json.Marshal(input)
	return len(encoded), err == nil
}

func toolObservations(req *ChatRequest, res *ChatResult, startedAt time.Time) map[string]any {
	if os.Getenv("USAGEFLOW_TOOL_ACTIVITY") == "0" {
		return nil
	}
	now := time.Now().UnixMilli()
	batch := map[string]any{"version": 1, "source": "sdk", "availableCount": len(req.Tools)}
	if telemetryID.MatchString(req.ToolSessionID) {
		batch["session"] = "client:" + req.ToolSessionID
	}
	if id := str(res.Raw["id"]); telemetryID.MatchString(id) {
		batch["response"] = id
	} else if telemetryID.MatchString(res.toolResponseID) {
		batch["response"] = res.toolResponseID
	}
	names := []string{}
	for _, tool := range req.Tools[:min(len(req.Tools), 128)] {
		t, _ := tool.(map[string]any)
		n := str(t["name"])
		if fn, ok := t["function"].(map[string]any); ok {
			n = str(fn["name"])
		}
		if telemetryName.MatchString(n) {
			names = append(names, n)
		}
	}
	batch["availableNames"] = names
	calls, results := []map[string]any{}, []map[string]any{}
	add := func(dst *[]map[string]any, id, name, kind, execution string, input any, at int64, failed, hosted bool) {
		if len(*dst) >= 128 || !telemetryID.MatchString(id) {
			return
		}
		item := map[string]any{"id": id, "kind": kind, "executionType": execution, "at": at}
		if telemetryName.MatchString(name) {
			item["name"] = name
		}
		if n, ok := toolByteCount(input); ok {
			item["bytes"] = n
		}
		if failed {
			item["failed"] = true
		}
		if hosted {
			item["hosted"] = true
		}
		*dst = append(*dst, item)
	}
	if req.Provider == ProviderAnthropic {
		blocks, _ := res.Raw["content"].([]any)
		for _, raw := range blocks {
			b, _ := raw.(map[string]any)
			kind := str(b["type"])
			switch {
			case kind == "server_tool_use" || kind == "mcp_tool_use":
				add(&calls, str(b["id"]), str(b["name"]), kind, "provider", b["input"], now, false, false)
			case strings.HasSuffix(kind, "_tool_result"):
				content, _ := b["content"].(map[string]any)
				flag, _ := b["is_error"].(bool)
				add(&results, str(b["tool_use_id"]), "", kind, "provider", b["content"], now, flag || strings.HasSuffix(str(content["type"]), "_error"), true)
			}
		}
	}
	kind := "function"
	if req.Provider == ProviderAnthropic {
		kind = "tool_use"
	}
	for _, call := range res.ToolCalls[:min(len(res.ToolCalls), 128)] {
		add(&calls, call.ID, call.Name, kind, "client", call.Input, now, false, false)
	}
	if req.Provider == ProviderAnthropic && len(req.Messages) > 0 {
		latest := req.Messages[len(req.Messages)-1]
		if latest.Role == "user" {
			for _, b := range anthropicResultBlocks(latest.Content) {
				if str(b["type"]) != "tool_result" {
					continue
				}
				failed, _ := b["is_error"].(bool)
				add(&results, str(b["tool_use_id"]), "", "tool_result", "client", b["content"], startedAt.UnixMilli(), failed, false)
			}
		}
	}
	batch["calls"], batch["results"] = calls, results
	if len(res.ToolCalls) > 128 {
		batch["dropped"] = len(res.ToolCalls) - 128
	}
	return batch
}

// Older Go clients expose text only. Newer clients can also forward
// structured Anthropic content blocks through the same message field.
func anthropicResultBlocks(content any) []map[string]any {
	switch blocks := content.(type) {
	case []map[string]any:
		return blocks[:min(len(blocks), 128)]
	case []any:
		out := make([]map[string]any, 0, min(len(blocks), 128))
		for _, block := range blocks[:min(len(blocks), 128)] {
			if values, ok := block.(map[string]any); ok {
				out = append(out, values)
			}
		}
		return out
	}
	return nil
}
