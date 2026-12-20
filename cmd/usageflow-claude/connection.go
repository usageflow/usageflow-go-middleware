package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"
)

func loadConnection() (claudeConnection, error) {
	data, err := loadKeychainConnection()
	if err != nil {
		return claudeConnection{}, err
	}
	var connection claudeConnection
	if json.Unmarshal(data, &connection) != nil || !connection.valid() {
		return claudeConnection{}, errors.New("the saved UsageFlow Claude connection is invalid")
	}
	return connection, nil
}

func ensureConnection(ctx context.Context, client pairingClient) (claudeConnection, error) {
	return connectWithStore(ctx, client, loadConnection, saveKeychainConnection, showPairingCode)
}

func connectWithStore(ctx context.Context, client pairingClient,
	load func() (claudeConnection, error), save func([]byte) error, showCode func(context.Context, string),
) (claudeConnection, error) {
	connection, err := load()
	if err == nil {
		err = client.status(ctx, connection)
	}
	if err == nil {
		return connection, nil
	}
	if !errors.Is(err, errMissingConnection) && !errors.Is(err, errExpiredConnection) {
		return claudeConnection{}, err
	}
	pending, err := client.start(ctx)
	if err != nil {
		return claudeConnection{}, err
	}
	showCode(ctx, pending.UserCode)
	connection, err = client.exchange(ctx, pending)
	if err != nil {
		return claudeConnection{}, err
	}
	if err := client.status(ctx, connection); err != nil {
		revokeUnsavedConnection(client, connection)
		return claudeConnection{}, err
	}
	data, err := json.Marshal(connection)
	if err != nil {
		revokeUnsavedConnection(client, connection)
		return claudeConnection{}, errors.New("could not encode the UsageFlow Claude connection")
	}
	if err := save(data); err != nil {
		revokeUnsavedConnection(client, connection)
		return claudeConnection{}, err
	}
	fmt.Fprintln(os.Stderr, "UsageFlow Claude connection saved.")
	return connection, nil
}

func showPairingCode(ctx context.Context, code string) {
	fmt.Fprintf(os.Stderr, "Open %s and enter code %s to connect UsageFlow.\n", consolePairingURL, code)
	if runtime.GOOS == "darwin" {
		_ = exec.CommandContext(ctx, "/usr/bin/open", consolePairingURL).Run()
	}
}

func revokeUnsavedConnection(client pairingClient, connection claudeConnection) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.revoke(ctx, connection); err != nil {
		fmt.Fprintln(os.Stderr, "Could not revoke the unsaved UsageFlow Claude credential. Check the connection in UsageFlow.")
	}
}
