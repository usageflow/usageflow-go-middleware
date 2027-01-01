// Package toolactivity observes provider wire metadata without changing the wire.
package toolactivity

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Protocol string

const (
	Anthropic Protocol = "anthropic"
	Responses Protocol = "responses"
	Chat      Protocol = "chat_completions"
	MaxBody            = 4 << 20
	maxEvent           = 256 << 10
	maxTools           = 128
	maxSize            = 64 << 20
)

type Batch struct {
	Version             int      `json:"version"`
	Source              string   `json:"source"`
	AvailabilityUnknown bool     `json:"availabilityUnknown,omitempty"`
	AvailableCount      int      `json:"availableCount"`
	AvailableNames      []string `json:"availableNames,omitempty"`
	// Deferred lists the positions in AvailableNames of tools the client marked
	// defer_loading: the model does not see their definitions until it looks for
	// them. DeferredCount covers all tools, also those past the name limit.
	Deferred       []int         `json:"deferred,omitempty"`
	DeferredCount  int           `json:"deferredCount,omitempty"`
	Withheld       []string      `json:"withheld,omitempty"` // tool policy patterns in force
	Session        string        `json:"session,omitempty"`
	Response       string        `json:"response,omitempty"`
	Previous       string        `json:"previous,omitempty"`
	Partial        bool          `json:"partial,omitempty"`
	ParserFailures int           `json:"parserFailures,omitempty"`
	Dropped        int           `json:"dropped,omitempty"`
	Calls          []Observation `json:"calls,omitempty"`
	Results        []Observation `json:"results,omitempty"`
	Tokens         *Tokens       `json:"estimatedTokens,omitempty"`
}

type Observation struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Execution string `json:"executionType,omitempty"`
	Bytes     *int   `json:"bytes,omitempty"`
	At        int64  `json:"at"`
	Failed    bool   `json:"failed,omitempty"`
	Partial   bool   `json:"partial,omitempty"`
	Hosted    bool   `json:"hosted,omitempty"`
	Blocked   bool   `json:"blocked,omitempty"`         // withheld from the client; never ran
	Tokens    int    `json:"estimatedTokens,omitempty"` // results only
	// RunMs is the tool's run time as the client measured it, without approval
	// waits. RunGrouped marks one of several calls of the same tool in one batch:
	// the client gives times by name, so they add up but may be swapped.
	RunMs      *int64  `json:"runMs,omitempty"`
	RunGrouped bool    `json:"runGrouped,omitempty"`
	Repeat     *Repeat `json:"repeat,omitempty"`
	// Intents and Programs describe a shell command from fixed lists. See intent.go.
	Intents  []string `json:"intents,omitempty"`
	Programs []string `json:"programs,omitempty"`
}

func valid(s string, limit int, extra string) string {
	if len(s) == 0 || len(s) > limit {
		return ""
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune(extra, c)) {
			return ""
		}
	}
	return s
}

func ModelIdentifier(model string) bool { return valid(model, 180, "_-.:") != "" }

func id(s string) string   { return valid(s, 160, "_-") }
func name(s string) string { return valid(s, 128, "_-.:") }

type block struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	CallID     string          `json:"call_id"`
	ToolUseID  string          `json:"tool_use_id"`
	ToolCallID string          `json:"tool_call_id"`
	Name       string          `json:"name"`
	Role       string          `json:"role"`
	Status     string          `json:"status"`
	Error      json.RawMessage `json:"error"`
	IsError    bool            `json:"is_error"`
	Input      json.RawMessage `json:"input"`
	Arguments  json.RawMessage `json:"arguments"`
	Content    json.RawMessage `json:"content"`
	Output     json.RawMessage `json:"output"`
	Action     json.RawMessage `json:"action"`
	Function   *block          `json:"function"`
	Custom     *block          `json:"custom"`
	ToolCalls  []block         `json:"tool_calls"`
	Index      int             `json:"index"`
	Tools      []block         `json:"tools"` // members of a namespace
	Defer      bool            `json:"defer_loading"`
}

// declared lists tool definitions, counting a namespace's members.
func declared(tools []block) []block {
	var out []block
	for _, tool := range tools {
		if tool.Type == "namespace" {
			out = append(out, tool.Tools...)
			continue
		}
		out = append(out, tool)
	}
	return out
}

