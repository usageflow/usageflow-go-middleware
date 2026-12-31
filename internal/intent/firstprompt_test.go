package intent

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixture struct {
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
	Want    struct {
		OK      bool   `json:"ok"`
		Session string `json:"session"`
		Text    string `json:"text"`
	} `json:"want"`
}

func load(t *testing.T, path string) (http.Header, fixture) {
	t.Helper()
	var f fixture
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &f) != nil {
		t.Fatalf("bad fixture %s", path)
	}
	h := http.Header{}
	for k, v := range f.Headers {
		h.Set(k, v)
	}
	return h, f
}

func TestFixtures(t *testing.T) {
	paths, _ := filepath.Glob("testdata/*.json")
	if len(paths) == 0 {
		t.Fatal("no fixtures")
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			h, f := load(t, path)
			session, text, ok := Extract(h, f.Body)
			// Failures name the fields, never the text.
			if ok != f.Want.OK || session != f.Want.Session || text != f.Want.Text {
				t.Errorf("ok=%v want %v; session match %v; text match %v", ok, f.Want.OK, session == f.Want.Session, text == f.Want.Text)
			}
		})
	}
}

// Each mutation of an accepted request must be refused.
func TestRefusals(t *testing.T) {
	claude, c := load(t, "testdata/claude_tty_first_hints.json")
	codex, x := load(t, "testdata/codex_tui_first.json")
	header := func(h http.Header, k, v string) http.Header { h = h.Clone(); h.Set(k, v); return h }
	replace := func(b []byte, old, new string) []byte {
		if !strings.Contains(string(b), old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return []byte(strings.Replace(string(b), old, new, 1))
	}
	cases := map[string]struct {
		h http.Header
		b []byte
	}{
		"agent":           {header(claude, "X-Claude-Code-Agent-Id", "a1"), c.Body},
		"auxiliary":       {header(claude, "X-Claude-Code-Request-Class", "auxiliary"), c.Body},
		"sdk":             {header(claude, "User-Agent", "claude-cli/2.1.358 (external, sdk-cli)"), c.Body},
		"bad session":     {header(claude, "X-Claude-Code-Session-Id", "a b"), c.Body},
		"interrupted":     {claude, replace(c.Body, "HUMAN-tty-first", "[Request interrupted by user] HUMAN-tty-first")},
		"markup":          {claude, replace(c.Body, "HUMAN-tty-first", "<x>HUMAN-tty-first")},
		"image":           {claude, []byte(`{"tools":[{}],"messages":[{"role":"user","content":[{"type":"image"},{"type":"text","text":"a"}]}]}`)},
		"two prompts":     {claude, []byte(`{"tools":[{}],"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}]}`)},
		"malformed":       {claude, []byte(`{`)},
		"oversized":       {claude, make([]byte, maxBody+1)},
		"no headers":      {http.Header{}, c.Body},
		"codex exec":      {header(codex, "Originator", "codex_exec"), x.Body},
		"codex subagent":  {header(codex, "X-Openai-Subagent", "collab_spawn"), x.Body},
		"codex session":   {header(codex, "Session-Id", "other"), x.Body},
		"codex init":      {codex, replace(x.Body, "HUMAN-tui-first", "Generate a file named AGENTS.md that serves as a contributor guide")},
		"codex previous":  {codex, replace(x.Body, "{", `{"previous_response_id":"r",`)},
		"codex tool turn": {codex, replace(x.Body, `"input": [`, `"input": [{"type":"function_call"},`)},
	}
	for name, tc := range cases {
		if _, text, ok := Extract(tc.h, tc.b); ok || text != "" {
			t.Errorf("%s: accepted", name)
		}
	}
}
