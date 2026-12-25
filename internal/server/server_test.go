package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

// jarClient returns a client with a cookie jar: entering via ?token=
// redirects to the clean URL, so following the redirect needs the jar to
// replay the freshly set gq_auth cookie.
func jarClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar}
}

const whamPlusBody = `{
  "user_id": "u1", "account_id": "acct1", "email": "x@example.com", "plan_type": "plus",
  "rate_limit": {
    "allowed": true, "limit_reached": false,
    "primary_window": {"used_percent": 40.0, "limit_window_seconds": 18000, "reset_after_seconds": 3600, "reset_at": 1790000000},
    "secondary_window": {"used_percent": 12.5, "limit_window_seconds": 604800, "reset_after_seconds": 100000, "reset_at": 1790500000}
  },
  "credits": {"has_credits": false}
}`

func setup(t *testing.T, upstreamStatus int, upstreamBody string, authOK bool, rows func(st *store.Store)) (*httptest.Server, *store.Store) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(upstreamStatus)
		w.Write([]byte(upstreamBody)) //nolint:errcheck
	}))
	t.Cleanup(up.Close)

	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	if authOK {
		os.WriteFile(authPath, []byte(`{"access_token":"at","account_id":"acct1"}`), 0o600) //nolint:errcheck
	} else {
		os.WriteFile(authPath, []byte(`{}`), 0o600) //nolint:errcheck
	}
	st, err := store.Open(filepath.Join(dir, "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if rows != nil {
		rows(st)
	}
	now := time.Unix(1789999000, 0) // inside primary window [1789982000,1790000000]
	s := New(authPath, Options{Token: "sekrit", Prices: loadSeedPrices(t), Store: st, UpstreamBase: up.URL, Now: func() time.Time { return now }})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, st
}

func TestTokenCheck(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	resp, err := http.Get(srv.URL + "/usage")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("no token = %d, want 401", resp.StatusCode)
	}
	// wrong token
	resp3, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "wrong"))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 401 {
		t.Errorf("wrong token = %d, want 401", resp3.StatusCode)
	}
	// query param token also works
	resp4, err := http.Get(srv.URL + "/?token=sekrit")
	if err != nil || resp4.StatusCode != 200 {
		t.Errorf("?token= access failed: %v %d", err, resp4.StatusCode)
	}
	resp4.Body.Close()
}

func withAuth(url, tok string) *http.Request {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	return req
}

func TestUsageMeterInjectionEndToEnd(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		// 1000 tokens metered inside the primary window (start 1789982000)
		st.InsertRequest(time.Unix(1789990000, 0), "example-model-4-alpha", 600, 0, 400, 12345, true) //nolint:errcheck
		// outside both windows
		st.InsertRequest(time.Unix(1000000, 0), "m", 99999, 0, 0, 0, true) //nolint:errcheck
	})
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var top map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&top); err != nil {
		t.Fatal(err)
	}
	// upstream JSON preserved verbatim at top level
	if string(top["plan_type"]) != `"plus"` || top["rate_limit"] == nil || top["credits"] == nil {
		t.Errorf("upstream fields lost: %v", top)
	}
	var m Meter
	if err := json.Unmarshal(top["meter"], &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Windows) != 2 {
		t.Fatalf("windows = %d, want 2", len(m.Windows))
	}
	pw := m.Windows[0]
	if pw.Kind != "primary" || pw.MeteredTokens != 1000 || pw.MeteredCostMicro != 12345 {
		t.Errorf("primary window = %+v", pw)
	}
	// used 40% → pool = 1000/0.4 = 2500
	if pw.EstPoolTokens == nil || *pw.EstPoolTokens != 2500 {
		t.Errorf("est_pool = %v, want 2500", pw.EstPoolTokens)
	}
	if pw.EstRemainingTokens == nil || *pw.EstRemainingTokens != 1500 {
		t.Errorf("est_remaining = %v, want 1500", pw.EstRemainingTokens)
	}
	// reverse-derived pool cost: 12345µUSD / 0.4 = 30862.5
	if pw.EstPoolCostMicro == nil || *pw.EstPoolCostMicro < 30862 || *pw.EstPoolCostMicro > 30863 {
		t.Errorf("est_pool_cost_micro = %v, want ~30862.5", pw.EstPoolCostMicro)
	}
	// window start: 1790000000 - 18000 = 1789982000
	if pw.StartedAt == nil || *pw.StartedAt != 1789982000 {
		t.Errorf("started_at = %v, want 1789982000", pw.StartedAt)
	}
	// per-window model table rides along (additive field)
	if len(pw.Models) != 1 || pw.Models[0].Model != "example-model-4-alpha" || pw.Models[0].Requests != 1 {
		t.Errorf("primary models = %+v", pw.Models)
	}
	sw := m.Windows[1]
	if sw.Kind != "secondary" || sw.MeteredTokens != 1000 {
		t.Errorf("secondary window = %+v", sw)
	}
	if m.PriceTableSHA256 == "" || m.GeneratedAt == "" {
		t.Errorf("meter meta missing: %+v", m)
	}
}

