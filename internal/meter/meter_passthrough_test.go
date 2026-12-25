package meter

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

// passthroughFixtures are deliberately non-normalized request bodies:
// odd spacing, duplicate-order keys, unicode and raw newlines. A re-
// marshal (or any TrimSpace-style normalization) would alter them, so
// strict bytes.Equal proves the disabled-alias path forwards the
// original bytes untouched.
var passthroughFixtures = []string{
	`{"model":"example-model-5-alpha",  "messages":[{"role":"user","content":"héllo  wörld"}]}`,
	"{\n\t\"model\" : \"example-model-3\" ,\n\t\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]\n}",
	`{"temperature":0.500000,"model":"example-model-2","max_tokens":12345678901234567890,"messages":[]}`,
	"{\"model\":\"example-model-1-omega\",\"stream\":true,\"messages\":[{\"content\":\"\\u00e9\\t\",\"role\":\"user\"}]}",
}

// upstreamCapture records what the UPSTREAM actually received: exact
// bytes, the framed Content-Length and transfer encoding. Producers
// (the upstream handler goroutine) send a snapshot over a channel and
// the test asserts on the received copy — there is no Go-level
// happens-before between an upstream handler write and the client-side
// read of a shared struct, so a shared variable would be a data race
// under -race even though the HTTP round-trip orders it in practice.
type upstreamCapture struct {
	body     []byte
	clen     int64
	clenHdr  string
	chunked  bool
	model    string
	tier     string
	pathSeen string
}

// captureChan is the race-free conveyor for upstreamCapture snapshots.
type captureChan chan upstreamCapture

func (c captureChan) send(s upstreamCapture) { c <- s }

// recvCap receives one upstreamCapture with a hard timeout, so a
// silent upstream cannot wedge the test forever.
func recvCap(t *testing.T, c captureChan) upstreamCapture {
	t.Helper()
	select {
	case s := <-c:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream capture")
		return upstreamCapture{} // unreachable
	}
}

// recvStr receives one string snapshot with a hard timeout.
func recvStr(t *testing.T, c chan string) string {
	t.Helper()
	select {
	case s := <-c:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream snapshot")
		return ""
	}
}

// timedClient is the default HTTP client for these tests: every
// request has a hard deadline, so a wedged plane fails instead of
// hanging the suite.
func timedClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second}
}

// TestDisabledAliasPostByteFidelity (B1'): with aliasing disabled
// (both the nil table and the normalized-away `{"aliases":[]}`), a
// generation POST reaches the upstream byte-for-byte with the ORIGINAL
// known length framing (Content-Length set, not chunked, no recompute).
func TestDisabledAliasPostByteFidelity(t *testing.T) {
	for _, aliasesDoc := range []string{"", `{"aliases":[]}`} {
		for i, body := range passthroughFixtures {
			label := "nil"
			if aliasesDoc != "" {
				label = "empty-list"
			}
			t.Run(label+"/"+strconv.Itoa(i), func(t *testing.T) {
				caps := make(captureChan, 1)
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					caps.send(upstreamCapture{
						body: b, clen: r.ContentLength,
						clenHdr: r.Header.Get("Content-Length"), chunked: len(r.TransferEncoding) > 0,
					})
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"model":"x","usage":{"prompt_tokens":10,"completion_tokens":1}}`) //nolint:errcheck
				}))
				t.Cleanup(up.Close)
				p, _ := newConfiguredProxy(t, up,
					`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
					aliasesDoc)
				fe := httptest.NewServer(p.Handler())
				t.Cleanup(fe.Close)

				req, err := http.NewRequest(http.MethodPost, fe.URL+"/v1/chat/completions", bytes.NewReader([]byte(body)))
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = int64(len(body))
				resp, err := timedClient().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body) //nolint:errcheck
				resp.Body.Close()

				cap := recvCap(t, caps) // snapshot: race-free, bounded wait
				if !bytes.Equal(cap.body, []byte(body)) {
					t.Errorf("upstream body mutated:\n got %q\nwant %q", cap.body, body)
				}
				if cap.clen != int64(len(body)) || cap.clenHdr != strconv.Itoa(len(body)) {
					t.Errorf("upstream Content-Length = %d (hdr %q), want %d", cap.clen, cap.clenHdr, len(body))
				}
				if cap.chunked {
					t.Error("upstream saw chunked framing for a known-length body")
				}
			})
		}
	}
}

