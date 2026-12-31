package intent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

type ledger struct {
	mu        sync.Mutex
	active    bool
	followUps bool
	status    int
	gets      int
	posts     []map[string]string
	turns     []map[string]string
}

func (l *ledger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/api/v1/intent/") || r.Header.Get("x-usage-key") != "uf_codex_test" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		l.gets++
		_ = json.NewEncoder(w).Encode(map[string]bool{"active": l.active, "followUps": l.followUps})
		return
	}
	var post map[string]string
	raw, _ := io.ReadAll(r.Body)
	var flags struct {
		FollowUp bool `json:"followUp"`
	}
	_ = json.Unmarshal(raw, &flags)
	_ = json.Unmarshal(raw, &post) // the flag is not a string
	if flags.FollowUp {
		post["followUp"] = "true"
	}
	if strings.HasSuffix(r.URL.Path, "/turn-complete") {
		l.turns = append(l.turns, post)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	l.posts = append(l.posts, post)
	w.WriteHeader(l.status)
}

func start(t *testing.T, l *ledger) *Sender {
	t.Helper()
	srv := httptest.NewServer(l)
	t.Cleanup(srv.Close)
	s := New("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", "uf_codex_test")
	if s == nil {
		t.Fatal("no sender")
	}
	return s
}

func TestInactiveSendsNothing(t *testing.T) {
	l := &ledger{status: 202}
	s := start(t, l)
	h, f := load(t, "testdata/claude_tty_first_hints.json")
	s.Offer(h, f.Body, false)
	s.Wait()
	if len(l.posts) != 0 {
		t.Fatal("sent while inactive")
	}
}

func TestSendsFirstPromptOncePerSession(t *testing.T) {
	l := &ledger{active: true, status: 202}
	s := start(t, l)
	title, tf := load(t, "testdata/claude_tty_title_side_call.json")
	h, f := load(t, "testdata/claude_tty_first_hints.json")
	s.Offer(title, tf.Body, false)
	s.Wait()
	for range 3 { // the request and its retries
		s.Offer(h, f.Body, false)
	}
	s.Wait()
	s.Offer(h, f.Body, false)
	s.Offer(h, f.Body, true) // wrong wire format for the gateway's mode
	s.Wait()
	if len(l.posts) != 1 || l.posts[0]["sessionId"] != f.Want.Session || l.posts[0]["client"] != "claude-code" || l.posts[0]["prompt"] != f.Want.Text {
		t.Fatalf("got %d posts, or wrong fields", len(l.posts))
	}
	if l.gets != 1 {
		t.Fatalf("active was not cached: %d checks", l.gets)
	}
}

func TestCodexRequest(t *testing.T) {
	l := &ledger{active: true, status: 202}
	s := start(t, l)
	h, f := load(t, "testdata/codex_tui_first.json")
	s.Offer(h, f.Body, true)
	s.Wait()
	if len(l.posts) != 1 || l.posts[0]["client"] != "codex" || l.posts[0]["sessionId"] != f.Want.Session {
		t.Fatalf("got %d posts, or wrong fields", len(l.posts))
	}
}

// Every request the extractor refuses must stay on this machine.
func TestRefusedFixturesAreNotSent(t *testing.T) {
	l := &ledger{active: true, status: 202}
	s := start(t, l)
	for _, name := range []string{"claude_p_oneshot", "claude_p_resume", "claude_p_fork", "claude_p_compaction",
		"claude_p_subagent_nohints", "claude_tty_title_side_call", "claude_tty_followup", "codex_exec_first",
		"codex_tui_title_side_call", "codex_tui_init_command", "codex_tui_compaction"} {
		h, f := load(t, "testdata/"+name+".json")
		s.Offer(h, f.Body, strings.HasPrefix(name, "codex"))
	}
	s.Wait()
	if len(l.posts) != 0 {
		t.Fatalf("%d refused requests were sent", len(l.posts))
	}
}

func TestUnreachableUnpairedAndForbidden(t *testing.T) {
	if New("wss://api.usageflow.io/ws", "application-key") != nil {
		t.Fatal("an unpaired key has no consent")
	}
	if New("ws://127.0.0.1:1/ws", "uf_codex_test").Active() {
		t.Fatal("an error must mean inactive")
	}
	l := &ledger{active: true, status: 403}
	s := start(t, l)
	s.send("a", "codex", "x")
	if s.Active() {
		t.Fatal("403 must turn it off")
	}
}

func TestTruncateKeepsRunes(t *testing.T) {
	got := truncate(strings.Repeat("a", maxPrompt-1) + "é and more")
	if len(got) != maxPrompt-1 || !utf8.ValidString(got) {
		t.Fatalf("len %d", len(got))
	}
}

func TestTurnCompleteOnlyForAHeldPromptAndOnce(t *testing.T) {
	l := &ledger{active: true, status: 202}
	s := start(t, l)
	s.TurnEnded("never-offered")
	s.open("a", "codex")
	s.TurnEnded("a") // the turn ended before UsageFlow answered
	s.send("a", "codex", "HUMAN")
	s.close("a")
	s.TurnEnded("a")
	s.Wait()
	if len(l.posts) != 1 || len(l.turns) != 1 || l.turns[0]["sessionId"] != "a" || l.turns[0]["client"] != "codex" || len(l.turns[0]) != 2 {
		t.Fatalf("posts %d turns %d", len(l.posts), len(l.turns))
	}
}

func TestSideCallsCannotEndTheTurn(t *testing.T) {
	s := start(t, &ledger{active: true, status: 202})
	h, f := load(t, "testdata/claude_tty_first_hints.json")
	s.open(f.Want.Session, "claude-code")
	if _, ok := s.MainThread(h, f.Body, false); !ok {
		t.Fatal("main request")
	}
	for _, name := range []string{"claude_tty_title_side_call", "claude_p_subagent_nohints", "claude_p_compaction"} {
		side, sf := load(t, "testdata/"+name+".json")
		s.open(side.Get("X-Claude-Code-Session-Id"), "claude-code")
		if _, ok := s.MainThread(side, sf.Body, false); ok {
			t.Fatal(name)
		}
	}
}