func TestUsageZeroPercentNullPool(t *testing.T) {
	body := strings.Replace(whamPlusBody, `"used_percent": 40.0`, `"used_percent": 0`, 1)
	srv, _ := setup(t, 200, body, true, func(st *store.Store) {
		st.InsertRequest(time.Unix(1789990000, 0), "m", 10, 0, 0, 0, true) //nolint:errcheck
	})
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var top map[string]json.RawMessage
	json.NewDecoder(resp.Body).Decode(&top) //nolint:errcheck
	var m Meter
	json.Unmarshal(top["meter"], &m) //nolint:errcheck
	if m.Windows[0].EstPoolTokens != nil {
		t.Errorf("used=0 must yield null pool, got %v", *m.Windows[0].EstPoolTokens)
	}
	if m.Windows[0].EstPoolCostMicro != nil {
		t.Errorf("used=0 must yield null est_pool_cost, got %v", *m.Windows[0].EstPoolCostMicro)
	}
}

func TestUsageUpstreamNon200(t *testing.T) {
	srv, _ := setup(t, 429, `{"error":"rate limited"}`, true, nil)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	var e map[string]string
	json.NewDecoder(resp.Body).Decode(&e) //nolint:errcheck
	if e["error"] == "" {
		t.Errorf("error envelope missing: %v", e)
	}
	if !strings.Contains(e["error"], "429") {
		t.Errorf("error message lacks status: %v", e)
	}
}

func TestUsageAuthFileFailureNoLeak(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, false, nil)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	body := make([]byte, 4096)
	n, _ := resp.Body.Read(body)
	s := string(body[:n])
	for _, leak := range []string{"auth.json", "access_token", "acct", "tmp"} {
		if strings.Contains(s, leak) || strings.Contains(strings.ToLower(s), leak) {
			t.Errorf("response leaks %q: %q", leak, s)
		}
	}
}

