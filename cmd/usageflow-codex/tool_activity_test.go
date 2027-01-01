package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"strings"
	"testing"
)

func TestNativeCodexToolActivity(t *testing.T) {
	bridge := newBridge(context.Background(), nil, io.Discard, policyClient{}, log.New(io.Discard, "", 0))
	turn := &allocation{Tools: turnToolBatch("test_thread")}
	bridge.active["test_thread"] = &activeTurn{Allocation: turn, TurnID: "active_turn"}
	for _, event := range []string{
		`{"method":"item/started","params":{"threadId":"test_thread","turnId":"active_turn","item":{"type":"commandExecution","id":"tool_terminal","command":"fixture-command","cwd":"fixture-path","status":"inProgress"}}}`,
		`{"method":"item/started","params":{"threadId":"test_thread","turnId":"active_turn","item":{"type":"mcpToolCall","id":"tool_mcp","tool":"read_file","arguments":{"data":"fixture-argument"},"status":"inProgress"}}}`,
		`{"method":"item/completed","params":{"threadId":"test_thread","turnId":"active_turn","item":{"type":"commandExecution","id":"tool_terminal","command":"fixture-command","aggregatedOutput":"fixture-output","status":"failed"}}}`,
		`{"method":"item/completed","params":{"threadId":"test_thread","turnId":"wrong_turn","item":{"type":"mcpToolCall","id":"tool_mcp","tool":"read_file","status":"completed"}}}`,
		`{"method":"item/completed","params":{"threadId":"test_thread","turnId":"active_turn","item":{"type":"commandExecution","id":"tool_terminal","status":"failed"}}}`,
	} {
		forward, err := bridge.processUpstream([]byte(event))
		if err != nil || !forward {
			t.Fatalf("tool event changed bridge forwarding: %t %v", forward, err)
		}
	}
	turn.Tools.finish("interrupted")
	if len(turn.Tools.Calls) != 2 || len(turn.Tools.Results) != 1 || !turn.Tools.Results[0].Failed ||
		turn.Tools.Calls[0].Partial || !turn.Tools.Calls[1].Partial || turn.Tools.Session != "codex:test_thread" {
		t.Fatalf("unexpected turn observations: %+v", turn.Tools)
	}
	wire, err := json.Marshal(turn.Tools)
	if err != nil || strings.Contains(string(wire), "fixture-") {
		t.Fatal("raw Codex tool data entered tool telemetry")
	}
}
