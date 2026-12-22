package vibe

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatToolMetadataAndGatewayOwnership(t *testing.T) {
	t.Setenv("USAGEFLOW_TOOL_ACTIVITY", "1")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/chat/completions", r.URL.Path)
		_, _ = io.WriteString(w, `{"id":"chatcmpl_test","choices":[{"message":{"tool_calls":[{"id":"call_test","type":"function","function":{"name":"read_file","arguments":"{\"input\":\"fixture-private-argument\"}"}}]}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}))
	defer provider.Close()

	socket := &mockSocket{}
	client := newWithTransport(Options{OpenAIAPIKey: "fixture", OpenAIBaseURL: provider.URL}, socket)
	req := ChatRequest{
		Provider: ProviderOpenAI, Model: "gpt-test", Identity: "test", Workflow: "tools",
		Messages: []Message{{Role: "user", Content: "fixture-private-prompt"}},
		Tools: []any{map[string]any{"function": map[string]any{
			"name": "read_file", "description": "fixture-private-description",
		}}},
		ToolSessionID: "test_session",
	}
	result, err := client.Chat(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, result.ToolCalls, 1)
	require.Equal(t, []string{"request_for_allocation", "use_allocation"}, socket.types())
	payload := socket.sent[1].Payload.(map[string]any)["metadata"].(map[string]any)["toolTelemetry"]
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "client:test_session")
	require.Contains(t, string(encoded), "call_test")
	require.False(t, strings.Contains(string(encoded), "fixture-private"))

	req.ProxyMetered = true
	_, err = client.Chat(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, socket.sent, 2)
	stream, err := client.Stream(context.Background(), req)
	require.NoError(t, err)
	for range stream.Text {
	}
	_, err = stream.Result()
	require.NoError(t, err)
	require.Len(t, socket.sent, 2, "SDK must leave metering to the configured gateway")
}