func mustContain(t *testing.T, page, what string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(page, want) {
			t.Errorf("%s missing %q", what, want)
		}
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	buf := new(strings.Builder)
	if _, err := io.Copy(buf, resp.Body); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// --- /usage/requests ---

func TestUsageRequestsAPI(t *testing.T) {
	base := time.Unix(1789990000, 0)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		for i := 0; i < 45; i++ {
			st.InsertRequest(base.Add(time.Duration(i)*time.Second), "aa", 1, 0, 1, 1, true) //nolint:errcheck
		}
		st.InsertRequest(base.Add(-time.Hour), "bb", 1, 0, 0, 2, true) //nolint:errcheck // outside [from,to)
	})
	// from/to boundary: inclusive from, exclusive to; the bb row sits
	// exactly one hour before base.
	from := base.Add(-time.Minute).UTC().Format(time.RFC3339)
	to := base.Add(44 * time.Second).UTC().Format(time.RFC3339)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/requests?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to), "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var r UsageRequests
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// from = base-1min, to = base+44s: the i=44 row lands exactly on to
	// and is excluded (exclusive upper bound) → 44 rows, 3 pages.
	if r.Total != 44 || len(r.Requests) != requestsPageSize {
		t.Errorf("total=%d rows=%d, want 44/%d", r.Total, len(r.Requests), requestsPageSize)
	}
	if r.Page != 1 || r.Pages != 3 || r.PageSize != requestsPageSize {
		t.Errorf("paging = %d/%d size %d", r.Page, r.Pages, r.PageSize)
	}
	if r.From == "" || r.To == "" {
		t.Errorf("echoed bounds missing: %+v", r)
	}
	// newest first: first row is the latest insert
	if r.Requests[0].Model != "aa" {
		t.Errorf("unexpected first row: %+v", r.Requests[0])
	}
	// page clamp: 46 rows total → 3 pages; page 99 clamps to 3 and
	// shows the remaining 6 rows
	resp2, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/requests?page=99", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var r2 UsageRequests
	json.NewDecoder(resp2.Body).Decode(&r2) //nolint:errcheck
	resp2.Body.Close()
	if r2.Page != 3 || len(r2.Requests) != 6 {
		t.Errorf("clamp: page=%d rows=%d, want 3/6", r2.Page, len(r2.Requests))
	}
	// default (no from): anchored to "today" midnight in quotaTZ and echoed
	if r2.From == "" {
		t.Errorf("default from bound must be echoed: %+v", r2)
	}
	// model filter
	resp3, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/requests?model=bb", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var r3 UsageRequests
	json.NewDecoder(resp3.Body).Decode(&r3) //nolint:errcheck
	resp3.Body.Close()
	if r3.Total != 1 || r3.Requests[0].Model != "bb" {
		t.Errorf("model filter = %+v", r3)
	}
	// invalid from → 400
	resp4, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/requests?from=notatime", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != 400 {
		t.Errorf("invalid from = %d, want 400", resp4.StatusCode)
	}
	// date-only from form is accepted
	resp5, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/requests?from=2026-01-02", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	resp5.Body.Close()
	if resp5.StatusCode != 200 {
		t.Errorf("date-only from = %d, want 200", resp5.StatusCode)
	}
}

