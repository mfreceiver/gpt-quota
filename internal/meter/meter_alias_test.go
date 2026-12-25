package meter

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mfreceiver/gpt-quota/internal/prices"
)

// newAliasUpstream records the (rewritten) request body facts and replies
// with a JSON usage body echoing the REAL upstream model.
func newAliasUpstream(t *testing.T, calls *int32) (*httptest.Server, *aliasCapture) {
	t.Helper()
	cap := &aliasCapture{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		body, _ := io.ReadAll(r.Body)
		cap.body = string(body)
		cap.contentLength = r.ContentLength
		cap.enc = r.Header.Get("Content-Encoding")
		var parsed map[string]any
		json.Unmarshal(body, &parsed) //nolint:errcheck
		if m, ok := parsed["model"].(string); ok {
			cap.model = m
		}
		cap.tier, _ = parsed["service_tier"].(string)
		w.Header().Set("Content-Type", "application/json")
		// The response echoes the REAL (rewritten) model — it must NOT
		// be used for billing attribution.
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"model": cap.model,
			"usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 200},
		})
	}))
	t.Cleanup(up.Close)
	return up, cap
}

type aliasCapture struct {
	body          string
	model         string
	tier          string // service_tier seen upstream ("absent" tracked via raw body)
	contentLength int64
	enc           string
}

func (c *aliasCapture) hasTierField() bool {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(c.body), &m) != nil {
		return false
	}
	_, ok := m["service_tier"]
	return ok
}

