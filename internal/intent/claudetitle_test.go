package intent

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The shape Claude Code 2.1.358 sent on 2026-12-27.
const titleRequest = `{"messages":[{"role":"user","content":[{"type":"text","text":"<session>\nfix it\n</session>"}]}],
"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}}}`

func TestParseTitle(t *testing.T) {
	stream := "event: content_block_delta\ndata: {\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"delta\":{\"type\":\"text_delta\",\"text\":\"title\\\": \\\"Missing intent in rows\\\"}\"}}\n\n"
	plain := `{"content":[{"type":"text","text":"{\"title\":\"Missing intent in rows\"}"}]}`
	for _, reply := range []string{stream, plain} {
		if got := parseTitle([]byte(reply)); got != "Missing intent in rows" {
			t.Errorf("parseTitle = %q", got)
		}
	}
	if got := parseTitle([]byte("data: nonsense")); got != "" {
		t.Errorf("bad reply gave %q", got)
	}
}

func TestReadTitleKeepsBytes(t *testing.T) {
	s := &Sender{sessions: map[string]*tracked{}}
	reply := `{"content":[{"type":"text","text":"{\"title\":\"Fix login\"}"}]}`
	got, err := io.ReadAll(s.ReadTitle("a", io.NopCloser(strings.NewReader(reply))))
	if err != nil || string(got) != reply || s.sessions["a"].title != "Fix login" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestTitleCallNeedsItsShape(t *testing.T) {
	s := &Sender{} // the cheap checks refuse before anything is asked
	h := http.Header{"X-Claude-Code-Session-Id": {"a"}}
	for _, body := range []string{`{"tools":[{}]}`, strings.Replace(titleRequest, `"title":`, `"name":`, 1)} {
		if _, ok := s.TitleCall(h, []byte(body)); ok {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestTitleGoesWithTurnComplete(t *testing.T) {
	for name, late := range map[string]bool{"before the turn ends": false, "after": true} {
		l := &ledger{status: 202, active: true}
		s := start(t, l)
		h, f := load(t, "testdata/claude_tty_first_hints.json")
		s.Offer(h, f.Body, false)
		s.Wait()
		session := h.Get("X-Claude-Code-Session-Id")
		if got, ok := s.TitleCall(h, []byte(titleRequest)); !ok || got != session {
			t.Fatal("title call not recognised")
		}
		if late {
			s.TurnEnded(session)
			s.Wait()
		}
		s.SetTitle(session, "Missing intent in rows")
		s.TurnEnded(session)
		s.Wait()
		want := 1
		if late {
			want = 2 // once without, once with the title
		}
		if len(l.turns) != want || l.turns[want-1]["claudeTitle"] != "Missing intent in rows" {
			t.Errorf("%s: %v", name, l.turns)
		}
	}
}

func TestTitleAloneSendsNothing(t *testing.T) {
	l := &ledger{status: 202}
	s := start(t, l)
	s.SetTitle("a", "Fix login")
	s.TurnEnded("a")
	s.Wait()
	if len(l.turns)+len(l.posts) != 0 {
		t.Fatal("sent without an accepted prompt")
	}
}
