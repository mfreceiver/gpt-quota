// Package server implements the query plane: live wham/usage proxy with
// a "meter" block aggregating local metering, plus a dashboard page.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/auth"
	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
	"github.com/mfreceiver/gpt-quota/internal/wham"
)

// Options configures the query-plane server.
type Options struct {
	Token        string
	DisplayName  string         // tenant name shown in the page title
	Prices       *prices.Table  // required since v0.2.0 (no built-in default)
	Aliases      *aliases.Table // nil = aliasing disabled
	Store        *store.Store
	UpstreamBase string       // test override for the wham upstream
	HTTPClient   *http.Client // optional override of the wham HTTP client
	Now          func() time.Time
}

// Server holds shared state.
type Server struct {
	opt      Options
	client   *wham.Client
	authPath string
}

// New builds a Server.
func New(authPath string, opt Options) *Server {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Prices == nil {
		panic("server.New: Options.Prices is required since v0.2.0")
	}
	return &Server{
		opt:      opt,
		client:   &wham.Client{Base: opt.UpstreamBase, HTTP: opt.HTTPClient},
		authPath: authPath,
	}
}

// Handler returns the mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/usage", s.handleUsage)
	mux.HandleFunc("/usage/requests", s.handleUsageRequests)
	mux.HandleFunc("/usage/daily", s.handleUsageDaily)
	mux.HandleFunc("/usage/prices", s.handleUsagePrices)
	mux.HandleFunc("/", s.handleIndex)
	return mux
}

// authCookieName is the HttpOnly session cookie exchanged for a valid
// ?token= on first entry. No explicit Path is set: per RFC 6265 the
// browser scopes the cookie to the request URL's directory, which is the
// tenant prefix behind a non-stripping proxy ("/tenant/...") and "/" for a
// stripping one — tenant isolation without server-side prefix knowledge.
const authCookieName = "gq_auth"

// authCookieMaxAge is the session lifetime (30 days).
const authCookieMaxAge = 30 * 24 * int64(time.Hour/time.Second)

// cookieSafe reports whether tok can round-trip a cookie value: bytes
// outside the RFC 6265 valid set (incl. '"', '\\', ';', ',') are silently
// dropped by cookie serialization, which would corrupt the credential.
// Cookie-unsafe tokens keep the legacy ?token= direct-render path.
func cookieSafe(tok string) bool {
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c < 0x20 || c == '"' || c == ',' || c == ';' || c == '\\' || c >= 0x7f {
			return false
		}
	}
	return true
}

func (s *Server) validToken(tok string) bool {
	if tok == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(s.opt.Token)) == 1
}

// CheckToken verifies credentials in constant time. Order: Bearer header
// (API callers), ?token= (legacy/dashboard entry), then the HttpOnly
// gq_auth cookie set by the dashboard's token-exchange redirect.
func (s *Server) CheckToken(r *http.Request) bool {
	tok := ""
	if h := r.Header.Get("Authorization"); h != "" {
		const p = "Bearer "
		if len(h) > len(p) && strings.EqualFold(h[:len(p)], p) {
			tok = h[len(p):]
		}
	}
	if tok == "" {
		tok = r.URL.Query().Get("token")
	}
	if tok == "" {
		if c, err := r.Cookie(authCookieName); err == nil {
			tok = c.Value
		}
	}
	return s.validToken(tok)
}