// TestDisabledAliasOverCapChunkedFidelity (B1'): an over-cap body is
// forwarded as prefix + live remainder (the rewrite's passthrough
// branch; requires aliasing ENABLED — the disabled path never buffers).
// The upstream must see the full original bytes with chunked framing
// (ContentLength -1, no Content-Length header).
func TestDisabledAliasOverCapChunkedFidelity(t *testing.T) {
	oldCap := requestRawCap
	requestRawCap = 64
	t.Cleanup(func() { requestRawCap = oldCap })

	chunk := strings.Repeat("a", 32) // two chunks = 64B, third overflows
	body := chunk + chunk + chunk
	caps := make(captureChan, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		caps.send(upstreamCapture{
			body: b, clen: r.ContentLength,
			clenHdr: r.Header.Get("Content-Length"), chunked: len(r.TransferEncoding) > 0,
		})
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"x","usage":{"prompt_tokens":10,"completion_tokens":1}}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, _ := newConfiguredProxy(t, up,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"example-alias-alpha":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		`{"aliases":[{"alias":"example-alias-alpha","model":"example-model-5-alpha","tier":""}]}`)
	fe := httptest.NewServer(p.Handler())
	t.Cleanup(fe.Close)

	req, err := http.NewRequest(http.MethodPost, fe.URL+"/v1/chat/completions", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(body))
	resp, err := timedClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	resp.Body.Close()

	cap := recvCap(t, caps) // snapshot: race-free, bounded wait
	if !bytes.Equal(cap.body, []byte(body)) {
		t.Errorf("upstream body mutated:\n got %q\nwant %q", cap.body, body)
	}
	if cap.clen != -1 || cap.clenHdr != "" {
		t.Errorf("upstream framing = ContentLength %d hdr %q, want -1/absent (chunked)", cap.clen, cap.clenHdr)
	}
	if !cap.chunked {
		t.Error("upstream saw non-chunked framing for an over-cap body")
	}
}

