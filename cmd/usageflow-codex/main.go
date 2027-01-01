package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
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
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	sessionintent "github.com/usageflow/usageflow-go-middleware/v2/internal/intent"
	"github.com/usageflow/usageflow-go-middleware/v2/internal/selfupdate"
	"github.com/usageflow/usageflow-go-middleware/v2/pkg/socket"
)

// buildVersion is set at release time with -ldflags "-X main.buildVersion=...".
var buildVersion string

const tokenEnv = "USAGEFLOW_CODEX_BRIDGE_TOKEN"

// The child processes need only their normal Codex login. The UsageFlow key stays in Go.
func childEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		name, _, _ := strings.Cut(e, "=")
		switch name {
		case "USAGEFLOW_API_KEY", tokenEnv, "OPENAI_API_KEY", "CODEX_API_KEY":
			continue
		}
		out = append(out, e)
	}
	return out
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
func run() error {
	workflow := flag.String("workflow", os.Getenv("USAGEFLOW_WORKFLOW"), "existing Vibe workflow slug")
	identity := flag.String("identity", os.Getenv("USAGEFLOW_IDENTITY"), "existing/new test ledger alias")
	reserve := flag.Int64("reserve-tokens", 10000, "estimated allocation ceiling per turn (not a hard provider token cap)")
	hold := flag.Duration("hold", 30*time.Minute, "allocation hold duration")
	serverURL := flag.String("server", os.Getenv("USAGEFLOW_WS_URL"), "UsageFlow WebSocket endpoint (defaults to production)")
	binary := flag.String("codex", "codex", "Codex executable")
	showVersion := flag.Bool("version", false, "print the bridge version")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usageflow-codex [options] -- [codex TUI arguments]\n")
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
		fmt.Printf("usageflow-codex %s\n", version)
		return nil
	}
	selfupdate.Offer("usageflow-codex", buildVersion)
	if *reserve <= 0 || *hold <= 0 {
		return errors.New("reserve-tokens and hold must be positive")
	}
	key := os.Getenv("USAGEFLOW_API_KEY")
	manual := key != "" || *workflow != "" || *identity != "" || *serverURL != ""
	if manual && (key == "" || *workflow == "" || *identity == "") {
		return errors.New("manual mode requires USAGEFLOW_API_KEY, a workflow, and a ledger identity")
	}
	if *serverURL == "" {
		*serverURL = "wss://api.usageflow.io/ws"
	}
	if !allowedServer(*serverURL) {
		return errors.New("UsageFlow URL must be wss://, or ws:// on a numeric loopback address for tests")
	}
	if os.Getenv("USAGEFLOW_DISABLE_WS") == "1" {
		return errors.New("USAGEFLOW_DISABLE_WS is enabled; this command requires a real UsageFlow connection")
	}
	path, err := exec.LookPath(*binary)
	if err != nil {
		return errors.New("codex executable not found")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if !manual {
		loginStatus := exec.CommandContext(ctx, path, "login", "status")
		loginStatus.Env = childEnv()
		if err := loginStatus.Run(); err != nil {
			return errors.New("sign in with ChatGPT using codex login, then run usageflow codex again")
		}
		connection, err := ensureConnection(ctx, newPairingClient())
		if err != nil {
			return err
		}
		key, *workflow, *identity = connection.APIKey, connection.Workflow, connection.Identity
	}
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return err
	}
	token := hex.EncodeToString(secret[:])
	logfile, err := os.CreateTemp("", "usageflow-codex-*.log")
	if err != nil {
		return err
	}
	defer logfile.Close()
	logger := log.New(logfile, "", log.LstdFlags|log.Lmicroseconds)
	// One existing SDK socket; it uses x-usage-key and correlated messages internally.
	manager := socket.NewUsageFlowSocketManagerWithURL(key, *serverURL, 1)
	defer manager.Destroy()
	if !manager.IsConnected() {
		return errors.New("cannot connect to UsageFlow; verify the API key, server URL, and network")
	}
	p := policyClient{transport: manager, identity: *identity, workflow: *workflow, reserveTokens: float64(*reserve), hold: *hold}
	// Off unless UsageFlow says otherwise now, so the notice is never missed.
	prompts := newPromptSender(*serverURL, key)
	if !prompts.Active() {
		prompts = nil
	}
	router := sessionintent.New(*serverURL, key)
	router.SetWorkflow(*workflow)
	router.Active() // learn now whether this workflow routes by intent
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	var active atomic.Bool
	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second, CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" }}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Native Codex uses a bearer token; reject web origins and all other clients.
		want := "Bearer " + token
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 || r.Header.Get("Origin") != "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !active.CompareAndSwap(false, true) {
			http.Error(w, "bridge already in use", http.StatusConflict)
			return
		}
		defer active.Store(false)
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		runBridge(ctx, ws, path, p, prompts, router, logger)
	})
	server := http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 16 * 1024}
	defer server.Close()
	go func() {
		if e := server.Serve(listener); e != nil && !errors.Is(e, http.ErrServerClosed) {
			logger.Print("local bridge listener failed")
			cancel()
		}
	}()
	fmt.Fprintf(os.Stderr, "UsageFlow connected. Policy & usage log: %s\n", logfile.Name())
	if prompts != nil {
		fmt.Fprintln(os.Stderr, intentNotice)
	}
	if router.Routing() {
		fmt.Fprintln(os.Stderr, sessionintent.RoutingNotice)
	}
	fmt.Fprintf(os.Stderr, "Starting native Codex in %s\n", listener.Addr().String())
	args := []string{"--remote", "ws://" + listener.Addr().String(), "--remote-auth-token-env", tokenEnv}
	args = append(args, flag.Args()...)
	tui := exec.CommandContext(ctx, path, args...)
	tui.Env = append(childEnv(), tokenEnv+"="+token)
	tui.Stdin = os.Stdin
	tui.Stdout = os.Stdout
	tui.Stderr = os.Stderr
	err = tui.Run()
	cancel()
	_ = server.Close()
	prompts.WaitFor(2 * time.Second)
	// Give the hijacked WebSocket handler a bounded opportunity to stop after TUI exit.
	deadline := time.Now().Add(3 * time.Second)
	for active.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	// The app-server bridge logs only metadata; do not copy its raw stdout/stderr into the terminal.
	if err != nil {
		return err
	}
	return nil
}
func main() {
	// The TUI owns stdout. Keep launch failures on stderr.
	if err := runCommand(); err != nil {
		_, _ = io.WriteString(os.Stderr, "usageflow-codex: "+err.Error()+"\n")
		os.Exit(1)
	}
}
