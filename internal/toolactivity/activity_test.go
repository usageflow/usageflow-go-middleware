package toolactivity

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

var observedAt = time.Unix(1_990_000_000, 0)

func TestAnthropicRequestAndResponse(t *testing.T) {
	wire := []byte(`{"metadata":{"user_id":"{\"session_id\":\"probe_session\",\"account_uuid\":\"ignored\"}"},"tools":[{"name":"Read","input_schema":{"private":"omit"}},{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"stale","content":"old"}]},{"role":"assistant","content":[{"type":"tool_use","id":"replay","name":"Edit"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"current","is_error":true,"content":"private-result"}]}]}`)
	b := Request(wire, Anthropic, nil, observedAt)
	b.JSON([]byte(`{"id":"msg_test","content":[{"type":"tool_use","id":"toolu_one","name":"Read","input":{"n":"private-argument"}},{"type":"server_tool_use","id":"srvtoolu_two","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_two","content":{"type":"web_search_tool_result_error","error_code":"unavailable"}}]}`), Anthropic, observedAt)
	if b.Session != "claude:probe_session" || b.AvailableCount != 2 || len(b.Calls) != 2 || len(b.Results) != 2 {
		t.Fatalf("unexpected observations: %+v", b)
	}
	if b.Results[0].ID != "current" || !b.Results[0].Failed || b.Calls[1].Execution != "provider" || !b.Results[1].Hosted || !b.Results[1].Failed {
		t.Fatalf("unexpected results: %+v", b.Results)
	}
	summary, err := json.Marshal(b)
	if err != nil || strings.Contains(string(summary), "private") || strings.Contains(string(summary), "ignored") {
		t.Fatal("unexpected content in tool observation")
	}
}

func TestAnthropicStreamPreservesInterruptedParallelCalls(t *testing.T) {
	b := Request([]byte(`{}`), Anthropic, nil, observedAt)
	s := NewStream(b, Anthropic)
	for _, event := range []string{
		`{"type":"message_start","message":{"id":"msg_parallel"}}`,
		`{"type":"content_block_start","index":7,"content_block":{"type":"tool_use","id":"toolu_read","name":"Read","input":{}}}`,
		`{"type":"content_block_start","index":14,"content_block":{"type":"tool_use","id":"toolu_edit","name":"Edit","input":{}}}`,
		`{"type":"content_block_delta","index":7,"delta":{"type":"input_json_delta","partial_json":"{\"one\":"}}`,
		`{"type":"content_block_delta","index":7,"delta":{"type":"input_json_delta","partial_json":"true}"}}`,
		`{"type":"content_block_stop","index":7}`,
	} {
		wire := []byte("event: content\r\ndata: " + event + "\r\n\r\n")
		for _, octet := range wire {
			s.Feed([]byte{octet})
		}
	}
	s.Finish()
	if !b.Partial || len(b.Calls) != 2 || b.Calls[0].Partial || !b.Calls[1].Partial || b.Calls[0].Bytes == nil || *b.Calls[0].Bytes != 12 {
		t.Fatalf("unexpected stream observations: %+v", b)
	}
}

func TestOpenAIResponsesResultReferencesAndCustomStream(t *testing.T) {
	b := Request([]byte(`{"previous_response_id":"resp_before","tools":[{"type":"function","name":"read_file"}],"input":[{"type":"function_call_output","call_id":"replayed","output":"old"},{"role":"assistant","content":"irrelevant"},{"type":"custom_tool_call_output","call_id":"call_recent","output":"ok"}]}`), Responses, nil, observedAt)
	s := NewStream(b, Responses)
	for _, e := range []string{
		`{"type":"response.created","response":{"id":"resp_current"}}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"custom_tool_call","id":"item_other","call_id":"call_custom","name":"apply_patch","input":""}}`,
		`{"type":"response.custom_tool_call_input.delta","output_index":2,"delta":"abc"}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"custom_tool_call","id":"item_other","call_id":"call_custom","name":"apply_patch","input":"abcdef"}}`,
		`{"type":"response.output_item.done","output_index":3,"item":{"type":"web_search_call","id":"ws_hosted","status":"completed"}}`,
		`{"type":"response.completed","response":{"id":"resp_current"}}`,
	} {
		s.Event([]byte(e), observedAt)
	}
	s.Finish()
	if b.Previous != "resp_before" || b.Response != "resp_current" || len(b.Calls) != 2 || len(b.Results) != 2 || b.Results[0].ID != "call_recent" || b.Calls[0].ID != "call_custom" || *b.Calls[0].Bytes != 6 || !b.Results[1].Hosted {
		t.Fatalf("unexpected observations: %+v", b)
	}

	b = Request([]byte(`{"conversation":{"id":"conv_sdk"}}`), Responses, nil, observedAt)
	b.JSON([]byte(`{"id":"resp_json","output":[{"type":"function_call","id":"different","call_id":"call_123","name":"lookup","arguments":"{}"}]}`), Responses, observedAt)
	if b.Session != "conversation:conv_sdk" || len(b.Calls) != 1 || b.Calls[0].ID != "call_123" {
		t.Fatalf("invalid Responses JSON observations: %+v", b)
	}
}

func TestOpenAIChatStreamFragmentsAndMultipleChoices(t *testing.T) {
	headers := http.Header{"X-Usageflow-Session-Id": {"probe"}}
	b := Request([]byte(`{"messages":[{"role":"tool","tool_call_id":"old","content":"old"},{"role":"assistant","content":null},{"role":"tool","tool_call_id":"call_result","content":"probe"}]}`), Chat, headers, observedAt)
	s := NewStream(b, Chat)
	for _, e := range []string{
		`{"id":"chatcmpl_a","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_","arguments":"{\"p\":"}}]}},{"index":1,"delta":{"tool_calls":[{"index":0,"id":"call_b","type":"function","function":{"name":"Mystery","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"file","arguments":"1}"}}]},"finish_reason":"tool_calls"},{"index":1,"delta":{},"finish_reason":"length"}]}`,
		`[DONE]`,
	} {
		s.Event([]byte(e), observedAt)
	}
	s.Finish()
	if b.Session != "client:probe" || b.Response != "chatcmpl_a" || len(b.Results) != 1 || len(b.Calls) != 2 ||
		b.Calls[0].Name != "read_file" || *b.Calls[0].Bytes != 7 || b.Calls[0].Partial || !b.Calls[1].Partial {
		t.Fatalf("unexpected Chat stream observations: %+v", b)
	}

	b = Request([]byte(`{}`), Chat, nil, observedAt)
	b.JSON([]byte(`{"id":"chatcmpl_json","choices":[{"message":{"tool_calls":[{"id":"call_json","type":"function","function":{"name":"search","arguments":"{}"}}]}}]}`), Chat, observedAt)
	if len(b.Calls) != 1 || b.Calls[0].Name != "search" || b.Session != "" {
		t.Fatalf("unexpected Chat JSON observations: %+v", b)
	}
}

func TestOversizeSSERecoversAtNextEvent(t *testing.T) {
	b := Request([]byte(`{}`), Anthropic, nil, observedAt)
	s := NewStream(b, Anthropic)
	s.Feed([]byte("data: " + strings.Repeat("x", maxEvent) + "\n\n"))
	s.Feed([]byte("data: {\"type\":\"message_stop\"}\n\n"))
	s.Finish()
	if !s.Ended() || !b.Partial || b.ParserFailures != 1 {
		t.Fatalf("oversize event prevented recovery: %+v", b)
	}
}
