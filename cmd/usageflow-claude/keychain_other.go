//go:build !darwin || !cgo

package main

import "errors"

var errKeychainUnavailable = errors.New("saved UsageFlow connections require a macOS build with Keychain support. For this session, set USAGEFLOW_API_KEY, USAGEFLOW_WORKFLOW, and USAGEFLOW_IDENTITY")

func loadKeychainConnection() ([]byte, error) { return nil, errKeychainUnavailable }
func saveKeychainConnection([]byte) error     { return errKeychainUnavailable }
func deleteKeychainConnection() error         { return errKeychainUnavailable }