// TestDisabledAliasModelsWhitelistFiltering (B1', reworked): with
// aliasing DISABLED, a /v1/models response is still filtered to the
// common-models whitelist (the "only common models" goal is
// alias-independent): non-whitelisted upstream entries are dropped, no
// alias entries are appended, and the rewritten body carries a correct
// Content-Length. SEMANTIC CHANGE: the old TestDisabledAliasModelsStreamFidelity
// asserted byte-identical streaming for this case; since whitelist
// filtering must parse the full body, /v1/models is now buffered when
// the body is a parseable models list (all other routes — and any
// models response that is compressed, 5xx, data:null or over budget —
// remain byte-identical streaming passthrough).
func TestDisabledAliasModelsWhitelistFiltering(t *testing.T) {
	full := `{"object":"list","data":[{"id":"example-model-5-alpha"},{"id":"example-model-3"},{"id":"dall-e-3-image"}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(full)))
		io.WriteString(w, full) //nolint:errcheck
	}))
	t.Cleanup(up.Close)

	pt := loadSeedPrices(t) // aliasing disabled: nil table
	u, _ := url.Parse(up.URL)
	st, err := store.Open(t.TempDir()+"/m.db", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := &Proxy{Upstream: u, Prices: pt, Store: st}
	t.Cleanup(p.Close)
	fe := httptest.NewServer(p.Handler())
	t.Cleanup(fe.Close)

	resp, err := http.Get(fe.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var top struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("bad json: %v (%s)", err, body)
	}
	if len(top.Data) != 1 || top.Data[0].ID != "example-model-5-alpha" {
		t.Errorf("whitelist filter must keep only common models, got %s", body)
	}
	if strings.Contains(string(body), "example-model-3") || strings.Contains(string(body), "dall-e-3-image") {
		t.Errorf("non-whitelisted models leaked: %s", body)
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("ContentLength = %d, want %d", resp.ContentLength, len(body))
	}
}

// TestUpstreamPathBaseModelsAugmentation (B1 boundary): an upstream
// base URL with a path component still gets /v1/models augmentation
// and identity encoding — the data-plane classification uses the
// ORIGINAL inbound path (exact == /v1/models), so the upstream
// rewriting to /base/v1/models cannot desynchronize the stages.
func TestUpstreamPathBaseModelsAugmentation(t *testing.T) {
	seen := make(chan string, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			if got := r.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("Accept-Encoding = %q, want identity (path-suffix match must still inject it)", got)
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"example-model-5-alpha"}]}`) //nolint:errcheck
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"example-model-5-alpha","usage":{"prompt_tokens":10,"completion_tokens":1}}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, st := newConfiguredProxy(t, up,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"example-alias-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500},"example-model-5-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500}}}`,
		`{"aliases":[{"alias":"example-alias-alpha","model":"example-model-5-alpha","tier":""}]}`)
	// Re-point the proxy at a path-carrying base URL.
	upURL, _ := url.Parse(up.URL + "/base")
	p.Upstream = upURL
	fe := httptest.NewServer(p.Handler())
	t.Cleanup(fe.Close)

	// Client that omits Accept-Encoding (like curl), so the Director's
	// identity injection has an empty header to act on. Go's default
	// Transport transparently adds "gzip" and the proxy copies inbound
	// headers verbatim, which would defeat the probe. A hard request
	// timeout keeps a wedged upstream from hanging the suite.
	noAE := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
	t.Cleanup(noAE.CloseIdleConnections)
	resp, err := noAE.Get(fe.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := recvStr(t, seen); got != "/base/v1/models" {
		t.Fatalf("upstream path = %q, want /base/v1/models", got)
	}
	if !strings.Contains(string(body), `"example-alias-alpha"`) {
		t.Errorf("models list not augmented behind path-carrying base URL: %s", body)
	}

	// Metered POST still works through the base path — and IS metered:
	// classification used the original inbound /v1/chat/completions, so
	// a DB row must appear despite the /base-prefixed upstream path.
	post, err := timedClient().Post(fe.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"example-alias-alpha","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, post.Body) //nolint:errcheck
	post.Body.Close()
	if got := recvStr(t, seen); got != "/base/v1/chat/completions" {
		t.Errorf("upstream POST path = %q, want /base/v1/chat/completions", got)
	}
	waitForRows(t, st, 1)
	rows, err := st.Recent(1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("metered rows behind /base upstream: len=%d err=%v (want 1)", len(rows), err)
	}
	if rows[0].Model != "example-alias-alpha" {
		t.Errorf("attributed model = %q, want alias example-alias-alpha", rows[0].Model)
	}
	if rows[0].PromptTokens != 10 || rows[0].CompletionTokens != 1 || !rows[0].UsageComplete {
		t.Errorf("usage row behind /base upstream = %+v (want 10/1 complete)", rows[0])
	}
}

// TestInboundModelsLookalikeNotAugmented (P2 fix): an inbound path
// that merely ENDS with /v1/models (/v1/foo/v1/models) is NOT a models
// request — with aliasing enabled it must be pure passthrough: no
// identity Accept-Encoding injection, no body buffering/rewriting, no
// augmentation even though the upstream returns 200 + a data array.
func TestInboundModelsLookalikeNotAugmented(t *testing.T) {
	type upstreamSeen struct {
		acceptEnc string
		path      string
	}
	seenCh := make(chan upstreamSeen, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCh <- upstreamSeen{acceptEnc: r.Header.Get("Accept-Encoding"), path: r.URL.Path}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","data":[{"id":"example-model-5-alpha"}]}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, _ := newConfiguredProxy(t, up,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"example-alias-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500},"example-model-5-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500}}}`,
		`{"aliases":[{"alias":"example-alias-alpha","model":"example-model-5-alpha","tier":""}]}`)
	fe := httptest.NewServer(p.Handler())
	t.Cleanup(fe.Close)

	// Client that omits Accept-Encoding, so an identity injection by a
	// suffix-matching Director would be observable upstream. Hard
	// request timeout + bounded channel receive: no unbounded waits.
	noAE := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
	t.Cleanup(noAE.CloseIdleConnections)
	resp, err := noAE.Get(fe.URL + "/v1/foo/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var got upstreamSeen
	select {
	case got = <-seenCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream snapshot")
	}
	if got.path != "/v1/foo/v1/models" {
		t.Fatalf("upstream path = %q, want verbatim /v1/foo/v1/models", got.path)
	}
	// The ReverseProxy's default Transport auto-negotiates gzip when
	// the inbound Accept-Encoding is empty — a suffix-matching Director
	// would instead have overwritten it with "identity". Asserting the
	// injection never happened is enough; the exact negotiated value is
	// Transport business.
	if got.acceptEnc == "identity" {
		t.Errorf("Accept-Encoding overwritten with identity for a non-models route (suffix-match bug): %q", got.acceptEnc)
	}
	if strings.Contains(string(body), `"example-alias-alpha"`) {
		t.Errorf("lookalike path was augmented/buffered: %s", body)
	}
	if want := `{"object":"list","data":[{"id":"example-model-5-alpha"}]}`; string(body) != want {
		t.Errorf("body mutated:\n got %q\nwant %q", body, want)
	}
}
