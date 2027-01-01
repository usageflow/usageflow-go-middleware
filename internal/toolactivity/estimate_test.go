package toolactivity

import (
	"strings"
	"testing"
)

func TestEstimateSplitsInputByByteShare(t *testing.T) {
	body := `{"system":"` + strings.Repeat("s", 1000) + `","tools":[{"name":"Read","description":"` + strings.Repeat("d", 1000) + `"}],` +
		`"messages":[{"role":"user","content":[{"type":"tool_result","content":"` + strings.Repeat("r", 1000) + `"},{"type":"image","source":{"type":"base64","data":"` + strings.Repeat("A", 100000) + `"}}]}]}`
	size := Measure([]byte(body))
	if size.Total > 12000 {
		t.Fatalf("base64 data was counted: %+v", size)
	}
	n := 7
	b := &Batch{Calls: []Observation{{Bytes: &n}, {Bytes: &n}}}
	b.Estimate(size, 9000, 1)
	if b.Tokens.Definitions < 800 || b.Tokens.History < 800 || b.Tokens.Arguments != 1 {
		t.Fatalf("%+v", b.Tokens)
	}
}