func TestUsageSubresourcesAuthAndMethod(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	for _, path := range []string{"/usage/requests", "/usage/daily", "/usage/prices"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body := readAll(t, resp)
		if resp.StatusCode != 401 || !strings.Contains(body, `"error"`) {
			t.Errorf("%s no-token = %d, want JSON 401", path, resp.StatusCode)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s Cache-Control = %q", path, cc)
		}
		resp2, err := http.NewRequest("POST", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp2.Header.Set("Authorization", "Bearer sekrit")
		r, err := http.DefaultClient.Do(resp2)
		if err != nil {
			t.Fatal(err)
		}
		body = readAll(t, r)
		if r.StatusCode != 405 {
			t.Errorf("%s POST = %d, want 405", path, r.StatusCode)
		}
		if allow := r.Header.Get("Allow"); allow != "GET" {
			t.Errorf("%s Allow = %q, want GET", path, allow)
		}
		if strings.Contains(body, "sql") || strings.Contains(body, "driver") {
			t.Errorf("405 body leaks internals: %s", body)
		}
	}
}

// TestUsageClosedDBIs500: a non-errBadTime builder failure (closed DB)
// must surface as a generic 500, not a 400 and not leaking internals.
func TestUsageClosedDBIs500(t *testing.T) {
	srv, st := setup(t, 200, whamPlusBody, true, nil)
	st.Close()
	for _, path := range []string{"/usage/requests", "/usage/daily"} {
		resp, err := http.DefaultClient.Do(withAuth(srv.URL+path, "sekrit"))
		if err != nil {
			t.Fatal(err)
		}
		body := readAll(t, resp)
		if resp.StatusCode != 500 {
			t.Errorf("%s closed-DB = %d, want 500", path, resp.StatusCode)
		}
		if strings.Contains(body, "sql") || strings.Contains(body, "database") {
			t.Errorf("%s 500 body leaks internals: %s", path, body)
		}
	}
	// the HTML page follows the same mapping: closed DB is a 500, an
	// oversized daily span is a 400
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	if resp.StatusCode != 500 {
		t.Errorf("page closed-DB = %d, want 500", resp.StatusCode)
	}
}

// TestPageOversizedDailySpanIs400: a from/to span beyond the 90-day cap
// must be a 400 on the HTML page too, not a 500.
func TestPageIndexIgnoresRawFromTo(t *testing.T) {
	// The page drives the daily summary ONLY via the fixed days presets;
	// raw from/to (even oversized/invalid) are ignored, not a 400.
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	c := jarClient(t)
	for _, suffix := range []string{
		"&from=2026-01-01&to=2026-12-31",
		"&from=notatime",
	} {
		resp, err := c.Get(srv.URL + "/?token=sekrit" + suffix)
		if err != nil {
			t.Fatal(err)
		}
		page := readAll(t, resp)
		if resp.StatusCode != 200 || !strings.Contains(page, "逐日汇总") {
			t.Errorf("page with raw from/to %q: status %d, want 200 rendering", suffix, resp.StatusCode)
		}
	}
}

// --- /usage/daily ---

func TestUsageDailyAPI(t *testing.T) {
	base := time.Unix(1789990000, 0) // same CST day as the mocked now (2026-09-21)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(base, "example-model-4-alpha", 600, 100, 400, 780, true)           //nolint:errcheck
		st.InsertRequest(base.Add(time.Second), "unknown-model", 10, 0, 0, 9, true)         //nolint:errcheck
		st.InsertRequest(base.Add(48*time.Hour), "example-model-4-alpha", 1, 0, 0, 1, true) //nolint:errcheck // beyond mocked now
	})
	// default (no from/to): anchored to "today" in quotaTZ — only today's
	// rows are returned; the +48h row falls outside.
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var d UsageDaily
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(d.Days) != 1 {
		t.Fatalf("default days = %+v, want 1 (today only)", d.Days)
	}
	d0 := d.Days[0]
	if d0.Date != base.In(quotaTZ).Format("2006-01-02") || len(d0.Models) != 2 {
		t.Fatalf("day0 = %+v", d0)
	}
	if d.From == "" {
		t.Errorf("default from bound must be echoed: %+v", d)
	}
	// fallback flag on the unknown model, exact price on example-model-4-alpha
	if d0.Models[0].Model == "unknown-model" && !d0.Models[0].CurrentPriceMissing {
		t.Errorf("unknown model must carry current_price_missing: %+v", d0.Models)
	}
	for _, mu := range d0.Models {
		if mu.Model == "example-model-4-alpha" && mu.CurrentPriceMissing {
			t.Errorf("known model must not be flagged: %+v", mu)
		}
	}
	// explicit wide from covers both days (2 quotaTZ calendar days)
	from := base.Add(-time.Minute).In(quotaTZ).Format(time.RFC3339)
	resp1b, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(base.Add(49*time.Hour).In(quotaTZ).Format(time.RFC3339)), "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var d1b UsageDaily
	json.NewDecoder(resp1b.Body).Decode(&d1b) //nolint:errcheck
	resp1b.Body.Close()
	if len(d1b.Days) != 2 {
		t.Errorf("wide-range days = %+v, want 2", d1b.Days)
	}
	// to bound excludes the 48h-later row
	to := base.Add(time.Hour).In(quotaTZ).Format(time.RFC3339)
	resp2, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to), "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var d2 UsageDaily
	json.NewDecoder(resp2.Body).Decode(&d2) //nolint:errcheck
	resp2.Body.Close()
	if len(d2.Days) != 1 {
		t.Errorf("bounded days = %d, want 1", len(d2.Days))
	}
	// span cap: > 90 days → 400
	respSpan, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily?from=2026-01-01&to=2026-12-31", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	respSpan.Body.Close()
	if respSpan.StatusCode != 400 {
		t.Errorf("oversized span = %d, want 400", respSpan.StatusCode)
	}
	// invalid to → 400
	resp3, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily?to=zzz", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 400 {
		t.Errorf("invalid to = %d, want 400", resp3.StatusCode)
	}
}

// TestUsageDailyClipsToRange: a from/to carrying time-of-day must clip to
// exactly [from, to) — rows leaking across the day boundary are a bug.
func TestUsageDailyClipsToRange(t *testing.T) {
	day := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(day.Add(2*time.Hour), "in-range", 10, 0, 0, 10, true)  //nolint:errcheck
		st.InsertRequest(day.Add(6*time.Hour), "out-range", 99, 0, 0, 99, true) //nolint:errcheck // after to
	})
	from := day.Add(1 * time.Hour).In(quotaTZ).Format(time.RFC3339)
	to := day.Add(5 * time.Hour).In(quotaTZ).Format(time.RFC3339)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to), "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var d UsageDaily
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(d.Days) != 1 || len(d.Days[0].Models) != 1 || d.Days[0].Models[0].Model != "in-range" {
		t.Errorf("days = %+v, want one day with only in-range", d.Days)
	}
}

