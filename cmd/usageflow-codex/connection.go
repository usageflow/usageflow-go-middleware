package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

func runCommand() error {
	if len(os.Args) < 2 {
		return run()
	}
	command := os.Args[1]
	switch command {
	case "connect", "status", "disconnect":
		if len(os.Args) != 2 {
			return fmt.Errorf("usageflow-codex %s takes no arguments", command)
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
	connection, err := loadConnection()
	if err != nil {
		return err
	}
	if command == "status" {
		if err := client.status(ctx, connection); err != nil {
			return err
		}
		fmt.Printf("Connected to UsageFlow account %s, app %s, workflow %s.\n",
			connection.AccountID, connection.ApplicationID, connection.Workflow)
		return nil
	}
	if err := client.revoke(ctx, connection); err != nil {
		return err
	}
	if err := deleteKeychainConnection(); err != nil {
		return err
	}
	fmt.Println("UsageFlow Codex installation disconnected.")
	return nil
}

func loadConnection() (codexConnection, error) {
	data, err := loadKeychainConnection()
	if err != nil {
		return codexConnection{}, err
	}
	var connection codexConnection
	if json.Unmarshal(data, &connection) != nil || !connection.valid() {
		return codexConnection{}, errors.New("the saved UsageFlow Codex connection is invalid")
	}
	return connection, nil
}

func ensureConnection(ctx context.Context, client pairingClient) (codexConnection, error) {
	return connectWithStore(ctx, client, loadConnection, saveKeychainConnection, showPairingCode)
}

func connectWithStore(ctx context.Context, client pairingClient,
	load func() (codexConnection, error), save func([]byte) error, showCode func(context.Context, string),
) (codexConnection, error) {
	connection, err := load()
	if err == nil {
		err = client.status(ctx, connection)
	}
	if err == nil {
		return connection, nil
	}
	if !errors.Is(err, errMissingConnection) && !errors.Is(err, errExpiredConnection) {
		return codexConnection{}, err
	}

	pending, err := client.start(ctx)
	if err != nil {
		return codexConnection{}, err
	}
	showCode(ctx, pending.UserCode)
	connection, err = client.exchange(ctx, pending)
	if err != nil {
		return codexConnection{}, err
	}
	if err := client.status(ctx, connection); err != nil {
		revokeUnsavedConnection(client, connection)
		return codexConnection{}, err
	}
	data, err := json.Marshal(connection)
	if err != nil {
		revokeUnsavedConnection(client, connection)
		return codexConnection{}, errors.New("could not encode the UsageFlow Codex connection")
	}
	if err := save(data); err != nil {
		revokeUnsavedConnection(client, connection)
		return codexConnection{}, err
	}
	fmt.Fprintln(os.Stderr, "UsageFlow Codex connection saved.")
	return connection, nil
}

func showPairingCode(ctx context.Context, code string) {
	fmt.Fprintf(os.Stderr, "Open %s and enter code %s to connect UsageFlow.\n", consolePairingURL, code)
	if runtime.GOOS == "darwin" {
		_ = exec.CommandContext(ctx, "/usr/bin/open", consolePairingURL).Run()
	}
}

func revokeUnsavedConnection(client pairingClient, connection codexConnection) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.revoke(ctx, connection); err != nil {
		fmt.Fprintln(os.Stderr, "Could not revoke the unsaved UsageFlow Codex credential. Check the connection in UsageFlow.")
	}
}
