package intent

import (
	"path/filepath"
	"testing"
)

func TestFollowUpFixtures(t *testing.T) {
	paths, _ := filepath.Glob("testdata/followup/*.json")
	if len(paths) < 6 {
		t.Fatal("fixtures missing")
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			h, f := load(t, path)
			session, text, _, ok := ExtractFollowUp(h, f.Body)
			if ok != f.Want.OK || session != f.Want.Session || text != f.Want.Text {
				t.Errorf("ok=%v want %v; session match %v; text match %v", ok, f.Want.OK, session == f.Want.Session, text == f.Want.Text)
			}
		})
	}
}

func TestFollowUpRefusals(t *testing.T) {
	h, _ := load(t, "testdata/claude_tty_first_hints.json")
	const head = `{"tools":[{}],"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},`
	for name, tail := range map[string]string{
		"custom command": `{"role":"user","content":[{"type":"text","text":"<command-message>x</command-message>"},{"type":"text","text":"expanded"}]}]}`,
		"bracketed":      `{"role":"user","content":"[RECAP] summarise"}]}`,
		"recap":          `{"role":"user","content":"The user stepped away and is coming back."}]}`,
		"beside a tool":  `{"role":"user","content":[{"type":"tool_result"},{"type":"text","text":"a"}]}]}`,
		"two texts":      `{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`,
		"only an image":  `{"role":"user","content":[{"type":"text","text":"[Image #1]"},{"type":"image"}]}]}`,
	} {
		if _, text, _, ok := ExtractFollowUp(h, []byte(head+tail)); ok || text != "" {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, text, _, ok := ExtractFollowUp(h, []byte(head+`{"role":"user","content":[{"type":"tool_result"},{"type":"text","text":"[Request interrupted by user]"},{"type":"text","text":"stop, do this"}]}]}`)); !ok || text != "stop, do this" {
		t.Error("a prompt typed to interrupt a tool was refused")
	}
	h.Set("User-Agent", "claude-cli/2.1.358 (external, sdk-cli)")
	if _, _, _, ok := ExtractFollowUp(h, []byte(head+`{"role":"user","content":"a"}]}`)); ok {
		t.Error("sdk accepted")
	}
}

func TestSendsFollowUpOnlyWithConsentAndOnce(t *testing.T) {
	h, f := load(t, "testdata/followup/two_yes_continue.json")
	for _, followUps := range []bool{false, true} {
		l := &ledger{active: true, followUps: followUps, status: 202}
		s := start(t, l)
		for range 3 { // the request and its retries
			s.Offer(h, f.Body, false)
		}
		s.Wait()
		want := 0
		if followUps {
			want = 1
		}
		if len(l.posts) != want {
			t.Fatalf("followUps=%v: %d posts", followUps, len(l.posts))
		}
		if followUps && (l.posts[0]["prompt"] != f.Want.Text || l.posts[0]["followUp"] != "true") {
			t.Fatal("wrong fields")
		}
	}
}
