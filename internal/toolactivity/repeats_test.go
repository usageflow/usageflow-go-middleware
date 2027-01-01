package toolactivity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

type use struct{ name, input, result string }

// talk builds a conversation one assistant step at a time and observes it like
// the gateway does.
type talk struct {
	t          *testing.T
	r          *Repeats
	agent      string
	messages   []map[string]any
	management string
	n          int
	now        time.Time
}

func newTalk(t *testing.T, r *Repeats, agent string) *talk {
	return &talk{t: t, r: r, agent: agent, now: time.Now(), messages: []map[string]any{{"role": "user", "content": "go"}}}
}

func (c *talk) add(uses ...use) []string {
	var calls, results []any
	var ids []string
	for _, u := range uses {
		c.n++
		id := fmt.Sprintf("toolu_%s%04d", c.agent, c.n)
		ids = append(ids, id)
		calls = append(calls, map[string]any{"type": "tool_use", "id": id, "name": u.name, "input": json.RawMessage(u.input)})
		text, failed := strings.CutPrefix(u.result, "!")
		results = append(results, map[string]any{"type": "tool_result", "tool_use_id": id, "content": text, "is_error": failed})
	}
	c.messages = append(c.messages, map[string]any{"role": "assistant", "content": calls}, map[string]any{"role": "user", "content": results})
	return ids
}

func (c *talk) send() map[string]*Repeat {
	c.t.Helper()
	body := map[string]any{"messages": c.messages}
	if c.management != "" {
		body["context_management"] = json.RawMessage(c.management)
	}
	wire, _ := json.Marshal(body)
	turn := c.r.Enter("s", c.agent, c.now)
	defer turn.Leave()
	turn.Wait()
	b := Observe(wire, Anthropic, http.Header{}, c.now, turn)
	sent, _ := json.Marshal(b)
	if strings.Contains(string(sent), "SECRET") {
		c.t.Fatalf("content left the machine: %s", sent)
	}
	out := map[string]*Repeat{}
	for _, item := range b.Results {
		out[item.ID] = item.Repeat
	}
	return out
}

// step sends one step and describes the answer for its first call.
func (c *talk) step(uses ...use) string {
	c.t.Helper()
	ids := c.add(uses...)
	return describe(c.send()[ids[0]])
}

func describe(r *Repeat) string {
	if r == nil {
		return "none"
	}
	word := func(b *bool, yes, no string) string {
		if b == nil {
			return "?"
		}
		return map[bool]string{true: yes, false: no}[*b]
	}
	return fmt.Sprintf("%s %s %s", r.Of[len(r.Of)-4:], word(r.Same, "same", "different"), word(r.Edited, "edited", "unedited"))
}

var long = strings.Repeat("SECRET content line\n", 40)

func read(path, result string) use {
	return use{"Read", `{"file_path":"/SECRET/` + path + `"}`, result}
}
func bash(command, result string) use {
	in, _ := json.Marshal(map[string]string{"command": command, "description": fmt.Sprint(time.Now().UnixNano())})
	return use{"Bash", string(in), result}
}
func edit(path string) use { return use{"Edit", `{"file_path":"/SECRET/` + path + `"}`, "ok"} }