func TestAliasRewriteChatFast(t *testing.T) {
	var calls int32
	up, cap := newAliasUpstream(t, &calls)
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
		strings.NewReader(`{"model":"example-alias-alpha-fast","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if cap.model != "example-model-5-alpha" {
		t.Errorf("upstream model = %q, want example-model-5-alpha", cap.model)
	}
	if cap.tier != "fast" || !cap.hasTierField() {
		t.Errorf("service_tier not injected: tier=%q body=%s", cap.tier, cap.body)
	}
	if cap.contentLength != int64(len(cap.body)) {
		t.Errorf("Content-Length = %d, want %d (len of forwarded body)", cap.contentLength, len(cap.body))
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	r := rows[0]
	// Attribution MUST use the request-side alias, not the echoed model.
	if r.Model != "example-alias-alpha-fast" {
		t.Errorf("attribution model = %q, want alias example-alias-alpha-fast", r.Model)
	}
	want := prices.CostMicroUSD(seedPrices(t).PriceFor("example-alias-alpha-fast"), 1000, 0, 200)
	if r.CostMicro != want {
		t.Errorf("cost = %d, want %d (fast 2.5x price)", r.CostMicro, want)
	}
	if want <= prices.CostMicroUSD(seedPrices(t).PriceFor("example-model-5-alpha"), 1000, 0, 200) {
		t.Error("fast price must exceed base price")
	}
}

func TestAliasRewriteChatUltrafast(t *testing.T) {
	var calls int32
	up, cap := newAliasUpstream(t, &calls)
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
		strings.NewReader(`{"model":"example-alias-delta-ultrafast","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if cap.model != "example-model-7-delta" {
		t.Errorf("upstream model = %q, want example-model-7-delta", cap.model)
	}
	if cap.tier != "ultrafast" || !cap.hasTierField() {
		t.Errorf("service_tier not injected as ultrafast: tier=%q body=%s", cap.tier, cap.body)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	r := rows[0]
	if r.Model != "example-alias-delta-ultrafast" {
		t.Errorf("attribution model = %q, want alias example-alias-delta-ultrafast", r.Model)
	}
	want := prices.CostMicroUSD(seedPrices(t).PriceFor("example-alias-delta-ultrafast"), 1000, 0, 200)
	if r.CostMicro != want {
		t.Errorf("cost = %d, want %d (ultrafast 8x price)", r.CostMicro, want)
	}
	base := prices.CostMicroUSD(seedPrices(t).PriceFor("example-model-7-delta"), 1000, 0, 200)
	if want != base*8 {
		t.Errorf("ultrafast cost %d must equal 8x base cost %d", want, base*8)
	}
}

func TestAliasRewriteResponsesNonFast(t *testing.T) {
	var calls int32
	up, cap := newAliasUpstream(t, &calls)
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/responses",
		strings.NewReader(`{"model":"example-alias-delta","input":"hi"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if cap.model != "example-model-8-delta" {
		t.Errorf("upstream model = %q, want example-model-8-delta", cap.model)
	}
	if cap.hasTierField() {
		t.Errorf("non-fast alias must not inject service_tier: %s", cap.body)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-alias-delta" {
		t.Errorf("attribution model = %q, want example-alias-delta", rows[0].Model)
	}
	want := prices.CostMicroUSD(seedPrices(t).PriceFor("example-model-8-delta"), 1000, 0, 200)
	if rows[0].CostMicro != want {
		t.Errorf("cost = %d, want %d (zero-delta alias price)", rows[0].CostMicro, want)
	}
}

func TestAliasWithServiceTierRejected(t *testing.T) {
	var calls int32
	up, _ := newAliasUpstream(t, &calls)
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
		strings.NewReader(`{"model":"example-alias-beta-fast","service_tier":"auto","messages":[]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "service_tier") {
		t.Errorf("error body must explain the tier rule: %q", rec.Body.String())
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Errorf("rejected request reached upstream %d times", n)
	}
}

// Hard requirement: real model names — including unknown/future ones —
// keep working as byte-exact passthrough even WITH a service_tier.
func TestUnknownModelWithServiceTierPassthrough(t *testing.T) {
	var calls int32
	up, cap := newAliasUpstream(t, &calls)
	p, _ := newTestProxy(t, up)

	reqBody := `{"model":"example-model-9-preview","service_tier":"priority","messages":[{"role":"user","content":"x"}]}`
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want passthrough 200", rec.Code)
	}
	if cap.body != reqBody {
		t.Errorf("body mutated: %q", cap.body)
	}
	if cap.model != "example-model-9-preview" || cap.tier != "priority" {
		t.Errorf("passthrough model/tier altered: %q/%q", cap.model, cap.tier)
	}
}

func TestKnownRealModelBodyUnchanged(t *testing.T) {
	var calls int32
	up, cap := newAliasUpstream(t, &calls)
	p, _ := newTestProxy(t, up)

	// extra whitespace + field order must survive untouched
	reqBody := "{\n  \"messages\": [],\n  \"model\":   \"example-model-3\"\n}"
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/completions", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if cap.body != reqBody {
		t.Errorf("non-alias body bytes changed:\n got %q\nwant %q", cap.body, reqBody)
	}
	if cap.contentLength != int64(len(reqBody)) {
		t.Errorf("Content-Length = %d, want %d", cap.contentLength, len(reqBody))
	}
}

func TestAliasGzipRequestBodyRejected(t *testing.T) {
	var calls int32
	up, _ := newAliasUpstream(t, &calls)
	p, _ := newTestProxy(t, up)

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"model":"example-alias-alpha-fast","messages":[]}`)) //nolint:errcheck
	zw.Close()                                                             //nolint:errcheck

	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", bytes.NewReader(gz.Bytes()))
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for compressed alias request", rec.Code)
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Errorf("rejected compressed alias reached upstream %d times", n)
	}
}

func TestModelsListAppendsAliases(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"example-model-5-alpha","object":"model","owned_by":"openai"},{"id":"example-model-3","object":"model","owned_by":"openai"}]}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://x/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var top struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("bad json: %v (%s)", err, rec.Body.String())
	}
	if top.Object != "list" {
		t.Errorf("top-level structure changed: object=%q", top.Object)
	}
	ids := map[string]int{}
	for i, m := range top.Data {
		ids[m.ID] = i
	}
	// upstream whitelist entry intact and first
	if i, ok := ids["example-model-5-alpha"]; !ok || i != 0 {
		t.Errorf("upstream entry example-model-5-alpha missing or moved: pos=%d", i)
	}
	// non-whitelisted upstream entry dropped by the common-models filter
	if _, ok := ids["example-model-3"]; ok {
		t.Error("upstream entry example-model-3 must be filtered out")
	}
	// all aliases appended
	for _, e := range loadSeedAliases(t).All() {
		i, ok := ids[e.Alias]
		if !ok {
			t.Errorf("alias %s not in list", e.Alias)
			continue
		}
		if i < 1 {
			t.Errorf("alias %s inserted before upstream entries", e.Alias)
		}
	}
	if len(top.Data) != 1+len(loadSeedAliases(t).All()) {
		t.Errorf("data length = %d, want %d", len(top.Data), 1+len(loadSeedAliases(t).All()))
	}
	// example-alias-alpha alias mirrors its base entry fields
	if m := top.Data[ids["example-alias-alpha"]]; m.Object != "model" || m.OwnedBy != "openai" {
		t.Errorf("example-alias-alpha alias must mirror base entry, got %+v", m)
	}
	// example-model-5-delta is absent upstream → minimal {"id":...} entry
	if m := top.Data[ids["example-alias-delta"]]; m.Object != "" || m.OwnedBy != "" {
		t.Errorf("example-alias-delta alias must be minimal, got %+v", m)
	}
	// The length is finalized before headers are written.
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
		t.Errorf("Content-Length = %q, want %d", got, rec.Body.Len())
	}
	if rec.Body.Len() == 0 {
		t.Error("empty augmented body")
	}
}

// --- P1-1: /v1/models augmentation must not write headers before the
// body is finalized (real HTTP, explicit upstream Content-Length). ---

func TestModelsListRealHTTPExplicitContentLength(t *testing.T) {
	upBody := []byte(`{"object":"list","data":[{"id":"example-model-5-alpha","object":"model","owned_by":"openai"}]}`)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(upBody)))
		w.Write(upBody) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	pxy := httptest.NewServer(p.Handler())
	defer pxy.Close()

	resp, err := http.Get(pxy.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		t.Fatalf("client read error (stale Content-Length?): %v", rerr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var top struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("bad json: %v (%s)", err, body)
	}
	ids := map[string]bool{}
	for _, m := range top.Data {
		ids[m.ID] = true
	}
	if !ids["example-model-5-alpha"] || !ids["example-alias-alpha"] {
		t.Errorf("augmented list missing entries: %v", top.Data)
	}
}

// --- P2-3: upstream entries preserved verbatim (no float64
// round-trip); data:null never treated as an array. ---

func TestModelsListBigIntPreserved(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"example-model-5-alpha","context_window":1234567890123456789},{"id":"example-model-5-delta","created":1700000000123456789}]}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://x/v1/models", nil))
	out := rec.Body.String()
	for _, want := range []string{"1234567890123456789", "1700000000123456789"} {
		if !strings.Contains(out, want) {
			t.Errorf("large integer %s corrupted in output: %s", want, out)
		}
	}
}

func TestModelsListDataNullVerbatim(t *testing.T) {
	raw := `{"object":"list","data":null}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(raw)) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://x/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != raw {
		t.Errorf("data:null body must pass through verbatim, got %q", rec.Body.String())
	}
}

