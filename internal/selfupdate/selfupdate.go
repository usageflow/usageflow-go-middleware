// Package selfupdate offers to upgrade a Homebrew-installed UsageFlow CLI when
// the tap has a newer release. Every failure is silent: an update check must
// never stop the CLI from running.
package selfupdate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
)

const (
	disableEnv    = "USAGEFLOW_NO_UPDATE_CHECK"
	checkInterval = 24 * time.Hour
	fetchTimeout  = 1500 * time.Millisecond
	// The tap is the source of truth: a git tag that the formula does not point
	// to yet cannot be installed with brew.
	formulaURL = "https://raw.githubusercontent.com/usageflow/homebrew-tap/main/Formula/%s.rb"
)

var formulaVersion = regexp.MustCompile(`(?m)^\s*url\s+".*/tags/v(\d+\.\d+\.\d+)\.tar\.gz"`)

type updater struct {
	name, current string
	in            io.Reader
	out           io.Writer
	stamp         string // file whose mtime records the last check
	latest        func() (string, error)
	upgrade       func() error
	restart       func() error
}

// Offer asks "Update now? [Y/n]" when a newer version of name is published.
// On yes it upgrades with brew and restarts with the same arguments.
// current is the release version stamped into the binary; development builds,
// non-Homebrew installs, and non-interactive runs are left alone.
func Offer(name, current string) {
	if os.Getenv(disableEnv) != "" || !isTerminal(os.Stdin) || !isTerminal(os.Stderr) {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return
	}
	prefix, ok := brewPrefix(self, name)
	if !ok {
		return
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return
	}
	brew := filepath.Join(prefix, "bin", "brew")
	u := updater{
		name: name, current: current, in: os.Stdin, out: os.Stderr,
		stamp:  filepath.Join(cache, "usageflow", name+"-update-check"),
		latest: func() (string, error) { return fetchLatest(fmt.Sprintf(formulaURL, name)) },
		upgrade: func() error {
			// `brew upgrade` alone can skip refreshing the tap, so update first.
			for _, args := range [][]string{{"update"}, {"upgrade", "usageflow/tap/" + name}} {
				cmd := exec.Command(brew, args...)
				cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
				if err := cmd.Run(); err != nil {
					return fmt.Errorf("brew %s: %w", args[0], err)
				}
			}
			return nil
		},
		restart: func() error {
			path := filepath.Join(prefix, "bin", name)
			return syscall.Exec(path, append([]string{path}, os.Args[1:]...), os.Environ())
		},
	}
	u.run()
}

func (u updater) run() {
	if !valid(u.current) {
		return
	}
	if st, err := os.Stat(u.stamp); err == nil && time.Since(st.ModTime()) < checkInterval {
		return
	}
	// Stamp before fetching so an offline machine is not delayed on every run,
	// and a restarted binary does not ask again.
	if os.MkdirAll(filepath.Dir(u.stamp), 0o700) != nil || os.WriteFile(u.stamp, nil, 0o600) != nil {
		return
	}
	latest, err := u.latest()
	if err != nil || !newer(latest, u.current) {
		return
	}
	fmt.Fprintf(u.out, "[usageflow] %s %s is available (you have %s). Update now? [Y/n] ", u.name, latest, u.current)
	if !yes(u.in) {
		fmt.Fprintf(u.out, "[usageflow] Skipped. To update later: brew update && brew upgrade usageflow/tap/%s\n", u.name)
		return
	}
	if err := u.upgrade(); err != nil {
		fmt.Fprintf(u.out, "[usageflow] Update failed (%v). Continuing with %s.\n", err, u.current)
		return
	}
	if err := u.restart(); err != nil {
		fmt.Fprintf(u.out, "[usageflow] Updated. Restart %s to use %s.\n", u.name, latest)
	}
}

// yes reads one line a byte at a time, so nothing meant for the child process is
// consumed. Enter means yes; end of input means no.
func yes(in io.Reader) bool {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := in.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			line = append(line, b[0])
		}
		if err != nil {
			return false
		}
	}
	switch strings.ToLower(strings.TrimSpace(string(line))) {
	case "", "y", "yes":
		return true
	}
	return false
}

func isTerminal(f *os.File) bool { return isatty.IsTerminal(f.Fd()) }

// brewPrefix returns the Homebrew prefix when exe lives in name's keg.
func brewPrefix(exe, name string) (string, bool) {
	prefix, _, ok := strings.Cut(exe, "/Cellar/"+name+"/")
	return prefix, ok
}

func fetchLatest(url string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", err
	}
	m := formulaVersion.FindSubmatch(body)
	if m == nil {
		return "", fmt.Errorf("no version in formula")
	}
	return string(m[1]), nil
}

func parse(v string) (out [3]int, ok bool) {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func valid(v string) bool { _, ok := parse(v); return ok }

// newer reports whether a is a later release than b.
func newer(a, b string) bool {
	x, okA := parse(a)
	y, okB := parse(b)
	if !okA || !okB {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}