func TestRepeats(t *testing.T) {
	for _, c := range []struct {
		name  string
		steps [][]use
		want  string // for the first call of the last step
	}{
		{"unchanged file", [][]use{{read("a", long)}, {read("b", long)}, {read("a", long)}}, "0001 same unedited"},
		{"edited file", [][]use{{read("a", long)}, {edit("a")}, {read("a", long+"x")}}, "0001 different edited"},
		{"another file edited", [][]use{{read("a", long)}, {edit("b")}, {read("a", long)}}, "0001 same unedited"},
		{"failed edit", [][]use{{read("a", long)}, {{"Edit", `{"file_path":"/SECRET/a"}`, "!no match"}}, {read("a", long)}}, "0001 same unedited"},
		{"other range", [][]use{{read("a", long)}, {{"Read", `{"file_path":"/SECRET/a","offset":50}`, long}}}, "none"},
		{"together", [][]use{{read("a", long), read("a", long)}}, "none"},
		{"command", [][]use{{bash("go test", "SECRET ok")}, {bash("go test", "SECRET ok")}}, "0001 same unedited"},
		{"command after edit", [][]use{{bash("go test", "x")}, {edit("a")}, {bash("go test", "y")}}, "0001 different edited"},
		{"same failure", [][]use{{bash("go test", "!Exit code 1\nSECRET")}, {bash("go test", "!Exit code 1\nSECRET")}}, "0001 same unedited"},
		{"failure then success", [][]use{{bash("go test", "!Exit code 1")}, {bash("go test", "Exit code 1")}}, "0001 different unedited"},
		{"refused first", [][]use{{bash("go test", "!The user doesn't want to proceed")}, {bash("go test", "ok")}}, "none"},
		// What ran in between may have written files.
		{"command between", [][]use{{read("a", long)}, {bash("make gen", "")}, {read("a", long)}}, "0001 same ?"},
		{"harmless command between", [][]use{{read("a", long)}, {bash("git status | head", "")}, {read("a", long)}}, "0001 same unedited"},
		{"redirect between", [][]use{{read("a", long)}, {bash("echo x > /SECRET/a", "")}, {read("a", long)}}, "0001 same ?"},
		{"unknown tool between", [][]use{{read("a", long)}, {{"mcp__x__y", `{}`, ""}}, {read("a", long)}}, "0001 same ?"},
		{"edit at the same time", [][]use{{read("a", long)}, {read("a", long), edit("a")}}, "0001 same ?"},
		{"edit next to the first", [][]use{{read("a", long), edit("a")}, {read("a", long)}}, "0001 same ?"},
		{"background command", [][]use{{{"Bash", `{"command":"npm run dev","run_in_background":true}`, "x"}}, {read("a", long)}, {read("a", long)}}, "0002 same ?"},
		// The same words in another directory are another command.
		{"moved", [][]use{{bash("ls", "a")}, {bash("cd sub", "")}, {bash("ls", "a")}}, "none"},
		{"own directory", [][]use{{bash("cd /x && go test", "a")}, {bash("cd /y && ls", "")}, {bash("cd /x && go test", "a")}}, "0001 same ?"},
		// Texts that are not the tool's output cannot be compared.
		{"short note", [][]use{{read("a", long)}, {read("a", "File unchanged")}}, "0001 ? unedited"},
		{"output saved elsewhere", [][]use{{bash("t", "<persisted-output>\n/1")}, {bash("t", "<persisted-output>\n/2")}}, "0001 ? unedited"},
		{"client note", [][]use{{read("a", long)}, {read("a", long+"\n<system-reminder>\nnote\n</system-reminder>\n")}}, "0001 same unedited"},
	} {
		// Observed request by request, and from the history alone after a restart.
		live, restarted := newTalk(t, NewRepeats(), ""), newTalk(t, NewRepeats(), "")
		got, ids := "", []string(nil)
		for _, step := range c.steps {
			got = live.step(step...)
			ids = restarted.add(step...)
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
		if again := describe(live.send()[ids[0]]); again != c.want {
			t.Errorf("%s, sent again: %s", c.name, again)
		}
		if got := describe(restarted.send()[ids[0]]); got != c.want {
			t.Errorf("%s, from history: %s", c.name, got)
		}
	}
}

func TestRepeatNeedsTheEarlierResult(t *testing.T) {
	for name, forget := range map[string]func(*talk){
		"compacted": func(c *talk) { c.messages = []map[string]any{{"role": "user", "content": "summary"}} },
		"cleared": func(c *talk) {
			c.messages[2]["content"].([]any)[0].(map[string]any)["content"] = "[Old tool result content cleared]"
		},
		"cleared by the provider": func(c *talk) {
			c.management = `{"edits":[{"type":"clear_tool_uses_20250919","keep":{"type":"tool_uses","value":1}}]}`
		},
		"edited in an unknown way": func(c *talk) { c.management = `{"edits":[{"type":"compact_20300101"}]}` },
	} {
		c := newTalk(t, NewRepeats(), "")
		c.step(read("a", long))
		c.step(read("b", long))
		forget(c)
		if got := c.step(read("a", long)); got != "none" {
			t.Errorf("%s: %s", name, got)
		}
	}
	c := newTalk(t, NewRepeats(), "")
	c.management = `{"edits":[{"type":"clear_thinking_20251015","keep":"all"},{"type":"clear_tool_uses_20250919","keep":{"type":"tool_uses","value":2}}]}`
	c.step(read("a", long))
	c.step(read("b", long))
	if got := c.step(read("a", long)); got != "0001 same unedited" {
		t.Errorf("still kept: %s", got)
	}
}

func TestRewindStartsAgain(t *testing.T) {
	c := newTalk(t, NewRepeats(), "")
	c.step(read("a", long))
	c.step(read("b", long))
	c.messages = c.messages[:3]
	c.n = 10
	if got := c.step(read("b", long)); got != "none" {
		t.Errorf("the first read of b was rewound: %s", got)
	}
	if got := c.step(read("a", long)); got != "0001 same unedited" {
		t.Errorf("%s", got)
	}
}

func TestOtherAgents(t *testing.T) {
	r := NewRepeats()
	main, helper := newTalk(t, r, ""), newTalk(t, r, "h")
	main.step(read("a", long))
	if got := helper.step(read("a", long)); got != "none" {
		t.Errorf("each agent has its own context: %s", got)
	}
	if got := main.step(read("a", long)); got != "0001 same ?" {
		t.Errorf("the other agent may have edited: %s", got)
	}
	main.now = main.now.Add(time.Hour)
	main.step(read("c", long))
	if got := main.step(read("c", long)); got != "0003 same unedited" {
		t.Errorf("the other agent is long gone: %s", got)
	}
}

func TestRepeatsStayBounded(t *testing.T) {
	r := NewRepeats()
	for i := range 3 * maxConversations {
		r.Enter(fmt.Sprint(i), "", time.Now().Add(time.Duration(i)*time.Second)).Leave()
	}
	if len(r.conversations) != maxConversations {
		t.Fatal(len(r.conversations))
	}
	c := newTalk(t, r, "")
	c.now = c.now.Add(time.Hour)
	for i := range 3 * maxKnownCalls {
		c.add(read(fmt.Sprint(i), "x"), edit(fmt.Sprint(i)))
	}
	c.send()
	k := r.conversations[[2]string{"s", ""}]
	if len(k.calls) > maxKnownCalls || len(k.latest) > 2*maxKnownCalls+1 || len(k.edits) > maxKnownCalls || len(k.order) > maxKnownCalls {
		t.Fatal(len(k.calls), len(k.latest), len(k.edits), len(k.order))
	}
	if (&Turn{}).wait != nil || (*Repeats)(nil).Enter("s", "", time.Now()) != nil {
		t.Fatal()
	}
}

func TestRunTimesAndDeferredTools(t *testing.T) {
	body := `{"tools":[{"name":"Read"},{"name":"bad name"},{"name":"mcp__a__b","defer_loading":true},{"name":"mcp__a__c","defer_loading":true}],"messages":[
 {"role":"assistant","content":[{"type":"tool_use","id":"1","name":"Read","input":{}},{"type":"tool_use","id":"2","name":"Read","input":{}},{"type":"tool_use","id":"3","name":"mcp__a__b","input":{}},{"type":"tool_use","id":"4","name":"Bash","input":{}},{"type":"tool_use","id":"5","name":"Bash","input":{}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"x"},{"type":"tool_result","tool_use_id":"2","content":"x"},{"type":"tool_result","tool_use_id":"3","content":"x"},{"type":"tool_result","tool_use_id":"4","content":"x"},{"type":"tool_result","tool_use_id":"5","is_error":true,"content":"refused"}]},
 {"role":"system","content":"note"}]}`
	h := http.Header{}
	h.Set("X-Claude-Code-Prev-Tool-Durations", "Read=9;mcp%5F_a__b=742;Read=11;Bash=5")
	b := Request([]byte(body), Anthropic, h, time.Now())
	got := map[string]string{}
	for _, item := range b.Results {
		if item.RunMs != nil {
			got[item.ID] = fmt.Sprint(*item.RunMs, item.RunGrouped)
		}
	}
	// One Bash call did not run, and the header does not say which.
	if len(got) != 3 || got["3"] != "742 false" || !strings.HasSuffix(got["1"], "true") || !strings.HasSuffix(got["2"], "true") {
		t.Errorf("%v", got)
	}
	if b.DeferredCount != 2 || fmt.Sprint(b.Deferred, b.AvailableNames) != "[1 2] [Read mcp__a__b mcp__a__c]" {
		t.Errorf("%+v", b)
	}
	h.Set("X-Claude-Code-Prev-Tool-Durations", "Read:9")
	if b := Request([]byte(body), Anthropic, h, time.Now()); b.Results[0].RunMs != nil {
		t.Error("another format must not be guessed at")
	}

	plain := Measure([]byte(`{"tools":[{"name":"Read"}],"messages":[{"role":"user","content":"hi"}]}`))
	hidden := Measure([]byte(`{"tools":[{"name":"Read"},{"name":"big","description":"xxxxxxxxxxxxxxxxxxxx","defer_loading":true}],"messages":[{"role":"user","content":"hi"}]}`))
	loaded := Measure([]byte(`{"tools":[{"name":"Read"},{"name":"big","description":"xxxxxxxxxxxxxxxxxxxx","defer_loading":true}],"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"tool_reference","tool_name":"big"}]}]}]}`))
	if hidden != plain || loaded.Definitions <= plain.Definitions {
		t.Errorf("%+v %+v %+v", plain, hidden, loaded)
	}
}

// BenchmarkObserve reads a 3 MB request: without looking for repeats, with one
// new result, and for the first time, when the whole history is new.
func BenchmarkObserve(b *testing.B) {
	c := newTalk(nil, NewRepeats(), "")
	for i := range 750 {
		c.add(read(fmt.Sprint(i%40), strings.Repeat("x", 3700)))
	}
	before, _ := json.Marshal(map[string]any{"messages": c.messages})
	c.add(read("1", strings.Repeat("x", 3700)))
	after, _ := json.Marshal(map[string]any{"messages": c.messages})
	run := func(r *Repeats, body []byte) {
		turn := r.Enter("s", "", time.Now())
		turn.Wait()
		Observe(body, Anthropic, http.Header{}, time.Now(), turn)
		turn.Leave()
	}
	b.Run("off", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			Observe(after, Anthropic, http.Header{}, time.Now(), nil)
		}
	})
	b.Run("next", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			b.StopTimer()
			r := NewRepeats()
			run(r, before)
			b.StartTimer()
			run(r, after)
		}
	})
	b.Run("first", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			run(NewRepeats(), after)
		}
	})
}
