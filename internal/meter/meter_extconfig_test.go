package meter

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

func writeFixture(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// newConfiguredProxy builds a proxy from explicit JSON documents.
func newConfiguredProxy(t *testing.T, up *httptest.Server, pricesDoc, aliasesDoc string) (*Proxy, *store.Store) {
	t.Helper()
	pt, err := prices.Load(writeFixture(t, "prices.json", pricesDoc))
	if err != nil {
		t.Fatal(err)
	}
	var at *aliases.Table
	if aliasesDoc != "" {
		at, err = aliases.Load(writeFixture(t, "aliases.json", aliasesDoc))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := at.CheckPrices(pt); err != nil {
		t.Fatalf("combo check: %v", err)
	}
	u, _ := url.Parse(up.URL)
	st, err := store.Open(t.TempDir()+"/m.db", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := &Proxy{Upstream: u, Prices: pt, Aliases: at, Store: st}
	t.Cleanup(p.Close)
	return p, st
}

// TestNoAliasTableRouting: with the alias table disabled, alias-looking
// model names pass through verbatim — no rewrite, no tier field, no
// /v1/models augmentation — and metering falls back to the table lookup.
func TestNoAliasTableRouting(t *testing.T) {
	var calls int32
	var upstreamModelsBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"example-model-5-alpha"},{"id":"example-model-3"}]}`) //nolint:errcheck
			return
		}
		b, _ := io.ReadAll(r.Body)
		upstreamModelsBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"example-model-5-alpha","usage":{"prompt_tokens":1000,"completion_tokens":200}}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	pt := loadSeedPrices(t) // aliases deliberately disabled
	u, _ := url.Parse(up.URL)
	st, err := store.Open(t.TempDir()+"/m.db", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := &Proxy{Upstream: u, Prices: pt, Store: st}
	t.Cleanup(p.Close)

	reqBody := `{"model":"example-alias-alpha-fast","messages":[{"role":"user","content":"hi"}],"service_tier":"fast"}`
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamModelsBody != reqBody {
		t.Errorf("request body mutated without alias table:\n got %s\nwant %s", upstreamModelsBody, reqBody)
	}

	// /v1/models is NOT alias-augmented without an alias table, but the
	// common-models whitelist filter still applies: example-model-3 dropped,
	// example-model-5-alpha kept (goal "only common models" is alias-independent).
	rec2 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec2, httptest.NewRequest("GET", "http://x/v1/models", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("models status = %d", rec2.Code)
	}
	var gotModels struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &gotModels); err != nil {
		t.Fatalf("models body not JSON: %s", rec2.Body.String())
	}
	if len(gotModels.Data) != 1 || gotModels.Data[0].ID != "example-model-5-alpha" {
		t.Errorf("models body must be whitelist-filtered without alias table: %s", rec2.Body.String())
	}

	// Metering still happens; with no alias table there is no
	// request-side snapshot, so attribution follows the response-echoed
	// model (here the real upstream model).
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-model-5-alpha" {
		t.Errorf("attribution model = %q", rows[0].Model)
	}
	want := prices.CostMicroUSD(pt.PriceFor("example-model-5-alpha"), 1000, 0, 200)
	if rows[0].CostMicro != want {
		t.Errorf("cost = %d, want %d", rows[0].CostMicro, want)
	}
}

// TestAliasExplicitPriceNoMultiplication: an alias whose table entry is
// deliberately NOT 2.5x of its target proves billing uses the explicit
// table entry, never a suffix-derived multiplier.
func TestAliasExplicitPriceNoMultiplication(t *testing.T) {
	const pricesDoc = `{"fallback_model":"m-fb","models":{` +
		`"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},` +
		`"m-base":{"in_micro":1000,"cached_micro":100,"out_micro":10000},` +
		`"odd-alias":{"in_micro":1234,"cached_micro":100,"out_micro":10000}}}`
	const aliasesDoc = `{"aliases":[{"alias":"odd-alias","model":"m-base","tier":""}]}`

	// 1M prompt tokens so the explicit in-price dominates: 1M ×
	// 1234 µUSD/Mtok = 1234 (a 2.5× base multiplier would give 2500).
	var calls int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		io.ReadAll(r.Body) //nolint:errcheck
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"m-base","usage":{"prompt_tokens":1000000,"completion_tokens":0}}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, st := newConfiguredProxy(t, up, pricesDoc, aliasesDoc)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
		strings.NewReader(`{"model":"odd-alias","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].CostMicro != 1234 { // 1M prompt tokens × 1234 µUSD/Mtok
		t.Errorf("cost = %d, want 1234 (explicit entry, not 2.5x base=2500)", rows[0].CostMicro)
	}
}

// TestTwoProxiesIsolatedMappings: two proxies sharing nothing but the
// process must not cross-pollinate each other's alias mappings.
func TestTwoProxiesIsolatedMappings(t *testing.T) {
	const pricesDoc = `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"m-a":{"in_micro":10,"cached_micro":0,"out_micro":20},"m-b":{"in_micro":11,"cached_micro":0,"out_micro":21},"shared-alias":{"in_micro":10,"cached_micro":0,"out_micro":20}}}`

	run := func(aliasDoc, wantModel string) {
		var calls int32
		up, cap := newAliasUpstream(t, &calls)
		p, st := newConfiguredProxy(t, up, pricesDoc, aliasDoc)
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
			strings.NewReader(`{"model":"shared-alias","messages":[{"role":"user","content":"hi"}]}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if cap.model != wantModel {
			t.Errorf("upstream model = %q, want %s (mapping leak)", cap.model, wantModel)
		}
		waitForRows(t, st, 1)
		rows, _ := st.Recent(1)
		if rows[0].Model != "shared-alias" {
			t.Errorf("attribution = %q", rows[0].Model)
		}
	}
	run(`{"aliases":[{"alias":"shared-alias","model":"m-a","tier":""}]}`, "m-a")
	run(`{"aliases":[{"alias":"shared-alias","model":"m-b","tier":""}]}`, "m-b")
}

