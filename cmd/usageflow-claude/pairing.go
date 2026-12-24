package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const consolePairingURL = "https://console.usageflow.io/auth/codex"
const deviceEndpoint = "https://api.usageflow.io/api/v1/codex/device"

var errMissingConnection = errors.New("UsageFlow Claude connection is missing")
var errExpiredConnection = errors.New("UsageFlow Claude connection is expired or revoked")
var validUserCode = regexp.MustCompile(`^[A-Z0-9-]{6,32}$`)

type claudeConnection struct {
	Version        int    `json:"version"`
	AccountID      string `json:"accountId"`
	ApplicationID  string `json:"applicationId"`
	Workflow       string `json:"workflow"`
	Identity       string `json:"identity"`
	InstallationID string `json:"installationId"`
	APIKey         string `json:"apiKey"`
}

func (c claudeConnection) valid() bool {
	return c.Version == 1 && c.AccountID != "" && c.ApplicationID != "" &&
		c.Workflow != "" && c.Identity != "" && c.InstallationID != "" &&
		strings.HasPrefix(c.APIKey, "uf_codex_") && len(c.APIKey) <= 128
}

type deviceAuthorization struct {
	DeviceCode string `json:"deviceCode"`
	UserCode   string `json:"userCode"`
	ExpiresIn  int    `json:"expiresIn"`
	Interval   int    `json:"interval"`
}

type pairingClient struct {
	endpoint string
	http     *http.Client
}

func newPairingClient() pairingClient {
	return pairingClient{
		endpoint: deviceEndpoint,
		http: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (p pairingClient) request(ctx context.Context, method, path, key string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return 0, errors.New("could not encode UsageFlow connection request")
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, p.endpoint+path, body)
	if err != nil {
		return 0, errors.New("could not create UsageFlow connection request")
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("x-usage-key", key)
	}

	res, err := p.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, errors.New("could not reach UsageFlow")
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusOK && output != nil {
		data, err := io.ReadAll(io.LimitReader(res.Body, 8193))
		if err != nil || len(data) > 8192 || json.Unmarshal(data, output) != nil {
			return 0, errors.New("UsageFlow returned an invalid connection response")
		}
	}
	return res.StatusCode, nil
}

func (p pairingClient) start(ctx context.Context) (deviceAuthorization, error) {
	var authorization deviceAuthorization
	status, err := p.request(ctx, http.MethodPost, "/start", "", map[string]string{"tool": "claude"}, &authorization)
	if err != nil {
		return deviceAuthorization{}, err
	}
	if status != http.StatusOK {
		return deviceAuthorization{}, fmt.Errorf("UsageFlow could not start browser approval (HTTP %d)", status)
	}
	if len(authorization.DeviceCode) < 32 || len(authorization.DeviceCode) > 128 ||
		!validUserCode.MatchString(authorization.UserCode) ||
		authorization.ExpiresIn < 1 || authorization.ExpiresIn > 900 ||
		authorization.Interval < 1 || authorization.Interval > 60 {
		return deviceAuthorization{}, errors.New("UsageFlow returned invalid browser approval details")
	}
	return authorization, nil
}

func (p pairingClient) exchange(ctx context.Context, authorization deviceAuthorization) (claudeConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(authorization.ExpiresIn)*time.Second)
	defer cancel()

	interval := time.Duration(authorization.Interval) * time.Second
	timer := time.NewTimer(interval)
	defer timer.Stop()
	input := struct {
		DeviceCode string `json:"deviceCode"`
	}{authorization.DeviceCode}
	for {
		select {
		case <-ctx.Done():
			return claudeConnection{}, pairingContextError(ctx.Err())
		case <-timer.C:
		}

		var connection claudeConnection
		status, err := p.request(ctx, http.MethodPost, "/exchange", "", input, &connection)
		if err != nil {
			return claudeConnection{}, pairingContextError(err)
		}
		switch status {
		case http.StatusOK:
			connection.Version = 1
			if !connection.valid() {
				return claudeConnection{}, errors.New("UsageFlow returned an incomplete Claude connection")
			}
			return connection, nil
		case http.StatusAccepted:
			timer.Reset(interval)
		case http.StatusTooManyRequests:
			interval += 5 * time.Second
			timer.Reset(interval)
		case http.StatusNotFound, http.StatusGone:
			return claudeConnection{}, errors.New("UsageFlow browser approval expired or was already used")
		case http.StatusForbidden:
			return claudeConnection{}, errors.New("UsageFlow blocked the connection. Check your account access and plan in the Console")
		default:
			return claudeConnection{}, fmt.Errorf("UsageFlow could not complete browser approval (HTTP %d)", status)
		}
	}
}

func pairingContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("UsageFlow browser approval expired")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("UsageFlow browser approval cancelled")
	}
	return err
}

func (p pairingClient) status(ctx context.Context, connection claudeConnection) error {
	status, err := p.request(ctx, http.MethodGet, "/status", connection.APIKey, nil, nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusNoContent:
		return nil
	case http.StatusUnauthorized:
		return errExpiredConnection
	default:
		return fmt.Errorf("could not verify the UsageFlow Claude connection (HTTP %d)", status)
	}
}

func (p pairingClient) revoke(ctx context.Context, connection claudeConnection) error {
	input := struct {
		InstallationID string `json:"installationId"`
	}{connection.InstallationID}
	status, err := p.request(ctx, http.MethodPost, "/revoke", connection.APIKey, input, nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("could not revoke the UsageFlow Claude connection (HTTP %d)", status)
	}
	return nil
}