// --- /v1/models robustness: upstream 5xx and compressed upstream
// responses pass through untouched. ---

func TestModelsListUpstream5xxPassthrough(t *testing.T) {
	raw := `{"error":{"message":"upstream exploding"}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(raw)) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://x/v1/models", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 verbatim", rec.Code)
	}
	if rec.Body.String() != raw {
		t.Errorf("5xx body altered: %q", rec.Body.String())
	}
}

func TestModelsListCompressedUpstreamVerbatim(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"object":"list","data":[{"id":"example-model-5-alpha"}]}`)) //nolint:errcheck
	zw.Close()                                                                    //nolint:errcheck
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gz.Bytes()) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://x/v1/models", nil)
	// Explicit Accept-Encoding keeps the reverse proxy Transport from
	// transparently decompressing (its own gzip would be auto-decoded).
	req.Header.Set("Accept-Encoding", "gzip")
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), gz.Bytes()) {
		t.Error("compressed upstream /v1/models body must be returned verbatim")
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Error("Content-Encoding must survive verbatim passthrough")
	}
}

// --- Metering-coverage gaps: /v1/completions alias, responses-protocol
// usage, SSE cut, usage-free 2xx, unsupported response encoding. ---

func TestAliasRewriteCompletionsEndpoint(t *testing.T) {
	var calls int32
	up, cap := newAliasUpstream(t, &calls)
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/completions",
		strings.NewReader(`{"model":"example-alias-alpha","prompt":"hi"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if cap.model != "example-model-5-alpha" {
		t.Errorf("upstream model = %q, want example-model-5-alpha", cap.model)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-alias-alpha" {
		t.Errorf("attribution model = %q, want example-alias-alpha", rows[0].Model)
	}
}

func TestAliasResponsesProtocolUsageStyle(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"model": "example-model-5-delta",
			"usage": map[string]any{
				"input_tokens":  3000,
				"output_tokens": 400,
				"input_tokens_details": map[string]any{
					"cached_tokens": 500,
				},
			},
		})
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/responses",
		strings.NewReader(`{"model":"example-alias-delta","input":"hi"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	r := rows[0]
	if r.Model != "example-alias-delta" {
		t.Errorf("attribution model = %q, want example-alias-delta", r.Model)
	}
	want := prices.CostMicroUSD(seedPrices(t).PriceFor("example-alias-delta"), 3000, 500, 400)
	if r.CostMicro != want {
		t.Errorf("cost = %d, want %d (responses-style usage with cached subset)", r.CostMicro, want)
	}
}

// alias SSE stream cut before the terminal usage frame: zero-cost row,
// still attributed to the alias.
func TestAliasSSEStreamCutZeroCostAttributed(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n") //nolint:errcheck
		fl.Flush()
		// no terminal usage frame: stream just ends
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/responses",
		strings.NewReader(`{"model":"example-alias-beta-fast","input":"hi"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	r := rows[0]
	if r.Model != "example-alias-beta-fast" {
		t.Errorf("cut SSE row attributed to %q, want alias example-alias-beta-fast", r.Model)
	}
	if r.CostMicro != 0 || r.UsageComplete {
		t.Errorf("cut SSE must be zero-cost incomplete, got cost=%d complete=%v", r.CostMicro, r.UsageComplete)
	}
}

// P2-5: alias 2xx without any extractable usage still carries the
// alias attribution (Model != "").
func TestAliasNoUsageRowAttribution(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
		strings.NewReader(`{"model":"example-alias-delta","messages":[]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-alias-delta" {
		t.Errorf("usage-free alias row attributed to %q, want example-alias-delta", rows[0].Model)
	}
}

// P2-5: alias 2xx with an unsupported response encoding (br) records a
// zero-usage row still attributed to the alias.
func TestAliasUnsupportedResponseEncodingAttribution(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		w.Write([]byte{0x1b, 0x2f, 0x00, 0xff}) //nolint:errcheck — opaque br bytes
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions",
		strings.NewReader(`{"model":"example-alias-alpha","messages":[]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte{0x1b, 0x2f}) {
		t.Errorf("br body must pass through verbatim, got %x", rec.Body.Bytes())
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-alias-alpha" {
		t.Errorf("unsupported-encoding alias row attributed to %q, want example-alias-alpha", rows[0].Model)
	}
}

// --- P1-2: bounded request buffering. ---

func withSmallRequestCap(t *testing.T, raw, dec int) {
	t.Helper()
	oldRaw, oldDec := requestRawCap, requestDecodeCap
	requestRawCap, requestDecodeCap = raw, dec
	t.Cleanup(func() { requestRawCap, requestDecodeCap = oldRaw, oldDec })
}

// A NON-alias request over the budget is forwarded byte-identical via
// prefix + remaining stream — never rejected for size.
func TestOverCapNonAliasPassthroughBytesIdentical(t *testing.T) {
	withSmallRequestCap(t, 1024, 4096)
	fill := strings.Repeat("x", 8192)
	reqBody := `{"model":"example-model-3","prompt":"` + fill + `"}`
	var got []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/completions", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (never reject non-alias for size)", rec.Code)
	}
	if string(got) != reqBody {
		t.Errorf("over-cap body corrupted: got %d bytes, want %d", len(got), len(reqBody))
	}
}

// Over-budget requests are always forwarded without interpreting a prefix:
// even a root alias may be superseded by a later duplicate model field.
func TestOverCapRequestsPassThrough(t *testing.T) {
	withSmallRequestCap(t, 64, 4096)
	fill := strings.Repeat("x", 8192)
	cases := map[string]string{
		"root alias":       `{"model":"example-alias-alpha-fast","prompt":"` + fill + `"}`,
		"nested alias":     `{"nested":{"model":"example-alias-beta"},"model":"future-real","prompt":"` + fill + `"}`,
		"duplicate root":   `{"model":"example-alias-beta","prompt":"` + fill + `","model":"future-real"}`,
		"escaped prefix":   `{"text":"escaped \\\"model\\\":\\\"example-alias-beta\\\" ` + fill + `","model":"future-real"}`,
		"truncated prefix": `{"text":"` + fill + `","model":"future-real"}`,
	}
	got := make(chan []byte, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	proxy := httptest.NewServer(p.Handler())
	defer proxy.Close()
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resp, err := http.Post(proxy.URL+"/v1/completions", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body) //nolint:errcheck
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if b := <-got; string(b) != body {
				t.Errorf("body changed: got %d bytes, want %d", len(b), len(body))
			}
		})
	}
}

// --- P2-4: multi-value / multi-token Content-Encoding parsing. ---

// "Content-Encoding: identity" + a second header field "gzip": the old
// Header.Get path saw only "identity" and forwarded the alias
// unrewritten; the token list must catch it → 400.
func TestAliasIdentityGzipDualHeaderRejected(t *testing.T) {
	var calls int32
	up, _ := newAliasUpstream(t, &calls)
	p, _ := newTestProxy(t, up)

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"model":"example-alias-alpha-fast","messages":[]}`)) //nolint:errcheck
	zw.Close()                                                             //nolint:errcheck

	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", bytes.NewReader(gz.Bytes()))
	req.Header.Add("Content-Encoding", "identity")
	req.Header.Add("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for alias behind identity+gzip", rec.Code)
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Errorf("rejected dual-header alias reached upstream %d times", n)
	}
}

// "Content-Encoding: gzip, gzip" with a genuinely double-gzipped body:
// every layer is decodable, the alias is detected → 400.
func TestAliasDoubleGzipRejected(t *testing.T) {
	var calls int32
	up, _ := newAliasUpstream(t, &calls)
	p, _ := newTestProxy(t, up)

	var inner bytes.Buffer
	iw := gzip.NewWriter(&inner)
	iw.Write([]byte(`{"model":"example-alias-delta","input":"hi"}`)) //nolint:errcheck
	iw.Close()                                                       //nolint:errcheck
	var outer bytes.Buffer
	ow := gzip.NewWriter(&outer)
	ow.Write(inner.Bytes()) //nolint:errcheck
	ow.Close()              //nolint:errcheck

	req := httptest.NewRequest("POST", "http://x/v1/responses", bytes.NewReader(outer.Bytes()))
	req.Header.Set("Content-Encoding", "gzip, gzip")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for double-gzip alias", rec.Code)
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Errorf("rejected double-gzip alias reached upstream %d times", n)
	}
}

