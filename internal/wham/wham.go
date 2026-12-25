// Package wham talks to https://chatgpt.com/backend-api/wham/usage.
package wham

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/auth"
)

// UpstreamURL is the fixed upstream endpoint.
const UpstreamURL = "https://chatgpt.com/backend-api/wham/usage"

// MaxBody is the response body size cap (1 MiB).
const MaxBody = 1 << 20

// RawMax is the cap applied before storing raw JSON in the DB.
const RawMax = 64 << 10

// Window is one rate-limit window; all fields optional.
type Window struct {
	UsedPercent     *float64 `json:"used_percent"`
	LimitWindowSecs *int64   `json:"limit_window_seconds"`
	ResetAfterSecs  *int64   `json:"reset_after_seconds"`
	ResetAt         *int64   `json:"reset_at"`
}

// RateLimit is the top-level rate_limit object.
type RateLimit struct {
	Allowed         *bool   `json:"allowed"`
	LimitReached    *bool   `json:"limit_reached"`
	PrimaryWindow   *Window `json:"primary_window"`
	SecondaryWindow *Window `json:"secondary_window"`
}

// AdditionalRateLimit mirrors entries of additional_rate_limits.
type AdditionalRateLimit struct {
	LimitName      string     `json:"limit_name"`
	MeteredFeature string     `json:"metered_feature"`
	RateLimit      *RateLimit `json:"rate_limit"`
}

// Usage is the parsed upstream response. Everything except rate_limit
// presence is optional and lenient.
type Usage struct {
	UserID               string                     `json:"user_id"`
	AccountID            string                     `json:"account_id"`
	Email                string                     `json:"email"`
	PlanType             string                     `json:"plan_type"`
	RateLimit            *RateLimit                 `json:"rate_limit"`
	CodeReviewRateLimit  json.RawMessage            `json:"code_review_rate_limit"`
	AdditionalRateLimits []AdditionalRateLimit      `json:"additional_rate_limits"`
	ModelUsage           map[string]json.RawMessage `json:"model_usage"`
	RateLimitReachedType json.RawMessage            `json:"rate_limit_reached_type"` // upstream object, null, or legacy string
	Raw                  json.RawMessage            `json:"-"`
}

// Client fetches usage from upstream.
type Client struct {
	Base string // override for tests; empty = UpstreamURL
	HTTP *http.Client
}

// Fetch performs one upstream request with the given account identity.
// Non-200 responses return a StatusError without the body.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("upstream status %d", e.Code) }

func (c *Client) Fetch(ctx context.Context, acct auth.Account) (*Usage, error) {
	base := c.Base
	if base == "" {
		base = UpstreamURL
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	req.Header.Set("ChatGPT-Account-Id", acct.AccountID)
	req.Header.Set("OpenAI-Beta", "codex-1")
	req.Header.Set("Oai-Language", "zh-CN")
	req.Header.Set("Originator", "Codex Desktop")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Priority", "u=4, i")

	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)) //nolint:errcheck
		return nil, &StatusError{Code: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody+1))
	if err != nil {
		// The response decoded as gzip while being read: a truncated or
		// corrupt gzip stream (and any transport read error) surfaces
		// here — label it so the caller's log says "read usage body"
		// instead of a bare error.
		return nil, fmt.Errorf("read usage body: %w", err)
	}
	if len(body) > MaxBody {
		return nil, fmt.Errorf("upstream body exceeds %d bytes", MaxBody)
	}
	u, err := Parse(body)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// Parse decodes a wham usage response. Only a missing rate_limit object
// or invalid JSON is an error.
func Parse(data []byte) (*Usage, error) {
	var u Usage
	if err := json.Unmarshal(data, &u); err != nil {
		return nil, fmt.Errorf("parse usage json: %w", err)
	}
	if u.RateLimit == nil {
		return nil, fmt.Errorf("usage json: missing rate_limit")
	}
	u.Raw = append(json.RawMessage(nil), data...)
	return &u, nil
}

// TruncateRaw caps raw JSON for storage.
func TruncateRaw(raw json.RawMessage) []byte {
	if len(raw) > RawMax {
		return raw[:RawMax]
	}
	return raw
}

// TrimSpaceBody is a helper used by the proxy path.
func TrimSpaceBody(b []byte) []byte { return bytes.TrimSpace(b) }
