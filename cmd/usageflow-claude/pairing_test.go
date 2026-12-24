package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPairingClientExchangeAndRevoke(t *testing.T) {
	const deviceCode = "mock-device-code-32-characters-long"
	const key = "uf_codex_synthetic_test"
	var starts atomic.Int32
	var exchanges atomic.Int32
	var revoked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			starts.Add(1)
			if r.Method != http.MethodPost {
				t.Error("start must use POST")
			}
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["tool"] != "claude" {
				t.Error("start must identify Claude Code")
			}
			_ = json.NewEncoder(w).Encode(deviceAuthorization{deviceCode, "CODE-TEST", 15, 1})
		case "/exchange":
			var input map[string]string
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&input) != nil || input["deviceCode"] != deviceCode {
				t.Error("expected private device code in POST body")
			}
			if exchanges.Add(1) == 1 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			_ = json.NewEncoder(w).Encode(claudeConnection{
				AccountID: "account", ApplicationID: "app", Workflow: "workflow",
				Identity: "identity", InstallationID: "installation", APIKey: key,
			})
		case "/status", "/revoke":
			if r.Header.Get("x-usage-key") != key || r.URL.RawQuery != "" {
				t.Error("expected the runtime key in the request header")
			}
			if r.URL.Path == "/revoke" {
				var input map[string]string
				if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&input) != nil || input["installationId"] != "installation" {
					t.Error("expected revocation for this installation")
				}
				revoked.Store(true)
			} else if revoked.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := newPairingClient()
	client.endpoint = server.URL
	ctx := context.Background()
	var saved []byte
	load := func() (claudeConnection, error) {
		if len(saved) == 0 {
			return claudeConnection{}, errMissingConnection
		}
		var connection claudeConnection
		err := json.Unmarshal(saved, &connection)
		return connection, err
	}
	save := func(data []byte) error {
		saved = data
		return nil
	}
	show := func(_ context.Context, code string) {
		if code != "CODE-TEST" {
			t.Error("expected only the public approval code")
		}
	}
	connection, err := connectWithStore(ctx, client, load, save, show)
	if err != nil || !connection.valid() || len(saved) == 0 || exchanges.Load() != 2 {
		t.Fatal("device exchange did not return valid installation details", err)
	}
	reused, err := connectWithStore(ctx, client, load, save, show)
	if err != nil || reused != connection || starts.Load() != 1 || exchanges.Load() != 2 {
		t.Fatal("repeat launch did not reuse the saved installation", err)
	}
	if err := client.revoke(ctx, connection); err != nil {
		t.Fatal(err)
	}
	if err := client.status(ctx, connection); !errors.Is(err, errExpiredConnection) {
		t.Fatal("expected revoked connection", err)
	}
}

func TestPairingClientRejectsRedirectsAndRedactsErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-target" {
			t.Error("must not follow redirects carrying a runtime key")
		}
		w.Header().Set("Location", "/redirect-target")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = w.Write([]byte("private server details"))
	}))
	defer server.Close()
	client := newPairingClient()
	client.endpoint = server.URL
	err := client.status(context.Background(), claudeConnection{APIKey: "uf_codex_synthetic_test"})
	if err == nil || strings.Contains(err.Error(), "private server details") {
		t.Fatal("expected a redacted status error", err)
	}
}

func TestPairingClientCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := newPairingClient()
	_, err := client.exchange(ctx, deviceAuthorization{ExpiresIn: 60, Interval: 5})
	if err == nil || err.Error() != "UsageFlow browser approval cancelled" {
		t.Fatal("expected cancelled device exchange", err)
	}
}