// A real-model request with ANY encoding (here br) is byte-exact
// passthrough.
func TestRealModelBrPassthrough(t *testing.T) {
	brBody := []byte{0x1b, 0x2f, 0x00, 0xff, 0x01, 0x02}
	var got []byte
	var gotEnc string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		gotEnc = r.Header.Get("Content-Encoding")
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", bytes.NewReader(brBody))
	req.Header.Set("Content-Encoding", "br")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want passthrough 200", rec.Code)
	}
	if !bytes.Equal(got, brBody) {
		t.Errorf("br body altered: %x", got)
	}
	if gotEnc != "br" {
		t.Errorf("Content-Encoding altered: %q", gotEnc)
	}
}

// An alias request behind an encoding we cannot decode at all
// ("gzip, br" — the outer br layer is undecodable) cannot be
// identified as an alias; the hard constraint (never reject a
// non-alias/unknown request) wins and the body passes through
// untouched, unrewritten.
func TestAliasUndecodableEncodingPassthrough(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"model":"example-alias-alpha-fast","messages":[]}`)) //nolint:errcheck
	zw.Close()                                                             //nolint:errcheck
	var got []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", bytes.NewReader(gz.Bytes()))
	req.Header.Set("Content-Encoding", "gzip, br") // lie about the outer layer
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 passthrough", rec.Code)
	}
	if !bytes.Equal(got, gz.Bytes()) {
		t.Error("undecodable-encoding body must pass through byte-identical")
	}
}