// TestUsageDailyCSTDayBoundary: days are cut at Asia/Shanghai midnight,
// not UTC midnight. 2026-09-22 17:00 UTC is 2026-09-23 01:00 CST.
func TestUsageDailyCSTDayBoundary(t *testing.T) {
	utcLateEvening := time.Date(2026, 9, 22, 17, 0, 0, 0, time.UTC)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(utcLateEvening, "example-model-4-alpha", 1, 0, 0, 1, true) //nolint:errcheck
	})
	from := "2026-09-22" // parsed as CST midnight
	to := "2026-09-24"
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/daily?from="+from+"&to="+to, "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var d UsageDaily
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(d.Days) != 1 || d.Days[0].Date != "2026-09-23" {
		t.Errorf("days = %+v, want single day 2026-09-23 (CST cut)", d.Days)
	}
}

// --- /usage/prices ---

func TestUsagePricesAPI(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage/prices", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	var p UsagePrices
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if p.PriceTableSHA256 == "" || p.FallbackModel != loadSeedPrices(t).Fallback() {
		t.Errorf("prices meta = %+v", p)
	}
	want := 0
	for _, mp := range loadSeedPrices(t).Snapshot() {
		if mp.InMicro != 0 || mp.CachedMicro != 0 || mp.OutMicro != 0 {
			want++
		}
	}
	if len(p.Models) != want {
		t.Errorf("models = %d, want %d (zero-priced hidden)", len(p.Models), want)
	}
	if _, ok := p.Models["example-image-2"]; ok {
		t.Errorf("zero-priced example-image-2 should be hidden from /usage/prices")
	}
}

// --- page ---

func TestIndexPage(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(time.Unix(1789990000, 0), "example-model-4-alpha", 600, 100, 400, 780, true) //nolint:errcheck
		st.InsertRequest(time.Unix(1789992000, 0), "unknown-model", 1000, 0, 0, 4000, true)           //nolint:errcheck
	})
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	for _, want := range []string{
		"plus", "5小时额度", "example-model-4-alpha", "$0.0008",
		// window card: percent / bounds / countdown / pool estimate
		"5小时额度 · 已用", "（剩余", "推算额度", "$0.01",
		// daily table still surfaces models incl. fallback-priced ones
		"请求数", "unknown-model", "现价表缺此模型", "含回退价",
		// time-range form + quick links
		"逐日汇总", "近3天", "近7天", "近14天",
		// request detail (20/page) + daily + prices (grouped order:
		// example-model-5 family w/ base aliases, fast, ultrafast; actual-model
		// column + tier badges)
		"最近 20 个请求", "单价表", "实际模型", "example-model-5-delta", "example-model-6-beta", "example-model-6-gamma", "example-model-5-beta", "example-model-5-alpha",
		"example-alias-delta", "example-alias-alpha", "example-alias-beta-fast", "example-alias-alpha-fast", "example-alias-delta-ultrafast", "badge-fast", "badge-ultrafast",
		// logout clears the session cookie + legacy storage; the token
		// itself must NOT appear in the page source anymore.
		"登出", "document.cookie = 'gq_auth=; Max-Age=0'",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, "sekrit") || strings.Contains(page, "localStorage.setItem") {
		t.Errorf("page leaks the token or still memoizes it in localStorage")
	}
}

func TestIndexPageLoginAndBadToken(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	// no token → HTML login page (not a JSON 401), with auto-redirect JS
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("login content-type = %q, want text/html", ct)
	}
	page := readAll(t, resp)
	mustContain(t, page, "login page", "输入凭证", `name="token"`, "HttpOnly cookie")
	// wrong ?token= → login page again with bad-token notice, so the stored
	// credential gets cleared instead of looping
	resp2, err := http.Get(srv.URL + "/?token=wrong")
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != 401 {
		t.Errorf("bad token status = %d, want 401", resp2.StatusCode)
	}
	page2 := readAll(t, resp2)
	if !strings.Contains(page2, "凭证无效") {
		t.Errorf("bad-token page missing notice")
	}
}

