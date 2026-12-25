// Package auth reads and parses the upstream account auth JSON file.
package auth

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Account holds the identity used to call the upstream wham API.
type Account struct {
	AccessToken string
	AccountID   string
}

// Load reads path and parses the auth JSON. It fails if required fields
// are missing or the file contains trailing garbage.
func Load(path string) (Account, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Account{}, fmt.Errorf("read auth file: %w", err)
	}
	return Parse(data)
}

// Parse parses auth JSON bytes. Missing fields or trailing garbage fail.
func Parse(data []byte) (Account, error) {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	var raw struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
	}
	if err := dec.Decode(&raw); err != nil {
		return Account{}, fmt.Errorf("parse auth json: %w", err)
	}
	// Reject trailing garbage (e.g. concatenated JSON documents).
	if dec.More() {
		return Account{}, fmt.Errorf("parse auth json: trailing data")
	}
	if raw.AccessToken == "" {
		return Account{}, fmt.Errorf("auth json: missing access_token")
	}
	if raw.AccountID == "" {
		return Account{}, fmt.Errorf("auth json: missing account_id")
	}
	return Account{AccessToken: raw.AccessToken, AccountID: raw.AccountID}, nil
}