func (s *Server) authFail(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="gptquota"`)
	writeJSONErr(w, http.StatusUnauthorized, "unauthorized")
}

func writeJSONErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg}) //nolint:errcheck
}

// errAuth masks auth-file errors: the message must not leak paths or ids.
var errAuth = errors.New("auth unavailable")

// fetchLive loads auth (fresh on every call) and fetches upstream. There
// is no polling and no caching — each request triggers one upstream call.
func (s *Server) fetchLive(ctx context.Context) (*wham.Usage, error) {
	acct, err := auth.Load(s.authPath)
	if err != nil {
		// Server-side only: the client still sees the masked errAuth.
		log.Printf("usage fetch failed: auth load: %v", err)
		return nil, errAuth
	}
	u, err := s.client.Fetch(ctx, acct)
	if err != nil {
		// Concrete cause (gzip decode / JSON parse / oversized body /
		// upstream status / transport) — previously invisible: every
		// failure surfaced to the user as a bare 502 with no log line
		// anywhere, which made outages undiagnosable. Never logged for
		// a client that already disconnected. No token / account_id /
		// email is ever part of these error strings.
		if !errors.Is(err, context.Canceled) {
			log.Printf("usage fetch failed: %v", err)
		}
		return nil, err
	}
	return u, nil
}

// writeFetchErr answers a fetchLive failure. The failure class is encoded
// in the status + message (500 auth, 504 timeout, 502 "upstream status N",
// 502 generic), so an nginx access log alone identifies the class of the
// next outage; fetchLive logs the concrete cause server-side.
func writeFetchErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errAuth):
		writeJSONErr(w, http.StatusInternalServerError, "auth unavailable")
	case errors.Is(err, context.Canceled):
		return // client gone: nothing to answer
	case errors.Is(err, context.DeadlineExceeded):
		// The upstream call timed out (wham client 30s Timeout or an
		// upstream deadline) while the client is still there: answer
		// 504 instead of silently dropping.
		writeJSONErr(w, http.StatusGatewayTimeout, "upstream request timed out")
	default:
		var se *wham.StatusError
		if errors.As(err, &se) {
			writeJSONErr(w, http.StatusBadGateway, fmt.Sprintf("upstream status %d", se.Code))
		} else {
			writeJSONErr(w, http.StatusBadGateway, "upstream request failed")
		}
	}
}

// MeterWindow is one window of the "meter" block.
type MeterWindow struct {
	Kind        string   `json:"kind"`
	UsedPercent *float64 `json:"used_percent"`
	ResetAt     *int64   `json:"reset_at"`
	// ResetAfterSecs mirrors upstream reset_after_seconds; equal to
	// window_seconds means the window never started (no request in the
	// whole window span).
	ResetAfterSecs     *int64 `json:"reset_after_seconds"`
	WindowSeconds      *int64 `json:"window_seconds"`
	StartedAt          *int64 `json:"started_at"` // reset_at − window_seconds; null when unknown
	MeteredTokens      int64  `json:"metered_tokens"`
	MeteredCostMicro   int64  `json:"metered_cost_micro"`
	EstPoolTokens      *int64 `json:"est_pool_tokens"`
	EstRemainingTokens *int64 `json:"est_remaining_tokens"`
	// EstPoolCostMicro is the reverse-derived pool cost:
	// metered_cost_micro ÷ used_percent; null = no calibration point.
	EstPoolCostMicro *float64     `json:"est_pool_cost_micro"`
	Models           []ModelUsage `json:"models"` // per-model usage inside this window
}

// Meter is the object injected as the top-level "meter" field of the
// /usage response. metered_* values are exact local metering; est_*
// values are calibration-derived estimates.
type Meter struct {
	Windows          []MeterWindow `json:"windows"`
	PriceTableSHA256 string        `json:"price_table_sha256"`
	GeneratedAt      string        `json:"generated_at"`
	Note             string        `json:"note"`
	// FallbackModels lists models metered in the current windows whose
	// per-token price came from the fallback price table entry (unknown
	// model): their metered_cost contributions are estimates, not exact.
	// Omitted when empty.
	FallbackModels []string `json:"fallback_models,omitempty"`
}

// BuildMeter computes the meter block: per window, local requests since
// the window start (reset_at - limit_window_seconds) are aggregated, and
// the assumed pool size is calibrated as metered_tokens/used_percent.
func (s *Server) BuildMeter(u *wham.Usage) Meter {
	now := s.opt.Now()
	m := Meter{
		PriceTableSHA256: s.opt.Prices.SHA256(),
		GeneratedAt:      now.UTC().Format(time.RFC3339),
		Note:             "metered_* are exact local metering; est_* are pool-size estimates calibrated from used_percent; not OpenAI data",
	}
	add := func(kind string, w *wham.Window) {
		if w == nil || w.UsedPercent == nil {
			return
		}
		mw := MeterWindow{
			Kind:           kind,
			UsedPercent:    w.UsedPercent,
			ResetAt:        w.ResetAt,
			ResetAfterSecs: w.ResetAfterSecs,
			WindowSeconds:  w.LimitWindowSecs,
		}
		if w.ResetAt != nil && w.LimitWindowSecs != nil {
			windowStart := time.Unix(*w.ResetAt-*w.LimitWindowSecs, 0)
			started := *w.ResetAt - *w.LimitWindowSecs
			mw.StartedAt = &started
			// ONE grouped query drives models AND the window totals, so
			// both always describe the same snapshot (totals are the sum
			// over the per-model rows).
			aggs, err := s.opt.Store.AggregateByModelRange(windowStart, time.Time{})
			if err != nil {
				log.Printf("meter model aggregate failed: %v", err)
			} else {
				var tokens, cost int64
				for _, a := range aggs {
					tokens += a.PromptTokens + a.CompletionTokens
					cost += a.CostMicro
					if _, ok := s.opt.Prices.Model(a.Model); !ok {
						m.FallbackModels = append(m.FallbackModels, a.Model)
					}
				}
				mw.Models = s.buildModelUsages(aggs)
				mw.MeteredTokens = tokens
				mw.MeteredCostMicro = cost
				// Calibration needs BOTH a nonzero used_percent AND
				// nonzero local metering: metered=0 with used>0 would
				// calibrate a nonsensical est_pool of 0, so est_*
				// stay null (no calibration point) instead.
				if tokens > 0 && *w.UsedPercent > 0 {
					pool := int64(float64(tokens) / (*w.UsedPercent / 100))
					mw.EstPoolTokens = &pool
					rem := pool - tokens
					if rem < 0 {
						rem = 0
					}
					mw.EstRemainingTokens = &rem
					estCost := float64(cost) / (*w.UsedPercent / 100)
					mw.EstPoolCostMicro = &estCost
				}
			}
		}
		m.Windows = append(m.Windows, mw)
	}
	add("primary", u.RateLimit.PrimaryWindow)
	add("secondary", u.RateLimit.SecondaryWindow)
	// Dedupe (the same model may appear in both windows' aggregates).
	if len(m.FallbackModels) > 1 {
		sort.Strings(m.FallbackModels)
		out := m.FallbackModels[:1]
		for _, v := range m.FallbackModels[1:] {
			if v != out[len(out)-1] {
				out = append(out, v)
			}
		}
		m.FallbackModels = out
	}
	return m
}

// injectMeter adds the meter object on top of the verbatim upstream JSON
// without touching any original field.
func injectMeter(raw []byte, m Meter) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	mb, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	top["meter"] = mb
	return json.Marshal(top)
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	// All /usage responses (including errors) must bypass caches.
	w.Header().Set("Cache-Control", "no-store")
	if !s.CheckToken(r) {
		s.authFail(w)
		return
	}
	if r.Method != http.MethodGet {
		writeJSONErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	u, err := s.fetchLive(r.Context())
	if err != nil {
		writeFetchErr(w, err)
		return
	}
	body, err := injectMeter(u.Raw, s.BuildMeter(u))
	if err != nil {
		log.Printf("meter injection failed: %v", err)
		body = u.Raw
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body) //nolint:errcheck
}

// usageAPICommon guards one /usage/* sub-resource: no-store, token auth
// (JSON 401 like /usage), GET only.
func (s *Server) usageAPICommon(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !s.CheckToken(r) {
		s.authFail(w)
		return false
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

// writeQueryErr maps a builder error: invalid from/to values (including
// an oversized /usage/daily span) become a 400 with a generic message;
// anything else becomes a 500 generic message — internals are never
// echoed to the client.
func writeQueryErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errBadTime) {
		writeJSONErr(w, http.StatusBadRequest, "invalid from/to")
		return
	}
	writeJSONErr(w, http.StatusInternalServerError, "query failed")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func (s *Server) handleUsageRequests(w http.ResponseWriter, r *http.Request) {
	if !s.usageAPICommon(w, r) {
		return
	}
	res, err := s.buildUsageRequests(r.URL.Query())
	if err != nil {
		writeQueryErr(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleUsageDaily(w http.ResponseWriter, r *http.Request) {
	if !s.usageAPICommon(w, r) {
		return
	}
	res, err := s.buildUsageDaily(r.URL.Query())
	if err != nil {
		writeQueryErr(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) handleUsagePrices(w http.ResponseWriter, r *http.Request) {
	if !s.usageAPICommon(w, r) {
		return
	}
	writeJSON(w, s.buildUsagePrices())
}

// PruneDaily runs retention cleanup at startup and then once a day.
func (s *Server) PruneDaily(ctx context.Context, retention time.Duration) {
	run := func() {
		n, err := s.opt.Store.Prune(s.opt.Now())
		if err != nil {
			log.Printf("prune failed: %v", err)
		} else if n > 0 {
			log.Printf("prune removed %d requests", n)
		}
	}
	run()
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}