// Quick range links resolve to from/to params, keep the token, reset
// page/model, and are QUERY-ONLY relative URLs ("?...") so they work
// identically behind a prefix-stripping proxy (upstream path "/") and a
// non-stripping one ("/tenant/"): a query-only reference resolves against
// whatever path the browser is on.
func TestIndexDayLinksQueryRelative(t *testing.T) {
	base := time.Unix(1789990000, 0)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(base, "aa", 1, 0, 0, 1, true) //nolint:errcheck
	})
	// stripped prefix: upstream sees "/" — enter via ?token= (client jar
	// follows the 302 and replays the session cookie)
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit&model=aa&page=3&format=csv")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	assertLinks := func(page string) {
		t.Helper()
		// every preset link is a query-only href; exactly 4 presets.
		n := strings.Count(page, `href="?`)
		if n != 4 {
			t.Errorf("preset links must be query-only hrefs: got %d, want 4", n)
		}
		// auth rides the cookie now: links must NOT carry the token
		if strings.Contains(page, "token=sekrit") {
			t.Errorf("links still carry the token param (cookie auth expected)")
		}
		// switching drops the legacy format param
		if strings.Contains(page, "format=csv") {
			t.Errorf("preset links must drop format:\n%s", page)
		}
		// forms have no action attribute (submit back to the current URL)
		if strings.Contains(page, "action=") {
			t.Errorf("forms must omit action (relative submit):\n%s", page)
		}
	}
	assertLinks(page)
	// non-stripped prefix: upstream sees "/tenant/" — same query-only output
	c2 := jarClient(t)
	resp2, err := c2.Get(srv.URL + "/tenant/?token=sekrit&model=aa&page=3&format=csv")
	if err != nil {
		t.Fatal(err)
	}
	assertLinks(readAll(t, resp2))
}

// Raw from/to is ignored: daily defaults to 今天 (preset), so the 72h-old
// row stays out of the daily summary.
func TestIndexCustomRangeFiltersDetailAndDaily(t *testing.T) {
	base := time.Unix(1789990000, 0)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(base, "aa", 600, 100, 400, 780, true)                   //nolint:errcheck
		st.InsertRequest(base.Add(-72*time.Hour), "old-model", 5, 0, 0, 5, true) //nolint:errcheck
	})
	from := base.Add(-time.Hour).UTC().Format(time.RFC3339)
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit&from=" + url.QueryEscape(from))
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	mustContain(t, page, "range page", "最近 20 个请求")
	// Detail is decoupled: it may legitimately show the old row now.
	if strings.Contains(page, "old-model") {
		t.Errorf("daily section leaked out-of-range model")
	}
}

func TestUsageUpstreamTimeout504(t *testing.T) {
	// Upstream slower than the wham client timeout: must surface 504 (not
	// a silent return, which used to swallow the client's timeout).
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Write([]byte(whamPlusBody)) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	os.WriteFile(authPath, []byte(`{"access_token":"at","account_id":"acct1"}`), 0o600) //nolint:errcheck
	st, err := store.Open(filepath.Join(dir, "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(authPath, Options{
		Token: "sekrit", Prices: loadSeedPrices(t), Store: st,
		UpstreamBase: up.URL,
		HTTPClient:   &http.Client{Timeout: 50 * time.Millisecond},
		Now:          func() time.Time { return time.Unix(1789999000, 0) },
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", resp.StatusCode)
	}
	var e map[string]string
	json.NewDecoder(resp.Body).Decode(&e) //nolint:errcheck
	if e["error"] == "" {
		t.Errorf("504 body missing JSON error envelope: %v", e)
	}
}

func TestIndexTokenNotEmbeddedInPage(t *testing.T) {
	// The page no longer embeds the token anywhere (no {{.Token}}, no
	// localStorage memoization): even a token full of HTML/JS metachars
	// must never surface in the rendered page, and the old JS-literal
	// escaping concern is gone entirely.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(whamPlusBody)) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	os.WriteFile(authPath, []byte(`{"access_token":"at","account_id":"acct1"}`), 0o600) //nolint:errcheck
	st, err := store.Open(filepath.Join(dir, "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tok := `a"b\c'</script>d`
	// quote/backslash bytes cannot round-trip a cookie, so entry falls
	// back to legacy direct render (still gated, still no page leak).
	s := New(authPath, Options{Token: tok, Prices: loadSeedPrices(t), Store: st, UpstreamBase: up.URL,
		Now: func() time.Time { return time.Unix(1789999000, 0) }})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/?token=" + url.QueryEscape(tok))
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 (legacy direct render for cookie-unsafe tokens)", resp.StatusCode)
	}
	if strings.Contains(page, tok) {
		t.Errorf("raw token leaked into page source")
	}
	if strings.Contains(page, "localStorage.setItem") {
		t.Errorf("page still memoizes the token")
	}
	if strings.Contains(page, "ZgotmplZ") {
		t.Errorf("ZgotmplZ in page")
	}
}

func TestUsageNoStoreHeader(t *testing.T) {
	// /usage responses embed account identity (email/account_id): every
	// response — success, auth failure, error — must carry no-store.
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("/usage Cache-Control = %q, want no-store", cc)
	}
	// 401 responses too
	resp2, err := http.Get(srv.URL + "/usage")
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp2)
	if cc := resp2.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("/usage 401 Cache-Control = %q, want no-store", cc)
	}
}