// TestAliasDisabledAcceptsTierUnchanged: with no alias table a tiered
// request body is forwarded with identical bytes (no compression
// rewrite), matching the no-alias contract.
func TestAliasDisabledAcceptsTierUnchanged(t *testing.T) {
	var gotBody []byte
	var gotEnc string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = b
		gotEnc = r.Header.Get("Content-Encoding")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"x","usage":{"prompt_tokens":10,"completion_tokens":1}}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, _ := newConfiguredProxy(t, up, `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`, "")
	body := []byte(`{"model":"example-alias-alpha-fast","service_tier":"fast","messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotEnc != "" {
		t.Errorf("Content-Encoding = %q, want none", gotEnc)
	}
	if !bytes.Equal(gotBody, body) {
		t.Errorf("tiered body rewritten without alias table")
	}
}

// TestEmptyAliasListDisablesAliasing (B1): a valid `{"aliases":[]}`
// document must behave exactly like no alias table — POST bodies and
// /v1/models responses pass through byte-for-byte, even when the JSON
// is written in a non-normalized style that a re-marshal would alter.
func TestEmptyAliasListDisablesAliasing(t *testing.T) {
	// deliberately non-normalized JSON: odd spacing, nested key order
	const modelsBody = `{"object":"list" ,  "data":[ {"id":"example-model-5-alpha"} ,{"id":"example-model-3"} ]}`
	var gotPost string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, modelsBody) //nolint:errcheck
			return
		}
		b, _ := io.ReadAll(r.Body)
		gotPost = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"example-model-5-alpha","usage":{"prompt_tokens":10,"completion_tokens":1}}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, st := newConfiguredProxy(t, up,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"example-model-5-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500}}}`,
		`{"aliases":[]}`)

	postBody := `{"model":"example-alias-alpha-fast",  "service_tier":"fast","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", strings.NewReader(postBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotPost != postBody {
		t.Errorf("POST body mutated with empty alias list:\n got %s\nwant %s", gotPost, postBody)
	}

	rec2 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec2, httptest.NewRequest("GET", "http://x/v1/models", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("models status = %d", rec2.Code)
	}
	// Whitelist filter still runs with an empty alias list: example-model-3 is
	// dropped, example-model-5-alpha kept, no aliases appended.
	var gotModels struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &gotModels); err != nil {
		t.Fatalf("models body not JSON: %s", rec2.Body.String())
	}
	if len(gotModels.Data) != 1 || gotModels.Data[0].ID != "example-model-5-alpha" {
		t.Errorf("models body must be whitelist-filtered with empty alias list: %s", rec2.Body.String())
	}
	if got := rec2.Header().Get("Content-Length"); got != strconv.Itoa(rec2.Body.Len()) {
		t.Errorf("Content-Length = %q, want %d (finalized length)", got, rec2.Body.Len())
	}
	waitForRows(t, st, 1) // metering still runs
}

// TestTierPricingFollowsExplicitEntryNotSuffix: aliases WITHOUT the
// -fast/-ultrafast suffix but WITH a tier must bill at their explicit
// table entry — never at a suffix-derived multiplier of the target.
func TestTierPricingFollowsExplicitEntryNotSuffix(t *testing.T) {
	const pricesDoc = `{"fallback_model":"m-fb","models":{` +
		`"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},` +
		`"m-base":{"in_micro":1000,"cached_micro":100,"out_micro":10000},` +
		`"plainquick":{"in_micro":1234,"cached_micro":100,"out_micro":10000},` +
		`"plainswift":{"in_micro":4321,"cached_micro":100,"out_micro":10000}}}`
	const aliasesDoc = `{"aliases":[` +
		`{"alias":"plainquick","model":"m-base","tier":"fast"},` +
		`{"alias":"plainswift","model":"m-base","tier":"ultrafast"}]}`
	for alias, wantCost := range map[string]int64{"plainquick": 1234, "plainswift": 4321} {
		t.Run(alias, func(t *testing.T) {
			var upBody []byte
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"model":"m-base","usage":{"prompt_tokens":1000000,"completion_tokens":0}}`) //nolint:errcheck
			}))
			t.Cleanup(up.Close)
			p, st := newConfiguredProxy(t, up, pricesDoc, aliasesDoc)
			rec := httptest.NewRecorder()
			p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
				strings.NewReader(`{"model":"`+alias+`","messages":[{"role":"user","content":"hi"}]}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			waitForRows(t, st, 1)
			rows, _ := st.Recent(1)
			// 1M prompt tokens: fast 2.5x would be 2500, ultrafast 8x
			// would be 8000 — the explicit entries are neither.
			if rows[0].CostMicro != wantCost {
				t.Errorf("%s cost = %d, want %d (explicit entry; multipliers 2500/8000 must not apply)", alias, rows[0].CostMicro, wantCost)
			}
			// The upstream must receive the rewritten model and the
			// tier injected as root-level service_tier.
			wantTier := "fast"
			if alias == "plainswift" {
				wantTier = "ultrafast"
			}
			var upJSON struct {
				Model        string `json:"model"`
				ServiceTier  string `json:"service_tier"`
				AliasApplied string `json:"alias_applied"`
			}
			if err := json.Unmarshal(upBody, &upJSON); err != nil {
				t.Fatalf("upstream body not JSON: %v: %s", err, upBody)
			}
			if upJSON.Model != "m-base" {
				t.Errorf("upstream model = %q, want %q (body: %s)", upJSON.Model, "m-base", upBody)
			}
			if upJSON.ServiceTier != wantTier {
				t.Errorf("upstream service_tier = %q, want %q (body: %s)", upJSON.ServiceTier, wantTier, upBody)
			}
		})
	}
}
