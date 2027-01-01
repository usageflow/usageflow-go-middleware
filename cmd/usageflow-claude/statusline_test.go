package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelLabel(t *testing.T) {
	for in, want := range map[string]string{
		"claude-haiku-4-5-20251001": "Haiku 4.5", "claude-opus-5-6": "Opus 5.6",
		"claude-sonnet-5-6[1m]": "Sonnet 5.6", "claude-3-5-haiku-20241022": "Haiku 3.5", "other": "other",
	} {
		if got := modelLabel(in); got != want {
			t.Errorf("modelLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatusLineSaysWhichModelAnswered(t *testing.T) {
	var board statusBoard
	for _, c := range []struct {
		a    *allocation
		want string
	}{
		{&allocation{Model: "claude-sonnet-5-6"}, "UsageFlow · Sonnet 5.6 · your model"},
		{&allocation{Model: "claude-sonnet-5-6", Route: "claude-opus-5-6", Reason: "intent implementation"}, "UsageFlow · Opus 5.6 · implementation, instead of Sonnet 5.6"},
		{&allocation{Model: "claude-sonnet-5-6", Route: "claude-haiku-4-5-20251001", Reason: "usage rule"}, "UsageFlow · Haiku 4.5 · usage rule, instead of Sonnet 5.6"},
		{&allocation{Model: "claude-sonnet-5-6", Refused: "claude-fable-5-2"}, "UsageFlow · Sonnet 5.6 · Fable 5.2 not available, using your model"},
	} {
		c.a.Session = "s"
		board.set(c.a)
		if got := board.line("s"); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
	if got := board.line("other"); got != "UsageFlow · connected" {
		t.Errorf("unknown session: %q", got)
	}
}

func TestMainRequest(t *testing.T) {
	h := func(k, v string) http.Header { x := http.Header{}; x.Set(k, v); return x }
	tools := []string{"model", "tools"}
	if !mainRequest(http.Header{}, tools) || mainRequest(http.Header{}, []string{"model"}) {
		t.Error("tools decide without headers")
	}
	if mainRequest(h("X-Claude-Code-Agent-Id", "a"), tools) || mainRequest(h("X-Claude-Code-Request-Class", "auxiliary"), tools) {
		t.Error("side requests must not change the line")
	}
}

func TestStatusLineKeepsTheDevelopersOwn(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tok"+statusPath || r.URL.Query().Get("session") != "s1" {
			t.Errorf("asked %s", r.URL)
		}
		_, _ = w.Write([]byte("UsageFlow · Opus 5.6"))
	}))
	defer gw.Close()
	t.Setenv("ANTHROPIC_BASE_URL", gw.URL+"/tok")
	t.Setenv(nextStatusLineEnv, "echo mine")
	var out bytes.Buffer
	statusLine(strings.NewReader(`{"session_id":"s1"}`), &out)
	if out.String() != "mine\nUsageFlow · Opus 5.6\n" {
		t.Errorf("got %q", out.String())
	}
}

func TestWithStatusLine(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("VIBE_SOCKET", "")
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"statusLine":{"type":"command","command":"mine"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	args, next := withStatusLine([]string{"--model", "sonnet"})
	if len(args) != 4 || args[0] != "--settings" || !strings.Contains(args[1], "statusline") || next != "mine" {
		t.Errorf("args=%q next=%q", args, next)
	}
	if args, next = withStatusLine([]string{"--settings=x"}); len(args) != 1 || next != "" {
		t.Errorf("own --settings must win: %q %q", args, next)
	}
}