func TestUsageMeteredZeroNullPool(t *testing.T) {
	// metered=0 with used_percent>0: no calibration point — est_pool,
	// est_remaining AND est_pool_cost must be null, not a misleading 0.
	srv, _ := setup(t, 200, whamPlusBody, true, nil) // no metered rows
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var top map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&top); err != nil {
		t.Fatal(err)
	}
	var m Meter
	if err := json.Unmarshal(top["meter"], &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Windows) != 2 {
		t.Fatalf("windows = %d, want 2", len(m.Windows))
	}
	for _, w := range m.Windows {
		if w.UsedPercent == nil || *w.UsedPercent <= 0 {
			continue
		}
		if w.MeteredTokens != 0 {
			continue
		}
		if w.EstPoolTokens != nil || w.EstRemainingTokens != nil || w.EstPoolCostMicro != nil {
			t.Errorf("window %s: metered=0 must leave est_* null, got pool=%v rem=%v cost=%v", w.Kind, w.EstPoolTokens, w.EstRemainingTokens, w.EstPoolCostMicro)
		}
	}
}

func TestUsageFallbackModelsListed(t *testing.T) {
	// A metered row for a model missing from the price table must show
	// up in meter.fallback_models (its cost is a fallback estimate).
	base := time.Unix(1789990000, 0)
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(base, "totally-unknown-model", 10, 0, 5, 99, true) //nolint:errcheck
		st.InsertRequest(base, "example-model-3", 10, 0, 5, 99, true)       //nolint:errcheck
	})
	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var top map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&top); err != nil {
		t.Fatal(err)
	}
	var m struct {
		FallbackModels []string `json:"fallback_models"`
	}
	if err := json.Unmarshal(top["meter"], &m); err != nil {
		t.Fatal(err)
	}
	if len(m.FallbackModels) != 1 || m.FallbackModels[0] != "totally-unknown-model" {
		t.Errorf("fallback_models = %v, want [totally-unknown-model]", m.FallbackModels)
	}
}

// The no-jump JS swaps sections by container id and builds fetch URLs
// from the forms (no action) and query-only hrefs; the containers must
// be present so the swap can find them.
func TestIndexNoJumpContainers(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	mustContain(t, page, "no-jump containers",
		`id="detail-card"`, `id="daily-card"`,
		"DOMParser", "history.replaceState")
	if strings.Contains(page, "action=") {
		t.Errorf("forms must omit action (relative submit):\n%s", page)
	}
}

func TestIndexPageIdleWindow(t *testing.T) {
	body := strings.Replace(whamPlusBody, `"limit_window_seconds": 18000, "reset_after_seconds": 18000`, `"limit_window_seconds": 18000, "reset_after_seconds": 18000`, 1)
	_ = body
	srv, _ := setup(t, 200, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":18000,"reset_at":9999999999}}}`, true, nil)
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, want := range []string{"未激活", "暂无请求，将从收到请求后开始计算"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("idle window page missing %q", want)
		}
	}
	if strings.Contains(string(b), "剩余倒计时") {
		t.Errorf("idle window should not show countdown")
	}
}
