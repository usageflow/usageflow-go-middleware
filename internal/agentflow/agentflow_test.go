package agentflow

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func headers(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func claude(prompt, agent, parent string) http.Header {
	h := headers("x-claude-code-session-id", "s1", "x-claude-code-prompt-id", prompt)
	if agent != "" {
		h.Set("x-claude-code-agent-id", agent)
	}
	if parent != "" {
		h.Set("x-claude-code-parent-agent-id", parent)
	}
	return h
}

func body(texts ...string) []byte {
	var parts []any
	for _, text := range texts {
		parts = append(parts, map[string]string{"type": "text", "text": text})
	}
	out, _ := json.Marshal(map[string]any{"messages": []any{
		map[string]any{"role": "assistant", "content": "x"},
		map[string]any{"role": "user", "content": parts},
		map[string]any{"role": "system", "content": "environment"},
	}})
	return out
}

func notification(task string) string {
	return "<system-reminder>\n[SYSTEM NOTIFICATION - NOT USER INPUT]\nautomated\n<task-notification>\n<task-id>" + task + "</task-id>\n</task-notification>\n</system-reminder>"
}

const kid, grandkid = "a30db70b1be76e9ac", "afb6b8535d01df5aa"

func TestClaudeWakeUpsJoinTheRequestThatStartedTheAgent(t *testing.T) {
	var tr Tracker
	if got := tr.Claude(claude("p1", "", ""), body("do it")); got.Root != "p1" || got.Wake || got.Agent != "" {
		t.Fatalf("first turn: %+v", got)
	}
	tr.Claude(claude("p1", kid, ""), nil)
	if got := tr.Claude(claude("p1", grandkid, kid), nil); got.Parent != kid || got.Root != "p1" {
		t.Fatalf("nested agent: %+v", got)
	}
	tr.Claude(claude("p2", "", ""), body("something else"))
	got := tr.Claude(claude("p3", "", ""), body("<system-reminder>note</system-reminder>", notification(kid)))
	if got.Root != "p1" || !got.Wake {
		t.Fatalf("wake-up must join p1, not the latest prompt: %+v", got)
	}
	// Agents spawned by the wake-up turn carry its prompt id.
	if got = tr.Claude(claude("p3", "abcdef0123456789", ""), nil); got.Root != "p1" {
		t.Fatalf("agent of a wake-up turn: %+v", got)
	}
	if got = tr.Claude(claude("p4", "", ""), body(notification("unknown"))); got.Root != "p1" || !got.Wake {
		t.Fatalf("unknown task falls back to the latest request: %+v", got)
	}
}

func TestClaudePersonTypingIsNotAWakeUp(t *testing.T) {
	var tr Tracker
	tr.Claude(claude("p1", "", ""), body("one"))
	tr.Claude(claude("p1", kid, ""), nil)
	for i, b := range [][]byte{
		body(notification(kid), "and now this"),
		body("why do I see <task-notification><task-id>" + kid + "</task-id>?"),
	} {
		prompt := "q" + string(rune('0'+i))
		if got := tr.Claude(claude(prompt, "", ""), b); got.Wake || got.Root != prompt {
			t.Fatalf("case %d: %+v", i, got)
		}
	}
}

func TestClaudeWithoutHintsLeavesTheRequestUnknown(t *testing.T) {
	var tr Tracker
	h := headers("x-claude-code-session-id", "s1", "x-claude-code-agent-id", kid)
	if got := tr.Claude(h, nil); got.Root != "" || got.Agent != kid || got.Type != "" {
		t.Fatalf("%+v", got)
	}
	if tr.Claude(http.Header{}, nil) != nil {
		t.Fatal("no session id means nothing to report")
	}
}

func TestNamedAgentsAreHashed(t *testing.T) {
	var tr Tracker
	h := claude("p1", "acme-merger-research@team", "")
	h.Set("x-claude-code-agent-type", "team mate <x>")
	got := tr.Claude(h, nil)
	out, _ := json.Marshal(got)
	if got.Agent == "" || strings.Contains(string(out), "acme") || got.Type != "" {
		t.Fatalf("leaked or lost: %s", out)
	}
	if again := tr.Claude(h, nil); again.Agent != got.Agent {
		t.Fatal("a named agent must keep one id")
	}
}

func TestCodex(t *testing.T) {
	var tr Tracker
	meta := func(v string) http.Header { return headers("x-codex-turn-metadata", v) }
	main := tr.Codex(meta(`{"installation_id":"inst","session_id":"s","thread_id":"t0","turn_id":"r1","root_turn_id":"r1","request_kind":"turn"}`))
	if main.Agent != "" || main.Root != "r1" {
		t.Fatalf("%+v", main)
	}
	kid := tr.Codex(meta(`{"session_id":"s","thread_id":"t1","turn_id":"x","root_turn_id":"r1","parent_thread_id":"t0","subagent_kind":"thread_spawn","agent_name":"/root/secret_task"}`))
	if kid.Agent != "t1" || kid.Parent != "" || kid.Root != "r1" || kid.Type != "thread_spawn" {
		t.Fatalf("%+v", kid)
	}
	nested := tr.Codex(meta(`{"session_id":"s","thread_id":"t2","root_turn_id":"r1","parent_thread_id":"t1","subagent_kind":"thread_spawn"}`))
	if nested.Parent != "t1" {
		t.Fatalf("%+v", nested)
	}
	out, _ := json.Marshal([]any{main, kid, nested})
	if strings.Contains(string(out), "secret") || strings.Contains(string(out), "inst\"") {
		t.Fatalf("leaked: %s", out)
	}
	if tr.Codex(meta(`{bad`)) != nil || tr.Codex(http.Header{}) != nil {
		t.Fatal("unreadable metadata must be ignored")
	}
}

func TestCompactionAndVersions(t *testing.T) {
	var tr Tracker
	h := http.Header{}
	h.Set("X-Claude-Code-Session-Id", "s")
	h.Set("X-Claude-Code-Request-Class", "compaction")
	h.Set("X-Claude-Code-Compaction", "manual")
	h.Set("User-Agent", "claude-cli/2.1.358 (external, cli)")
	if in := tr.Claude(h, nil); in.Compaction != "manual" || in.Compacted != "" || in.ClientVersion != "2.1.358" {
		t.Fatalf("%+v", in)
	}
	h.Set("X-Claude-Code-Compaction", "not a word")
	for agent, want := range map[string]string{
		"claude-cli/2.1.358 (x)": "2.1.358", "codex_cli_rs/0.179.0 (Mac OS 26; arm64) iTerm": "0.179.0", "codex-tui/0.180.0-alpha.2 (x)": "0.180.0-alpha.2",
		"curl/8.1.2": "", "claude-cli/me@home": "", "": "",
	} {
		h.Set("User-Agent", agent)
		if in := tr.Claude(h, nil); in.ClientVersion != want || in.Compaction != "" {
			t.Fatalf("%s: %+v", agent, in)
		}
	}
}
