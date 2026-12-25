package wham

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mfreceiver/gpt-quota/internal/auth"
)

const plusSample = `{
  "user_id": "u1", "account_id": "acc1", "email": "a@b.c", "plan_type": "plus",
  "rate_limit": {
    "allowed": true, "limit_reached": false,
    "primary_window": {"used_percent": 42.5, "limit_window_seconds": 18000, "reset_after_seconds": 900, "reset_at": 1790000000},
    "secondary_window": {"used_percent": 10.0, "limit_window_seconds": 604800, "reset_after_seconds": 100000, "reset_at": 1790600000}
  },
  "code_review_rate_limit": null, "additional_rate_limits": null,
  "model_usage": {}, "credits": {"has_credits": false, "unlimited": false},
  "rate_limit_reached_type": null, "promo": null, "rate_limit_reset_credits": null
}`

const proSample = `{
  "user_id": "u2", "account_id": "acc2", "email": "p@q.r", "plan_type": "pro",
  "rate_limit": {
    "allowed": true, "limit_reached": false,
    "primary_window": {"used_percent": 80, "limit_window_seconds": 604800, "reset_after_seconds": 1, "reset_at": 1790600000},
    "secondary_window": null
  }
}`

const exhaustedReason = `{"type":"rate_limit_reached"}`

const exhaustedSample = `{
  "plan_type": "plus",
  "rate_limit": {
    "allowed": false, "limit_reached": true,
    "primary_window": {"used_percent": 100, "limit_window_seconds": 18000, "reset_at": 1800000000},
    "secondary_window": {"used_percent": 12.5, "limit_window_seconds": 604800, "reset_at": 1800500000}
  },
  "rate_limit_reached_type": ` + exhaustedReason + `
}`

func TestParsePlusTwoWindows(t *testing.T) {
	u, err := Parse([]byte(plusSample))
	if err != nil {
		t.Fatal(err)
	}
	if u.PlanType != "plus" {
		t.Fatalf("plan_type = %q", u.PlanType)
	}
	w1 := u.RateLimit.PrimaryWindow
	if w1 == nil || *w1.LimitWindowSecs != 18000 || *w1.UsedPercent != 42.5 || *w1.ResetAt != 1790000000 {
		t.Fatalf("primary window wrong: %+v", w1)
	}
	w2 := u.RateLimit.SecondaryWindow
	if w2 == nil || *w2.LimitWindowSecs != 604800 {
		t.Fatalf("secondary window wrong: %+v", w2)
	}
}

func TestParseProWeekly(t *testing.T) {
	u, err := Parse([]byte(proSample))
	if err != nil {
		t.Fatal(err)
	}
	if u.RateLimit.PrimaryWindow == nil || *u.RateLimit.PrimaryWindow.LimitWindowSecs != 604800 {
		t.Fatal("pro primary should be 604800")
	}
	if u.RateLimit.SecondaryWindow != nil {
		t.Fatal("pro secondary should be null")
	}
}

func TestParseMissingRateLimit(t *testing.T) {
	if _, err := Parse([]byte(`{"user_id":"u"}`)); err == nil {
		t.Fatal("expected error for missing rate_limit")
	}
	if _, err := Parse([]byte(`{bad`)); err == nil {
		t.Fatal("expected error for invalid json")
	}
}

func TestParseLenientMissingFields(t *testing.T) {
	u, err := Parse([]byte(`{"rate_limit":{"primary_window":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if u.RateLimit.PrimaryWindow.UsedPercent != nil {
		t.Fatal("used_percent should be nil when absent")
	}
}

func assertExhaustedUsage(t *testing.T, u *Usage) {
	t.Helper()
	if u.RateLimit == nil || u.RateLimit.LimitReached == nil || !*u.RateLimit.LimitReached ||
		u.RateLimit.Allowed == nil || *u.RateLimit.Allowed {
		t.Fatalf("expected an exhausted rate_limit, got %+v", u.RateLimit)
	}
	if got := string(u.RateLimitReachedType); got != exhaustedReason {
		t.Errorf("rate_limit_reached_type = %s, want %s", got, exhaustedReason)
	}
	if got := string(u.Raw); got != exhaustedSample {
		t.Errorf("Raw did not preserve the fixture: %s", got)
	}
}

func TestParseExhaustedUsage(t *testing.T) {
	u, err := Parse([]byte(exhaustedSample))
	if err != nil {
		t.Fatal(err)
	}
	assertExhaustedUsage(t, u)
}

func TestParseRateLimitReachedTypeOtherShapes(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"null", plusSample, "null"},
		{"missing", proSample, ""},
		{"legacy string", `{"rate_limit":{},"rate_limit_reached_type":"rate_limit_reached"}`, `"rate_limit_reached"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := Parse([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(u.RateLimitReachedType); got != tc.want {
				t.Errorf("rate_limit_reached_type = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchHeadersAndProxy(t *testing.T) {
	var gotAuth, gotAcct, gotBeta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAcct = r.Header.Get("ChatGPT-Account-Id")
		gotBeta = r.Header.Get("OpenAI-Beta")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(plusSample)) //nolint:errcheck
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL}
	u, err := c.Fetch(context.Background(), auth.Account{AccessToken: "tok", AccountID: "acc"})
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" || gotAcct != "acc" || gotBeta != "codex-1" {
		t.Fatalf("headers wrong: %q %q %q", gotAuth, gotAcct, gotBeta)
	}
	if u == nil || u.RateLimit == nil {
		t.Fatal("bad usage")
	}
}

func TestFetchExhaustedUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(exhaustedSample)) //nolint:errcheck
	}))
	defer srv.Close()

	c := &Client{Base: srv.URL}
	u, err := c.Fetch(context.Background(), auth.Account{AccessToken: "tok", AccountID: "acc"})
	if err != nil {
		t.Fatal(err)
	}
	assertExhaustedUsage(t, u)
}

func TestFetchNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("nope")) //nolint:errcheck
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL}
	_, err := c.Fetch(context.Background(), auth.Account{AccessToken: "t", AccountID: "a"})
	se, ok := err.(*StatusError)
	if !ok || se.Code != 403 {
		t.Fatalf("want StatusError 403, got %v", err)
	}
}

func TestFetchBodyTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"rate_limit":{"primary_window":{"padding":"` + strings.Repeat("x", MaxBody) + `"}}}`)) //nolint:errcheck
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL}
	if _, err := c.Fetch(context.Background(), auth.Account{AccessToken: "t", AccountID: "a"}); err == nil {
		t.Fatal("expected size error")
	}
}
