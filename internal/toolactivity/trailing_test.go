package toolactivity

import (
	"net/http"
	"testing"
	"time"
)

func TestResultFollowedBySystemMessage(t *testing.T) {
	body := `{"messages":[
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_old","content":"old"}]},
	{"role":"assistant","content":[{"type":"tool_use","id":"toolu_new","name":"Read"}]},
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_new","content":"hello"}]},
	{"role":"system","content":"reminder"}]}`
	got := Request([]byte(body), Anthropic, http.Header{}, time.Now()).Results
	if len(got) != 1 || got[0].ID != "toolu_new" {
		t.Fatalf("want only toolu_new, got %+v", got)
	}
}

func TestResultTokenShare(t *testing.T) {
	n := 250
	b := &Batch{Results: []Observation{{ID: "toolu_a", Bytes: &n}}}
	b.Estimate(Size{Total: 1000, History: 300}, 4000, 10)
	if b.Results[0].Tokens != 1000 || b.Tokens.Input != 4000 {
		t.Fatalf("got %+v %+v", b.Results[0], b.Tokens)
	}
}
