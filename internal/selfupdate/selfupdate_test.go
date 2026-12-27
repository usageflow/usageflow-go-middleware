package selfupdate

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestOffer(t *testing.T) {
	for _, tc := range []struct {
		name, current, latest, input string
		upgradeErr                   error
		asked, upgraded, restarted   bool
	}{
		{name: "enter means yes", current: "2.7.0", latest: "2.9.0", input: "\n", asked: true, upgraded: true, restarted: true},
		{name: "y", current: "2.9.0", latest: "2.10.0", input: "Y\n", asked: true, upgraded: true, restarted: true},
		{name: "n", current: "2.7.0", latest: "2.9.0", input: "n\n", asked: true},
		{name: "closed input", current: "2.7.0", latest: "2.9.0", asked: true},
		{name: "up to date", current: "2.9.0", latest: "2.9.0"},
		{name: "ahead of tap", current: "2.10.0", latest: "2.9.0"},
		{name: "dev build", current: "", latest: "2.9.0"},
		{name: "upgrade fails", current: "2.7.0", latest: "2.9.0", input: "y\n", upgradeErr: errors.New("boom"), asked: true, upgraded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			var upgraded, restarted bool
			u := updater{
				name: "usageflow-claude", current: tc.current, in: strings.NewReader(tc.input), out: &out,
				stamp:   filepath.Join(t.TempDir(), "usageflow", "stamp"),
				latest:  func() (string, error) { return tc.latest, nil },
				upgrade: func() error { upgraded = true; return tc.upgradeErr },
				restart: func() error { restarted = true; return nil },
			}
			u.run()
			if asked := strings.Contains(out.String(), "[Y/n]"); asked != tc.asked || upgraded != tc.upgraded || restarted != tc.restarted {
				t.Fatalf("asked=%v upgraded=%v restarted=%v output=%q", asked, upgraded, restarted, out.String())
			}
			out.Reset()
			u.run()
			if out.Len() != 0 {
				t.Fatalf("asked twice in one day: %q", out.String())
			}
		})
	}
}

func TestYesLeavesRemainingInput(t *testing.T) {
	in := strings.NewReader("y\nfor the child")
	if !yes(in) || in.Len() != len("for the child") {
		t.Fatalf("consumed too much, %d bytes left", in.Len())
	}
}

func TestFetchLatest(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("class X < Formula\n  url \"https://github.com/o/r/archive/refs/tags/v2.9.1.tar.gz\"\nend\n"))
	}))
	defer s.Close()
	if v, err := fetchLatest(s.URL); err != nil || v != "2.9.1" {
		t.Fatalf("%q %v", v, err)
	}
}

func TestBrewPrefix(t *testing.T) {
	p, ok := brewPrefix("/opt/homebrew/Cellar/usageflow-codex/2.7.0/bin/usageflow-codex", "usageflow-codex")
	if !ok || p != "/opt/homebrew" {
		t.Fatal(p, ok)
	}
	if _, ok := brewPrefix("/Users/x/go/bin/usageflow-codex", "usageflow-codex"); ok {
		t.Fatal("go install treated as brew")
	}
}
