package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/usageflow/usageflow-go-middleware/v2/internal/agentflow"
	"github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
	"github.com/usageflow/usageflow-go-middleware/v2/internal/selfupdate"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

// buildVersion is set at release time with -ldflags "-X main.buildVersion=...".
var buildVersion string

const defaultUpstream = "https://api.anthropic.com"
const defaultServer = "wss://api.usageflow.io/ws"

// Claude Code must not see the UsageFlow key, and must not be redirected by a stale gateway setting.
func childEnv(baseURL string) []string {
	var out []string
	for _, e := range os.Environ() {
		name, _, _ := strings.Cut(e, "=")
		switch name {
		case "USAGEFLOW_API_KEY", "ANTHROPIC_BASE_URL":
			continue
		}
		out = append(out, e)
	}
	return append(out, "ANTHROPIC_BASE_URL="+baseURL, "USAGEFLOW_CLAUDE_ACTIVE=1")
}

// findClaude detects the Claude Code CLI: PATH first, then the usual install locations.
// It never returns this program itself, even if it was installed under the name "claude".
func findClaude(name string) (string, error) {
	self, _ := os.Executable()
	selfInfo, _ := os.Stat(self)
	var selfSum []byte
	usable := func(p string) bool {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
			return false
		}
		if selfInfo == nil || os.SameFile(st, selfInfo) {
			return selfInfo == nil
		}
		if st.Size() == selfInfo.Size() { // same bytes under another name, e.g. `go install` as "claude"
			if selfSum == nil {
				selfSum = fileSum(self)
			}
			if sum := fileSum(p); sum != nil && bytes.Equal(sum, selfSum) {
				return false
			}
		}
		return true
	}
	if strings.ContainsRune(name, filepath.Separator) {
		if usable(name) {
			return name, nil
		}
		return "", errors.New("claude executable not found at " + name)
	}
	home, _ := os.UserHomeDir()
	var candidates []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" {
			candidates = append(candidates, filepath.Join(dir, name))
		}
	}
	candidates = append(candidates,
		filepath.Join(home, ".local", "bin", "claude"),
		filepath.Join(home, ".claude", "local", "claude"),
		"/opt/homebrew/bin/claude", "/usr/local/bin/claude")
	for _, p := range candidates {
		if usable(p) {
			return p, nil
		}
	}
	return "", errors.New("Claude Code not found. Install it (https://code.claude.com), then run usageflow claude again")
}

func fileSum(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil
	}
	return h.Sum(nil)
}

func allowedServer(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return false
	}
	if u.Scheme == "wss" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "ws" && ip != nil && ip.IsLoopback()
}

func allowedUpstream(u *url.URL) bool {
	if u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && ip != nil && ip.IsLoopback()
}

