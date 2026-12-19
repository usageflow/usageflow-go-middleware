package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"testing"
)

func feed(t *testing.T, b *bridge, data string) {
	t.Helper()
	forward, err := b.processUpstream([]byte(data))
	if err != nil || !forward {
		t.Fatalf("forward=%v err=%v", forward, err)
	}
}
func TestThreadUsageLifecycle(t *testing.T) {
	f := &fakeSocket{}
	p := testPolicy(f)
	b := newBridge(context.Background(), nil, &bytes.Buffer{}, p, log.New(io.Discard, "", 0))
	b.clientRequests["1"] = "thread/start"
	feed(t, b, `{"id":1,"result":{"thread":{"id":"thread1"},"model":"gpt-big","modelProvider":"openai","reasoningEffort":"high"}}`)
	if !b.threads["thread1"].BaselineKnown {
		t.Fatal("new thread baseline must be known")
	}
	a := &allocation{ID: "one", Payload: map[string]any{"metadata": map[string]any{}}, Requested: intent{Model: "gpt-big", Effort: "high"}, Effective: intent{Model: "gpt-fast", Effort: "low"}}
	b.active["thread1"] = &activeTurn{Allocation: a, ThreadID: "thread1", RequestID: "2"}
	feed(t, b, `{"id":2,"result":{"turn":{"id":"turn1"}}}`)
	feed(t, b, `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread1","turnId":"turn1","tokenUsage":{"total":{"inputTokens":90,"outputTokens":10,"totalTokens":100}}}}`)
	feed(t, b, `{"method":"turn/completed","params":{"threadId":"thread1","turn":{"id":"turn1","status":"completed"}}}`)
	if f.settle == nil || f.settle.Payload.(map[string]any)["amount"] != int64(100) {
		t.Fatal("incorrect first settlement")
	}
	if b.active["thread1"] != nil {
		t.Fatal("turn not closed")
	}
	// Next turn uses the prior total as the baseline: settle the delta, not all thread tokens.
	a2 := &allocation{ID: "two", Payload: map[string]any{"metadata": map[string]any{}}, Requested: intent{Model: "gpt-fast"}, Effective: intent{Model: "gpt-fast"}}
	base := b.threads["thread1"].Total
	b.active["thread1"] = &activeTurn{Allocation: a2, ThreadID: "thread1", TurnID: "turn2", Baseline: base, Latest: base}
	feed(t, b, `{"method":"thread/tokenUsage/updated","params":{"threadId":"thread1","turnId":"turn2","tokenUsage":{"total":{"inputTokens":110,"outputTokens":15,"totalTokens":125}}}}`)
	feed(t, b, `{"method":"turn/completed","params":{"threadId":"thread1","turn":{"id":"turn2","status":"completed"}}}`)
	if f.settle.Payload.(map[string]any)["amount"] != int64(25) {
		t.Fatal("double-counted prior turn")
	}
}
func TestMissingUsageDoesNotSettle(t *testing.T) {
	f := &fakeSocket{}
	b := newBridge(context.Background(), nil, &bytes.Buffer{}, testPolicy(f), log.New(io.Discard, "", 0))
	b.threads["t"] = &threadState{BaselineKnown: true}
	b.active["t"] = &activeTurn{Allocation: &allocation{ID: "a"}, ThreadID: "t", TurnID: "v"}
	feed(t, b, `{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"v","status":"completed"}}}`)
	if f.settle != nil || b.threads["t"].BaselineKnown {
		t.Fatal("missing usage must not be fabricated")
	}
}