func size(raw json.RawMessage) *int {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	n := len(raw)
	if raw[0] == '"' {
		var decoded string
		if json.Unmarshal(raw, &decoded) != nil {
			return nil
		}
		n = len(decoded)
	}
	return &n
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (b *Batch) failure() {
	b.ParserFailures = min(b.ParserFailures+1, 1000)
	b.Partial = true
}

func (b *Batch) add(dst *[]Observation, item Observation) {
	item.ID, item.Name, item.Kind = id(item.ID), name(item.Name), valid(item.Kind, 64, "_-")
	if item.ID == "" || len(*dst) >= maxTools {
		b.Dropped = min(b.Dropped+1, 1000)
		b.Partial = true
		return
	}
	for _, old := range *dst {
		if old.ID == item.ID && old.Hosted == item.Hosted {
			return
		}
	}
	*dst = append(*dst, item)
}

// Request observes only the latest tool result batch. Replayed assistant tool
// requests are never observations of calls.
func Request(wire []byte, protocol Protocol, headers http.Header, now time.Time) *Batch {
	return Observe(wire, protocol, headers, now, nil)
}

// Observe is Request that also looks for repeated calls when turn is not nil.
func Observe(wire []byte, protocol Protocol, headers http.Header, now time.Time, turn *Turn) *Batch {
	b := &Batch{Version: 1, Source: "proxy"}
	if len(wire) > MaxBody {
		b.Dropped, b.Partial, b.AvailabilityUnknown = 1, true, true
		return b
	}
	var request struct {
		Tools        []block         `json:"tools"`
		Messages     []block         `json:"messages"`
		Input        json.RawMessage `json:"input"`
		Conversation json.RawMessage `json:"conversation"`
		Management   json.RawMessage `json:"context_management"`
		Previous     string          `json:"previous_response_id"`
		Metadata     struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if json.Unmarshal(wire, &request) != nil {
		b.AvailabilityUnknown = true
		b.failure()
		return b
	}
	if value := id(headers.Get("X-UsageFlow-Session-Id")); value != "" {
		b.Session = "client:" + value
	}
	tools := declared(request.Tools)
	var input []struct {
		Type  string  `json:"type"`
		Tools []block `json:"tools"`
	}
	if protocol == Responses && json.Unmarshal(request.Input, &input) == nil {
		for _, item := range input {
			if item.Type == "additional_tools" {
				tools = append(tools, declared(item.Tools)...)
			}
		}
	}
	b.AvailableCount = len(tools)
	for i, tool := range tools {
		if tool.Defer {
			b.DeferredCount++
		}
		if i >= maxTools {
			continue
		}
		n := tool.Name
		if tool.Function != nil {
			n = tool.Function.Name
		}
		if tool.Custom != nil {
			n = tool.Custom.Name
		}
		if n = name(first(n, tool.Type)); n != "" {
			if tool.Defer {
				b.Deferred = append(b.Deferred, len(b.AvailableNames))
			}
			b.AvailableNames = append(b.AvailableNames, n)
		}
	}
	stamp := now.UnixMilli()
	switch protocol {
	case Anthropic:
		if b.Session == "" {
			// Claude Code sends a structured user_id with session_id. Ignore
			// the remaining fields, which may identify the user or device.
			var client struct {
				Session string `json:"session_id"`
			}
			value := headers.Get("X-Claude-Code-Session-Id")
			if value == "" && len(request.Metadata.UserID) <= 1024 {
				_ = json.Unmarshal([]byte(request.Metadata.UserID), &client)
				value = client.Session
			}
			if value = id(value); value != "" {
				b.Session = "claude:" + value
			}
		}
		// Results sit in the user turns since the model last spoke. Claude Code can
		// put system messages after them, so the last message alone is not enough.
		i := len(request.Messages) - 1
		for ; i >= 0 && request.Messages[i].Role != "assistant"; i-- {
			var content []block
			if request.Messages[i].Role != "user" || json.Unmarshal(request.Messages[i].Content, &content) != nil {
				continue
			}
			for _, part := range content {
				if part.Type == "tool_result" {
					b.add(&b.Results, Observation{ID: part.ToolUseID, At: stamp, Failed: part.IsError, Bytes: size(part.Content)})
				}
			}
		}
		if value := headers.Get("X-Claude-Code-Prev-Tool-Durations"); value != "" && i >= 0 && len(b.Results) > 0 {
			b.runTimes(value, request.Messages[i].Content)
		}
		if turn != nil {
			answers := turn.observe(request.Messages, request.Management, now)
			for i, result := range b.Results {
				b.Results[i].Repeat = answers[result.ID]
			}
		}
	case Chat:
		for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role == "tool"; i-- {
			msg := request.Messages[i]
			b.add(&b.Results, Observation{ID: msg.ToolCallID, At: stamp, Bytes: size(msg.Content)})
		}
	case Responses:
		b.Previous = id(request.Previous)
		if b.Session == "" {
			var conversation string
			if json.Unmarshal(request.Conversation, &conversation) != nil {
				var ref struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(request.Conversation, &ref)
				conversation = ref.ID
			}
			if conversation = id(conversation); conversation != "" {
				b.Session = "conversation:" + conversation
			} else if value := id(first(headers.Get("session-id"), headers.Get("session_id"))); value != "" {
				b.Session = "codex:" + value
			}
		}
		var input []block
		if json.Unmarshal(request.Input, &input) == nil {
			for i := len(input) - 1; i >= 0; i-- {
				item := input[i]
				switch item.Type {
				case "function_call_output", "custom_tool_call_output", "computer_call_output", "shell_call_output", "local_shell_call_output", "apply_patch_call_output":
					b.add(&b.Results, Observation{ID: item.CallID, At: stamp, Bytes: size(item.Output), Failed: failed(item.Status, item.Error)})
				default:
					return b
				}
			}
		}
	}
	return b
}

// runTimes puts Claude Code's measured run times on the results they belong to.
// The header lists them by tool name, in the order results were collected, and
// leaves out calls that did not run, so a name counts only when it has as many
// times as results.
func (b *Batch) runTimes(header string, assistant json.RawMessage) {
	var calls []block
	if len(header) > 8<<10 || json.Unmarshal(assistant, &calls) != nil {
		return
	}
	times := map[string][]int64{}
	for _, entry := range strings.SplitN(header, ";", 65) {
		encoded, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		tool, err := url.PathUnescape(encoded)
		ms, parseErr := strconv.ParseInt(value, 10, 64)
		if !ok || err != nil || parseErr != nil || ms < 0 {
			return // not the format this was written for
		}
		times[tool] = append(times[tool], ms)
	}
	names := make(map[string]string, len(calls))
	for _, part := range calls {
		if part.Type == "tool_use" {
			names[part.ID] = part.Name
		}
	}
	results := map[string][]int{}
	for i := range b.Results {
		if tool := names[b.Results[i].ID]; tool != "" {
			results[tool] = append(results[tool], i)
		}
	}
	for tool, at := range results {
		if len(at) != len(times[tool]) {
			continue
		}
		for n, i := range at {
			b.Results[i].RunMs, b.Results[i].RunGrouped = &times[tool][n], len(at) > 1
		}
	}
}

// Merge adds what the request said to what the response said. The request is
// read in the background, while its response already streams.
func (b *Batch) Merge(request *Batch) {
	b.AvailabilityUnknown, b.AvailableCount, b.AvailableNames = request.AvailabilityUnknown, request.AvailableCount, request.AvailableNames
	b.Deferred, b.DeferredCount = request.Deferred, request.DeferredCount
	b.Session, b.Previous = request.Session, request.Previous
	b.Partial = b.Partial || request.Partial
	b.ParserFailures = min(b.ParserFailures+request.ParserFailures, 1000)
	b.Dropped = min(b.Dropped+request.Dropped, 1000)
	hosted := b.Results
	b.Results = request.Results
	for _, item := range hosted {
		b.add(&b.Results, item)
	}
}

func failed(status string, explicit json.RawMessage) bool {
	return status == "failed" || status == "error" || (len(explicit) != 0 && string(explicit) != "null")
}

func anthropicResult(part block) bool {
	return part.Type != "tool_result" && part.ToolUseID != "" &&
		(strings.HasSuffix(part.Type, "_tool_result") || part.Type == "mcp_tool_result" || part.Type == "advisor_redacted_result")
}

func (b *Batch) hostedResult(part block, stamp int64) {
	var content struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(part.Content, &content)
	b.add(&b.Results, Observation{ID: part.ToolUseID, At: stamp, Hosted: true, Bytes: size(part.Content),
		Failed: part.IsError || strings.HasSuffix(content.Type, "_error")})
}

func call(part block, protocol Protocol, stamp int64) Observation {
	item := Observation{At: stamp, ID: part.ID, Name: part.Name, Kind: part.Type, Execution: "client"}
	switch protocol {
	case Anthropic:
		switch part.Type {
		case "tool_use":
		case "server_tool_use", "mcp_tool_use":
			item.Execution = "provider"
		default:
			return Observation{}
		}
		item.Bytes = size(part.Input)
	case Chat:
		if part.Function != nil {
			item.Name, item.Bytes = part.Function.Name, size(part.Function.Arguments)
		} else if part.Custom != nil {
			item.Name, item.Bytes = part.Custom.Name, size(part.Custom.Input)
		} else if part.Type != "function" && part.Type != "custom" {
			return Observation{}
		}
	case Responses:
		switch part.Type {
		case "function_call", "custom_tool_call", "computer_call", "shell_call", "local_shell_call", "apply_patch_call":
			item.ID = part.CallID
			item.Bytes = size(part.Arguments)
			if item.Bytes == nil {
				item.Bytes = size(part.Input)
			}
			if item.Bytes == nil {
				item.Bytes = size(part.Action)
			}
		case "web_search_call", "file_search_call", "code_interpreter_call", "image_generation_call", "mcp_call":
			item.Execution = "provider"
			item.Bytes = size(part.Arguments)
		default:
			return Observation{}
		}
		item.Name = first(item.Name, strings.TrimSuffix(part.Type, "_call"))
	}
	return item
}