func run() error {
	workflow := flag.String("workflow", os.Getenv("USAGEFLOW_WORKFLOW"), "existing Vibe workflow slug (manual mode)")
	identity := flag.String("identity", os.Getenv("USAGEFLOW_IDENTITY"), "ledger alias (manual mode)")
	reserve := flag.Int64("reserve-tokens", 50000, "estimated allocation ceiling per request (not a provider token cap)")
	hold := flag.Duration("hold", 10*time.Minute, "allocation hold duration")
	serverURL := flag.String("server", os.Getenv("USAGEFLOW_WS_URL"), "UsageFlow WebSocket endpoint (defaults to production)")
	upstreamRaw := flag.String("upstream", envOr("USAGEFLOW_CLAUDE_UPSTREAM", defaultUpstream), "upstream Anthropic API base URL")
	binary := flag.String("claude", "claude", "Claude Code executable")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usageflow-claude [options] [-- claude arguments]\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		version := buildVersion
		if version == "" {
			version = "(devel)"
			if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
				version = info.Main.Version
			}
		}
		fmt.Printf("usageflow-claude %s\n", version)
		return nil
	}
	// Print mode is used by scripts, which must not be stopped by a question.
	if !slices.Contains(flag.Args(), "-p") && !slices.Contains(flag.Args(), "--print") {
		selfupdate.Offer("usageflow-claude", buildVersion)
	}
	if *reserve <= 0 || *hold <= 0 {
		return errors.New("reserve-tokens and hold must be positive")
	}
	upstream, err := url.Parse(*upstreamRaw)
	if err != nil || !allowedUpstream(upstream) {
		return errors.New("upstream must be https://, or http:// on a numeric loopback address for tests")
	}
	key := os.Getenv("USAGEFLOW_API_KEY")
	manual := key != "" || *workflow != "" || *identity != ""
	if manual && (key == "" || *workflow == "" || *identity == "") {
		return errors.New("manual mode requires USAGEFLOW_API_KEY, a workflow, and a ledger identity")
	}
	if *serverURL == "" {
		*serverURL = defaultServer
	}
	if !allowedServer(*serverURL) {
		return errors.New("UsageFlow URL must be wss://, or ws:// on a numeric loopback address for tests")
	}
	if os.Getenv("USAGEFLOW_CLAUDE_ACTIVE") == "1" {
		return errors.New("already running inside usageflow-claude; the claude executable resolved to this program")
	}
	path, err := findClaude(*binary)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if !manual {
		c, err := ensureConnection(ctx, newPairingClient())
		if err != nil {
			return err
		}
		key, *workflow, *identity = c.APIKey, c.Workflow, c.Identity
	}
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return err
	}
	token := hex.EncodeToString(secret[:])

	manager := socket.NewUsageFlowSocketManagerWithURL(key, *serverURL, 1)
	defer manager.Destroy()
	if !manager.IsConnected() {
		return errors.New("cannot connect to UsageFlow; verify the key, server URL, and network")
	}
	var pending sync.WaitGroup
	logfile, err := os.CreateTemp("", "usageflow-claude-*.log")
	if err != nil {
		return err
	}
	defer logfile.Close()
	logger := log.New(logfile, "", log.LstdFlags|log.Lmicroseconds)
	pol := policyClient{transport: manager, identity: *identity, workflow: *workflow, reserveTokens: float64(*reserve), hold: *hold, log: logger, pending: &pending}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	handler := newGateway(upstream, token, pol, http.DefaultTransport, logger)
	// Off unless UsageFlow says otherwise now, so the notice is never missed.
	prompts := intent.New(*serverURL, key)
	prompts.SetWorkflow(*workflow)
	if prompts.Active() {
		handler.prompts = prompts
		fmt.Fprintln(os.Stderr, intent.Notice)
		if prompts.Routing() {
			fmt.Fprintln(os.Stderr, intent.RoutingNotice)
		}
	}
	// Claude Code sends the hint headers to Anthropic itself. Another upstream may reject
	// headers it does not know, so pass them on there only if the user turned them on.
	_, hintsChosen := os.LookupEnv(agentflow.HintEnv)
	handler.stripHints = handler.prompts != nil && !hintsChosen && upstream.Hostname() != "api.anthropic.com"
	server := http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 64 << 10}
	defer server.Close()
	go func() {
		if e := server.Serve(listener); e != nil && !errors.Is(e, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "usageflow-claude: local gateway failed")
			cancel()
		}
	}()
	logger.Printf("gateway listening on %s, upstream %s, workflow %s", listener.Addr(), upstream.Host, *workflow)
	fmt.Fprintf(os.Stderr, "UsageFlow connected. Metering Claude Code requests via %s\nLog (metadata only): %s\n", listener.Addr(), logfile.Name())
	args, ownStatusLine := withStatusLine(flag.Args())
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = childEnv("http://" + listener.Addr().String() + "/" + token)
	if handler.prompts != nil && !hintsChosen {
		// Lets a sub-agent's or compaction request be told apart from a person's.
		cmd.Env = append(cmd.Env, agentflow.HintEnv+"=1")
	}
	if ownStatusLine != "" {
		cmd.Env = append(cmd.Env, nextStatusLineEnv+"="+ownStatusLine)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	handler.prompts.WaitFor(2 * time.Second)
	// Let in-flight settlements reach UsageFlow before the connection closes.
	done := make(chan struct{})
	go func() { pending.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		logger.Print("timed out waiting for settlements to finish")
	}
	cancel()
	return err
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func runCommand() error {
	if len(os.Args) < 2 {
		return run()
	}
	command := os.Args[1]
	if command == "statusline" { // run by Claude Code, never fails its screen
		statusLine(os.Stdin, os.Stdout)
		return nil
	}
	switch command {
	case "connect", "status", "disconnect":
		if len(os.Args) != 2 {
			return fmt.Errorf("usageflow-claude %s takes no arguments", command)
		}
	default:
		return run()
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client := newPairingClient()
	if command == "connect" {
		_, err := ensureConnection(ctx, client)
		return err
	}
	c, err := loadConnection()
	if err != nil {
		return err
	}
	if command == "status" {
		if err := client.status(ctx, c); err != nil {
			return err
		}
		fmt.Printf("Connected to UsageFlow account %s, app %s, workflow %s.\n", c.AccountID, c.ApplicationID, c.Workflow)
		return nil
	}
	if err := client.revoke(ctx, c); err != nil {
		return err
	}
	if err := deleteKeychainConnection(); err != nil {
		return err
	}
	fmt.Println("UsageFlow Claude installation disconnected.")
	return nil
}

func main() {
	if err := runCommand(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		_, _ = io.WriteString(os.Stderr, "usageflow-claude: "+err.Error()+"\n")
		os.Exit(1)
	}
}
