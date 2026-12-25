// Package meter implements the data-plane pass-through proxy with
// best-effort usage metering. Metering NEVER affects the proxy path:
// any metering failure is only logged.
package meter

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

// Usage is the terminal usage captured from one response.
type Usage struct {
	Model      string `json:"model"`
	Prompt     int64  `json:"prompt_tokens"`
	Cached     int64  `json:"cached_tokens"`
	Completion int64  `json:"completion_tokens"`
}

// ParseSSE extracts the terminal usage from a server-sent-events body.
// Handles the responses protocol (response.completed event carrying
// response.usage) and the chat protocol (data: frames carrying usage).
// Returns nil when no terminal usage was seen.
func ParseSSE(body []byte) *Usage {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), captureCap)
	var last *Usage
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		if u := parseUsageFrame(payload); u != nil {
			last = u
		}
	}
	return last
}

// parseUsageFrame tries to pull usage out of one SSE data payload.
func parseUsageFrame(payload []byte) *Usage {
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(payload, &generic); err != nil {
		return nil
	}
	// responses protocol: {"type":"response.completed","response":{"usage":{...},"model":...}}
	if t, ok := generic["type"]; ok && string(t) == `"response.completed"` {
		if resp, ok := generic["response"]; ok {
			var r struct {
				Usage *usageObj `json:"usage"`
				Model string    `json:"model"`
			}
			if err := json.Unmarshal(resp, &r); err == nil && r.Usage != nil {
				u := r.Usage.toUsage()
				u.Model = r.Model
				return u
			}
		}
		return nil
	}
	// chat protocol: terminal frame carries "usage" alongside choices.
	// "usage":null is NOT a terminal usage: it must neither count as
	// usage_complete nor overwrite an earlier valid usage.
	if uo, ok := generic["usage"]; ok && len(uo) > 2 && !bytes.Equal(bytes.TrimSpace(uo), []byte("null")) {
		var u usageObj
		if err := json.Unmarshal(uo, &u); err == nil {
			var m struct {
				Model string `json:"model"`
			}
			json.Unmarshal(payload, &m) //nolint:errcheck
			out := u.toUsage()
			out.Model = m.Model
			return out
		}
	}
	return nil
}

type usageObj struct {
	InputTokens      int64 `json:"input_tokens"`
	PromptTokens     int64 `json:"prompt_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	// nested variants
	InputDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	PromptDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *usageObj) toUsage() *Usage {
	out := &Usage{
		Prompt:     u.InputTokens + u.PromptTokens,
		Completion: u.OutputTokens + u.CompletionTokens,
	}
	out.Cached = u.CachedTokens
	if out.Cached == 0 && u.InputDetails != nil {
		out.Cached = u.InputDetails.CachedTokens
	}
	if out.Cached == 0 && u.PromptDetails != nil {
		out.Cached = u.PromptDetails.CachedTokens
	}
	return out
}

// ParseBody parses a non-streaming JSON body for usage.
func ParseBody(body []byte) *Usage {
	var top struct {
		Model string    `json:"model"`
		Usage *usageObj `json:"usage"`
	}
	if err := json.Unmarshal(body, &top); err == nil && top.Usage != nil {
		u := top.Usage.toUsage()
		u.Model = top.Model
		return u
	}
	return nil
}

// Proxy is the metering pass-through proxy.
type Proxy struct {
	Upstream *url.URL
	Prices   *prices.Table
	// Aliases is the alias table; nil disables alias rewriting and the
	// /v1/models augmentation entirely (direct names pass through).
	Aliases *aliases.Table
	Store   *store.Store
	Now     func() time.Time

	sinkOnce sync.Once
	sink     *meterSink
}

// now returns the injectable clock (tests) or time.Now. Both the record
// TS and the TTFT/gen timing points share it.
func (p *Proxy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// sinkRef lazily starts the async persistence sink.
func (p *Proxy) sinkRef() *meterSink {
	p.sinkOnce.Do(func() { p.sink = newMeterSink(p.Store) })
	return p.sink
}

// Close drains the async metering sink: no new records are accepted and
// Close returns only after every queued record has been written to the
// store. Call after the data-plane server has finished draining.
func (p *Proxy) Close() {
	p.sinkOnce.Do(func() { p.sink = newMeterSink(p.Store) }) // ensure it exists
	p.sink.close()
}

// Handler returns the proxy handler: only /v1/ paths are proxied.
func (p *Proxy) Handler() http.Handler {
	rp := httputil.NewSingleHostReverseProxy(p.Upstream)
	rp.FlushInterval = -1 // stream chunks unbuffered
	defaultDirector := rp.Director
	rp.Director = func(req *http.Request) {
		defaultDirector(req)
		req.Host = p.Upstream.Host
		// Prevent Transport's implicit gzip negotiation/decompression for
		// models lists when the client omitted Accept-Encoding. Otherwise
		// compressed upstream bytes could be altered before inspection.
		// Classification comes from the ORIGINAL inbound method/path
		// (routeModels), carried through the request context — never from
		// the upstream-rewritten URL, so an inbound /v1/foo/v1/models
		// cannot masquerade as a models request, while an upstream base
		// path (/base → /base/v1/models upstream) still qualifies.
		if routeFrom(req.Context()) == routeModels && req.Header.Get("Accept-Encoding") == "" {
			req.Header.Set("Accept-Encoding", "identity")
		}
	}
	rp.ModifyResponse = func(resp *http.Response) error {
		startedAt := p.now()
		if resp.Body == nil {
			return nil
		}
		// Upgrades have a duplex body and must not be inspected or wrapped.
		if isUpgradeResponse(resp) {
			return nil
		}
		if resp.Request != nil && routeFrom(resp.Request.Context()) == routeModels {
			p.inspectModelsResponse(resp)
			return nil
		}
		// Only generation endpoints are metered. Other /v1/ calls
		// (GET /v1/models, …) carry no usage and must not pollute
		// request/token stats with zero-usage rows. Classification uses
		// the ORIGINAL inbound method/path so an upstream base path
		// (/base → /base/v1/chat/completions upstream) is still metered.
		if resp.Request == nil || routeFrom(resp.Request.Context()) != routeMetered {
			return nil
		}
		ct := resp.Header.Get("Content-Type")
		// Classify Content-Encoding for METERING ONLY: the response
		// headers, bytes, Content-Length and status are never touched.
		// Supported: none/identity, single gzip, single deflate (zlib
		// or raw), single zstd. br / unknown / multi-layer encodings are skipped
		// wholesale with one warning — their compressed bytes are
		// never fed to the usage parser.
		encTokens := contentEncodingTokens(resp.Header)
		var encKind string // "", "gzip", "deflate" or "zstd": decodable
		unsupported := false
		switch {
		case len(encTokens) == 0:
		case len(encTokens) == 1 && encTokens[0] == "identity":
		case len(encTokens) == 1 && encTokens[0] == "gzip":
			encKind = "gzip"
		case len(encTokens) == 1 && encTokens[0] == "deflate":
			encKind = "deflate"
		case len(encTokens) == 1 && encTokens[0] == "zstd":
			encKind = "zstd"
		default:
			unsupported = true
		}
		rb := &recordingBody{
			rc:          resp.Body,
			buf:         &bytes.Buffer{},
			p:           p,
			srcIP:       clientIP(resp.Request),
			startedAt:   startedAt,
			sseCT:       strings.HasPrefix(ct, "text/event-stream"),
			streaming:   strings.HasPrefix(ct, "text/event-stream"),
			isJSON:      strings.Contains(ct, "json"),
			encKind:     encKind,
			unsupported: unsupported,
			enc:         strings.Join(encTokens, ", "),
			status:      resp.StatusCode,
		}
		// Alias requests attribute (and price) by the request-side alias
		// snapshot, NOT the response-echoed model (which is the
		// rewritten upstream model name and cannot serve as billing
		// attribution).
		if snap, ok := snapshotFrom(resp.Request.Context()); ok {
			rb.attribModel = snap.Model
		}
		resp.Body = rb
		return nil
	}
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		log.Printf("meter proxy error: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"error":{"message":"upstream unavailable","type":"proxy_error"}}`)) //nolint:errcheck
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			writeErr(w, http.StatusNotFound, "only /v1/ is proxied")
			return
		}
		// Classify from the ORIGINAL inbound method/path EXACTLY (==),
		// before any upstream-rewriting: the classification travels in
		// the request context to the Director/ModifyResponse stages,
		// which only ever see the rewritten upstream URL.
		kind := classifyRoute(r.Method, r.URL.Path)
		r = r.WithContext(context.WithValue(r.Context(), routeCtxKey{}, kind))
		// Alias rewrite: only metered generation POSTs are inspected;
		// every other request is byte-for-byte passthrough. With no
		// alias table configured there is nothing to rewrite.
		if p.Aliases != nil && kind == routeMetered {
			var err error
			r, err = p.rewriteAliasRequest(r)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		rp.ServeHTTP(w, r)
	})
}

// routeKind values carried in the request context from the inbound
// classifier to the Director / ModifyResponse stages.
const (
	routeModels  = "models"  // GET /v1/models exactly (original inbound path)
	routeMetered = "metered" // POST to a generation endpoint (original inbound path)
)

type routeCtxKey struct{}

// routeFrom extracts the inbound route classification from a request
// context ("" = any other /v1/ request).
func routeFrom(ctx context.Context) string {
	k, _ := ctx.Value(routeCtxKey{}).(string)
	return k
}

// classifyRoute classifies the ORIGINAL inbound request: only an exact
// GET /v1/models is a models request, and only exact POSTs to the
// generation endpoints are metered. Everything else under /v1/ is pure
// passthrough (no identity injection, no augmentation, no metering).
// Exact match is deliberate: a suffix match on the rewritten upstream
// path would misfire for inbound /v1/foo/v1/models behind an aliasing
// proxy, and an exact match on the upstream path would miss an upstream
// base path (/base → /base/v1/chat/completions).
func classifyRoute(method, path string) string {
	if method == http.MethodGet && path == "/v1/models" {
		return routeModels
	}
	if method == http.MethodPost {
		switch path {
		case "/v1/chat/completions", "/v1/completions", "/v1/responses":
			return routeMetered
		}
	}
	return ""
}

// requestSnapshot is stored in the request context when the alias
// rewrite fired: the client-facing alias model and the injected
// service_tier. Metering attributes the request to the ALIAS (never to
// the response-echoed model, which is the rewritten upstream name).
type requestSnapshot struct {
	Model string
	Tier  string
}

type snapshotCtxKey struct{}

// snapshotFrom extracts the alias snapshot from a request context, if
// the alias rewrite fired for that request.
func snapshotFrom(ctx context.Context) (requestSnapshot, bool) {
	s, ok := ctx.Value(snapshotCtxKey{}).(requestSnapshot)
	return s, ok
}

// requestRawCap bounds how many raw request-body bytes may be buffered
// for alias inspection (64 MiB — well above any sane generation
// request). It is a var (not const) only so tests can shrink it; the
// production value never changes at runtime.
var requestRawCap = 64 << 20

// requestDecodeCap bounds the decompressed bytes produced while
// inspecting a gzip/deflate request body (256 MiB). Decoding is for
// INSPECTION only; beyond the cap the request is forwarded untouched
// rather than decompressed further (a gzip bomb must not balloon
// memory). Var for the same test-shrinking reason as requestRawCap.
var requestDecodeCap = 256 << 20

// rewriteAliasRequest implements the alias + fast-tier rewrite for one
// metered request. Rules:
//   - model NOT in the alias table → body byte-identical passthrough
//     (unknown/future real model names must keep working untouched);
//   - alias hit + client already set service_tier → 400 (the tier is
//     determined by the model name; a hidden tier must not slip in);
//   - alias hit + Content-Encoding → 400 (we do not recompress; a
//     compressed alias body cannot be safely rewritten). The model is
//     inspected through every decodable gzip/deflate layer (the
//     Content-Encoding header list is parsed with all values/tokens,
//     not just the first header field);
//   - alias hit → model replaced with the real upstream name and, for
//     tiered aliases, root-level service_tier injected;
//     Content-Length is recomputed.
//   - body over requestRawCap → forward prefix + remaining stream
//     byte-identical without inspecting or rewriting. A later duplicate
//     model key could override any model seen in the prefix.
//
// On success the returned request (possibly the same one with the body
// restored) carries an updated context when the rewrite fired.
func (p *Proxy) rewriteAliasRequest(r *http.Request) (*http.Request, error) {
	// Bounded read: one byte past the cap distinguishes "fits" from
	// "overflows" without unbounded allocation. The overflow byte is
	// kept in the prefix (it is already read off the stream) so
	// passthrough stays byte-identical.
	prefix, err := io.ReadAll(io.LimitReader(r.Body, int64(requestRawCap)+1))
	if err != nil {
		r.Body.Close() //nolint:errcheck
		return nil, errors.New("cannot read request body")
	}
	overCap := len(prefix) > requestRawCap
	// restore re-serves the fully-buffered body (fits in the cap).
	restore := func(req *http.Request) *http.Request {
		req.Body = io.NopCloser(bytes.NewReader(prefix))
		req.ContentLength = int64(len(prefix))
		return req
	}
	// passthrough forwards what we have: the buffered prefix followed
	// by the not-yet-read remainder of the live stream, byte-identical
	// to the original. ContentLength -1 → chunked framing upstream.
	passthrough := func(req *http.Request) *http.Request {
		if !overCap {
			return restore(req)
		}
		req.Body = &prefixBody{Reader: io.MultiReader(bytes.NewReader(prefix), req.Body), closer: req.Body}
		req.ContentLength = -1
		req.Header.Del("Content-Length")
		return req
	}
	// A truncated JSON prefix cannot establish the final root model:
	// a later duplicate key may override it. Never reject on that basis.
	if overCap {
		return passthrough(r), nil
	}
	// Peek at the model through every decodable gzip/deflate layer so a
	// compressed alias request can still be rejected with 400 rather
	// than silently forwarded unmetered/unaliased. The Content-Encoding
	// header is parsed as a multi-value token list (repeated header
	// fields and comma lists both count); an undecodable list (br,
	// mixed with br, corrupt) leaves the model unknown → untouched
	// passthrough. Decoding is for INSPECTION only: the forwarded bytes
	// stay the originals.
	toks := contentEncodingTokens(r.Header)
	// identity is a no-op coding, not a compression layer.
	toks = dropIdentityTokens(toks)
	decoded := prefix
	if len(toks) > 0 {
		dec, ok := decodeCompressedLayers(prefix, toks)
		if !ok {
			// Unknown/unsupported/broken encoding: we cannot determine
			// the model, so passthrough untouched.
			return passthrough(r), nil
		}
		decoded = dec
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(decoded, &top); err != nil {
		return passthrough(r), nil // not a JSON object body: untouched passthrough
	}
	mraw, ok := top["model"]
	if !ok {
		return passthrough(r), nil
	}
	var model string
	if err := json.Unmarshal(mraw, &model); err != nil || model == "" {
		return passthrough(r), nil
	}
	entry, hit := p.Aliases.Lookup(model)
	if !hit {
		// Real (or unknown/future) model name: byte-exact passthrough.
		return passthrough(r), nil
	}
	if len(toks) > 0 {
		return nil, fmt.Errorf("model %q does not support Content-Encoding request bodies; resend uncompressed", model)
	}
	if _, has := top["service_tier"]; has {
		return nil, fmt.Errorf("service_tier must not be set explicitly for model %q: the tier is determined by the model alias", model)
	}
	top["model"], _ = json.Marshal(entry.Model) //nolint:errcheck
	if entry.Tier != "" {
		top["service_tier"], _ = json.Marshal(entry.Tier) //nolint:errcheck
	}
	nb, err := json.Marshal(top)
	if err != nil {
		return restore(r), nil // unreachable: inputs were valid JSON values
	}
	nr := r.WithContext(context.WithValue(r.Context(), snapshotCtxKey{}, requestSnapshot{Model: model, Tier: entry.Tier}))
	nr.Body = io.NopCloser(bytes.NewReader(nb))
	nr.ContentLength = int64(len(nb))
	nr.Header.Del("Content-Length")
	return nr, nil
}

// prefixBody serves a buffered prefix concatenated with the remainder
// of a live stream, closing the original body on Close.
type prefixBody struct {
	io.Reader
	closer io.Closer
}

func (b *prefixBody) Close() error { return b.closer.Close() }

// dropIdentityTokens removes "identity" no-op codings from a
// Content-Encoding token list.
func dropIdentityTokens(toks []string) []string {
	out := toks[:0]
	for _, t := range toks {
		if t != "identity" {
			out = append(out, t)
		}
	}
	return out
}

// decodeCompressedLayers decodes raw through the gzip/deflate coding
// layers named in toks (Content-Encoding tokens, outermost LAST in the
// wire order → decoded first). Every layer must be gzip or deflate and
// every layer must decode within requestDecodeCap; anything else
// returns ok=false. Bounded: the decoded output never exceeds
// requestDecodeCap bytes (a decompression bomb fails instead of
// allocating).
func decodeCompressedLayers(raw []byte, toks []string) ([]byte, bool) {
	dec := raw
	// Iterate from the last token (outermost layer) inward.
	for i := len(toks) - 1; i >= 0; i-- {
		var zr io.ReadCloser
		var err error
		switch toks[i] {
		case "gzip":
			zr, err = gzip.NewReader(bytes.NewReader(dec))
		case "deflate":
			zr, err = zlib.NewReader(bytes.NewReader(dec))
			if err == zlib.ErrHeader {
				zr, err = flate.NewReader(bytes.NewReader(dec)), nil
			}
		default:
			return nil, false
		}
		if err != nil {
			return nil, false
		}
		// One byte past the cap detects overflow without unbounded
		// allocation.
		out, rerr := io.ReadAll(io.LimitReader(zr, int64(requestDecodeCap)+1))
		zr.Close() //nolint:errcheck
		if rerr != nil || len(out) > requestDecodeCap {
			return nil, false
		}
		dec = out
	}
	return dec, true
}

// modelsResponseCap bounds the body buffered for models-list augmentation.
// Tests may shrink it; production does not change it at runtime.
var modelsResponseCap = 8 << 20

// inspectModelsResponse runs before the proxy writes response headers. Only
// successful identity-encoded responses within the budget are filtered to
// the common-models whitelist (and augmented with alias entries when the
// alias table is enabled). Everything else is streamed through with its
// original headers and bytes. Filtering applies even when aliasing is
// disabled — the goal ("show only common models") is independent of the
// alias table.
func (p *Proxy) inspectModelsResponse(resp *http.Response) {
	if resp.StatusCode != http.StatusOK || strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") || len(dropIdentityTokens(contentEncodingTokens(resp.Header))) != 0 {
		return
	}
	if resp.ContentLength > int64(modelsResponseCap) {
		return
	}
	original := resp.Body
	prefix, err := io.ReadAll(io.LimitReader(original, int64(modelsResponseCap)+1))
	if err != nil {
		// Replay bytes already read, then preserve the upstream read error.
		resp.Body = &prefixBody{Reader: io.MultiReader(bytes.NewReader(prefix), &responseReadError{err}), closer: original}
		return
	}
	if len(prefix) > modelsResponseCap {
		resp.Body = &prefixBody{Reader: io.MultiReader(bytes.NewReader(prefix), original), closer: original}
		return
	}
	out := prefix
	if augmented, ok := p.appendAliasModels(prefix); ok {
		out = augmented
		resp.ContentLength = int64(len(out))
		resp.Header.Set("Content-Length", fmt.Sprint(len(out)))
	}
	resp.Body = &prefixBody{Reader: bytes.NewReader(out), closer: original}
}

type responseReadError struct{ err error }

func (r *responseReadError) Read([]byte) (int, error) { return 0, r.err }

// appendAliasModels filters a /v1/models JSON body down to the common
// bare models (aliases.CommonBareModels, exact id match) and then
// appends the alias entries (when the alias table is enabled). Each
// alias mirrors its real model's entry with only the id swapped —
// upstream entries are preserved VERBATIM as json.RawMessage (large
// integers, exotic fields and field order never round-trip through
// float64/any). When the upstream list lacks the real model, a minimal
// {"id": alias} object is appended. Returns ok=false when the body is
// not a models list (unparseable, compressed, "data" missing, null or
// not a JSON array): the caller must then return the upstream bytes
// unchanged. Filtering never fabricates whitelist entries the upstream
// did not return; an empty filtered array is a valid result.
func (p *Proxy) appendAliasModels(body []byte) ([]byte, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, false
	}
	dataRaw, ok := top["data"]
	if !ok {
		return nil, false
	}
	trimmed := bytes.TrimSpace(dataRaw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		// "data":null / non-array: not a models list — do not augment.
		return nil, false
	}
	var data []json.RawMessage
	if err := json.Unmarshal(trimmed, &data); err != nil {
		return nil, false
	}
	byID := make(map[string]json.RawMessage, len(data))
	kept := data[:0]
	for _, m := range data {
		var obj map[string]json.RawMessage
		if json.Unmarshal(m, &obj) != nil {
			continue
		}
		idRaw, ok := obj["id"]
		if !ok {
			continue
		}
		var id string
		if json.Unmarshal(idRaw, &id) != nil {
			continue
		}
		if !aliases.IsCommonModel(id) {
			continue
		}
		byID[id] = m
		kept = append(kept, m)
	}
	data = kept
	for _, e := range p.Aliases.All() {
		aliasID, _ := json.Marshal(e.Alias) //nolint:errcheck
		if base, ok := byID[e.Model]; ok {
			var obj map[string]json.RawMessage
			if json.Unmarshal(base, &obj) != nil {
				// base entry is not a JSON object: minimal entry instead
				data = append(data, mustMarshalMap(map[string]json.RawMessage{"id": aliasID}))
				continue
			}
			obj["id"] = aliasID
			if nb, err := json.Marshal(obj); err == nil {
				data = append(data, nb)
			}
		} else {
			data = append(data, mustMarshalMap(map[string]json.RawMessage{"id": aliasID}))
		}
	}
	top["data"], _ = json.Marshal(data) //nolint:errcheck
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false
	}
	return out, true
}

// mustMarshalMap marshals a RawMessage map; JSON object keys are
// strings and values pre-encoded, so failure is unreachable. Returns
// "{}" as a defensive fallback.
func mustMarshalMap(m map[string]json.RawMessage) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// isMeteredPath reports whether the request targets a generation endpoint
// whose response can carry usage (and is therefore worth metering). It
// classifies the request it is given by its CURRENT URL — callers that
// need the original inbound classification (upstream base paths rewrite
// the URL) must use classifyRoute + routeFrom instead.
func isMeteredPath(req *http.Request) bool {
	if req == nil || req.Method != http.MethodPost {
		return false
	}
	switch req.URL.Path {
	case "/v1/chat/completions", "/v1/completions", "/v1/responses":
		return true
	}
	return false
}

// clientIP extracts the originating client address. Priority: X-Real-IP
// (set by the trusted reverse-proxy edge to the peer it saw; only
// trustworthy while that edge overwrites any inbound X-Real-IP), then the
// first X-Forwarded-For entry (original client behind a longer proxy
// chain), then the TCP remote address.
func clientIP(req *http.Request) string {
	if req == nil {
		return ""
	}
	if rip := strings.TrimSpace(req.Header.Get("X-Real-IP")); rip != "" {
		return rip
	}
	if xff := req.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if req.RemoteAddr != "" {
		if host, _, err := net.SplitHostPort(req.RemoteAddr); err == nil {
			return host
		}
		return req.RemoteAddr
	}
	return ""
}

// isUpgradeResponse reports whether resp is an upgrade response whose
// body is a hijacked connection (101 Switching Protocols or any response
// carrying an Upgrade header).
func isUpgradeResponse(resp *http.Response) bool {
	if resp.StatusCode >= 100 && resp.StatusCode < 200 {
		return true
	}
	if resp.Header.Get("Upgrade") != "" {
		return true
	}
	for _, v := range resp.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg}) //nolint:errcheck
}

// captureCap bounds how much response body we keep for usage parsing.
// Terminal usage frames arrive at the END of a stream, so 64 MiB leaves
// room for very large responses; beyond the cap capture is abandoned
// (the body keeps passing through untouched, logged once) rather than
// growing memory without bound.
const captureCap = 64 << 20

// captureWarn is the one-line warning emitted when a response body
// exceeds captureCap and usage capture is abandoned.
const captureWarn = "meter: response body exceeds %d-byte capture cap; usage capture abandoned, passthrough unaffected"

// decodedCap bounds the DECOMPRESSED body produced from a captured
// gzip/deflate/zstd response (64 MiB, independent of captureCap: one bounds
// compressed bytes kept in memory, the other bounds the decoded buffer
// built in finish — a highly compressible stream must not balloon it).
const decodedCap = 64 << 20

// contentEncodingTokens normalizes the Content-Encoding header into a
// lowercase token list: every header value (Header.Values handles
// repeated headers) is split on commas and trimmed; empty tokens are
// dropped. ["gzip"], ["identity"] or ["zstd"] are the single-layer cases.
func contentEncodingTokens(h http.Header) []string {
	var toks []string
	for _, v := range h.Values("Content-Encoding") {
		for _, t := range strings.Split(v, ",") {
			t = strings.ToLower(strings.TrimSpace(t))
			if t != "" {
				toks = append(toks, t)
			}
		}
	}
	return toks
}

// zstdMaxWindow caps the window a zstd frame may DECLARE. It is the
// production decodedCap (64 MiB), NOT the decodedCap parameter: the
// parameter is shrunk by tests to a few bytes while real frames still
// declare a >=1 KiB window. A frame declaring more is refused
// (ErrWindowSizeExceeded / ErrDecoderSizeExceeded → hard failure,
// nothing billed).
//
// What this bounds is the declared window, not what is allocated.
// Memory facts for the trusted-upstream trade-off (klauspost/compress
// v1.20.5, sync decoder):
//   - the declared window is NOT bounded by the content: a legal
//     non-single-segment frame that outputs a few bytes may declare
//     64 MiB (the tests do exactly that), and a tighter cap would
//     also reject smaller legitimate replies from a peer that
//     negotiates large windows — hence the generous value;
//   - history is not allocated at header parse: after the frame
//     header has been read the decoder reads the first block and only
//     then allocates its history ring, sized
//     window + 2*(min(window, 128 KiB) + over-allocation), i.e. up to
//     about 64 MiB + 256 KiB for the largest allowed window;
//   - the decoded output is appended by the read loop below; while it
//     grows, its backing array can exceed decodedCap by the growth
//     slack of the last append and briefly coexist with the previous
//     array (GC-dependent).
//
// So the per-request items are: history ring (≤ ~64.3 MiB, declared
// window), decoded output (decodedCap +1 byte plus append slack, and
// transiently twice during growth), compressed input (already
// captured, captureCap). This is accepted because the upstream is a
// trusted peer.
const zstdMaxWindow = uint64(decodedCap)

// zstd work limits. The decoder is driven synchronously inside
// recordingBody.Close, and a stream can carry an enormous number of
// empty (9 bytes on the wire: 28 B5 2F FD 20 00 01 00 00, 5 reads) or
// skippable frames (8 bytes, 3 reads) that produce no output and never
// trip decodedCap. The library performs a bounded number of reads on
// the captured bytes per frame/block it consumes (a one-block frame
// costs ≤9 reads, a block 2–3), so the underlying read count is a
// direct measure of compressed-side work. Two independent limits:
//
//   - a total budget zstdBaseReads + zstdReadsPerDec per decoded byte.
//     A real stream spends ≤ ~4 reads per decoded byte (tiny flushed
//     blocks; a 7-byte event yields 28 reads of credit) plus a constant
//     per frame;
//   - a consecutive zero-output limit zstdMaxIdleReads that inherits
//     NO credit from earlier output: every Read of the decoder either
//     returns bytes (counter reset) or consumes at least one frame or
//     block header, so a stretch of zero-output reads means frames
//     with no content. 256 is ~28× the reads of a one-block frame
//     (≤9) and ~50 consecutive empty raw frames / ~85 empty skippable
//     frames; encoders never emit runs of empty blocks or skippable
//     frames, while a flood is stopped after at most that many reads.
//
// These bounds bound work, not wall-clock: no general latency
// guarantee is claimed. Known library behaviour (v1.20.5
// framedec.go): every skippable frame is reported with an unconditional
// println to stdout, which the application logger does not capture and
// which is itself part of the flood cost the limits cut short.
const (
	zstdBaseReads    = 1 << 16 // ≈13k 9-byte empty frames; a few ms of decode
	zstdReadsPerDec  = 4       // per decoded byte, once output flows
	zstdMaxIdleReads = 256     // consecutive zero-output reads, no inherited credit
)

var errZstdWorkBudget = errors.New("compressed stream exceeds decode work budget (too many frames/blocks per decoded byte)")
var errZstdIdleReads = errors.New("compressed stream has too many consecutive zero-output reads (empty or skippable frame flood)")

// zstdTracker sits between the zstd decoder and the captured bytes.
// It does not alter the data; it counts the underlying reads (work
// budget) and records whether the input ever ended under the decoder.
// io.ErrUnexpectedEOF is what the library returns both for a genuinely
// truncated input and for a malformed block whose entropy decoder
// overran bytes it already had; only the former makes the decoder ask
// for bytes that are not there.
type zstdTracker struct {
	r      *bytes.Reader
	reads  int64
	idle   int // reads since the decoder last returned output
	budget func() int64
	short  bool   // some Read returned fewer bytes than requested
	halted string // work-limit reason once a limit fired (sticky)
}

func newZstdTracker(raw []byte, budget func() int64) *zstdTracker {
	return &zstdTracker{r: bytes.NewReader(raw), budget: budget}
}

// Read serves the captured bytes and enforces the work limits. A limit
// fires at most once (halted is sticky) and the error is returned with
// zero bytes. The library may wrap or replace the error on its way out
// (bytebuf.skipN turns any reader error into io.ErrUnexpectedEOF), so
// the decode loop trusts halted, not the error value.
func (t *zstdTracker) Read(p []byte) (int, error) {
	if t.halted != "" {
		return 0, errZstdWorkBudget
	}
	if t.reads >= t.budget() {
		t.halted = errZstdWorkBudget.Error()
		return 0, errZstdWorkBudget
	}
	if t.idle >= zstdMaxIdleReads {
		t.halted = errZstdIdleReads.Error()
		return 0, errZstdIdleReads
	}
	t.reads++
	t.idle++
	n, err := t.r.Read(p)
	if n < len(p) {
		t.short = true
	}
	return n, err
}

// zstdFrameEnd walks the frame structure of raw (RFC 8878 frame and
// block headers only, nothing is decoded or allocated) and returns the
// offset just past the last COMPLETE frame. The bool is false when the
// bytes starting at that offset are neither a legal frame magic prefix
// nor empty, i.e. trailing garbage. The walk stops at the first header
// it cannot parse (truncated or reserved bits) and reports what was
// complete so far; the decoder owns every other error.
func zstdFrameEnd(raw []byte) (int, bool) {
	off := 0
	for off < len(raw) {
		start := off
		if !zstdMagicPrefix(raw[off:min(off+4, len(raw))]) {
			return off, false // garbage at a frame boundary (or stream start)
		}
		if off+4 > len(raw) {
			return off, true // cut inside the next magic: truncation
		}
		if raw[off] != 0x28 { // skippable frame: magic + 4-byte size
			if off+8 > len(raw) {
				return off, true
			}
			size := uint64(raw[off+4]) | uint64(raw[off+5])<<8 | uint64(raw[off+6])<<16 | uint64(raw[off+7])<<24
			// Compare in uint64 against the remaining bytes BEFORE adding:
			// off+8+size would wrap on 32-bit platforms for a size near
			// 1<<32 (the walk must never panic; a panic here would be eaten
			// by the recover above and lose the decoded prefix).
			if size > uint64(len(raw)-off-8) {
				return off, true // skippable frame cut short
			}
			off += 8 + int(size)
			continue
		}
		off += 4
		if off >= len(raw) {
			return off - 4, true
		}
		fhd := raw[off]
		if fhd&0x08 != 0 {
			return off - 4, true // reserved bit: let the decoder report it
		}
		off++
		single := fhd&0x20 != 0
		if !single {
			off++ // window descriptor
		}
		switch fhd & 3 {
		case 1:
			off += 1
		case 2:
			off += 2
		case 3:
			off += 4
		}
		fcs := fhd >> 6
		switch {
		case fcs == 0 && single:
			off += 1
		case fcs == 1:
			off += 2
		case fcs == 2:
			off += 4
		case fcs == 3:
			off += 8
		}
		for {
			if off+3 > len(raw) {
				return start, true
			}
			h := int(raw[off]) | int(raw[off+1])<<8 | int(raw[off+2])<<16
			last := h&1 == 1
			typ := (h >> 1) & 3
			size := h >> 3
			if typ == 3 {
				return start, true
			}
			off += 3
			if typ == 1 {
				off++
			} else {
				off += size
			}
			if off > len(raw) {
				return start, true
			}
			if last {
				break
			}
		}
		if fhd&4 != 0 {
			off += 4
		}
		if off > len(raw) {
			return start, true
		}
	}
	return off, true
}

// zstdMagicPrefix reports whether b is a prefix of a legal zstd frame
// magic number: a Zstandard frame (28 B5 2F FD) or a skippable frame
// (50–5F 2A 4D 18). The family is chosen by byte 0 and the WHOLE
// prefix must belong to it: a mixed tail such as 28 2A or 50 B5 2F is
// not the start of any frame.
func zstdMagicPrefix(b []byte) bool {
	if len(b) == 0 || len(b) > 4 {
		return false
	}
	var want [4]byte
	if b[0] == 0x28 {
		want = [4]byte{0x28, 0xb5, 0x2f, 0xfd}
	} else if b[0]&0xf0 == 0x50 {
		want = [4]byte{b[0], 0x2a, 0x4d, 0x18}
	} else {
		return false
	}
	return bytes.Equal(b, want[:len(b)])
}

// newZstdReader opens a single zstd decode stream over r for usage
// parsing. Frames declaring a window above zstdMaxWindow are rejected
// (see the memory note on zstdMaxWindow). Concurrency 1 disables the
// library's async block pipeline: this runs once per request in
// finish(), so there is nothing to overlap and errors are delivered
// synchronously with the bytes they belong to. WithDecodeBuffersBelow(0)
// turns off the library's DecodeAll shortcut for io.ByteReader inputs;
// r is a plain reader today, this keeps the one-pass, read-counted
// path even if that changes.
func newZstdReader(r io.Reader) (io.ReadCloser, error) {
	zr, err := zstd.NewReader(r,
		zstd.WithDecoderMaxWindow(zstdMaxWindow),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecodeBuffersBelow(0))
	if err != nil {
		return nil, err
	}
	return zr.IOReadCloser(), nil
}

// zstdTruncationVerdict classifies an io.ErrUnexpectedEOF returned by
// the zstd decoder. It returns "" for a genuine truncation (the decoded
// prefix is retained, incomplete) or the hard-failure reason:
//   - the input never ended under the decoder (no short read): the
//     error comes from inside a block the decoder had fully read, i.e.
//     a malformed block, not a cut stream;
//   - the capture ends with bytes that are not the start of a frame
//     (garbage tail after a complete frame, or garbage at the start).
//
// Anything the frame walk cannot judge (cut inside a frame) is a
// truncation.
func zstdTruncationVerdict(tr *zstdTracker, raw []byte, rerr error) string {
	if tr.halted != "" {
		// A work limit fired and the library re-labelled the error.
		return tr.halted
	}
	if !tr.short {
		return "malformed zstd block: " + rerr.Error()
	}
	if end, ok := zstdFrameEnd(raw); !ok {
		return fmt.Sprintf("trailing bytes at offset %d are not a zstd frame: %v", end, rerr)
	}
	return ""
}

// decodeCapturedBody decompresses the captured raw response bytes for
// usage parsing. It is called once in finish(), never on the Read path.
// Returns:
//   - decoded == nil: hard failure (bad header, CRC/checksum error,
//     garbage) — the caller must NOT bill anything, not even a prefix;
//   - decoded != nil, decodeComplete == true: full verified stream
//     (gzip multistream members are concatenated; a true, checksummed
//     EOF was reached; zstd frames are concatenated the same way);
//   - decoded != nil, decodeComplete == false, reason != "": a usable
//     prefix is retained — the stream was truncated (unexpected EOF) or
//     exceeded decodedCap (exactly decodedCap bytes returned).
//
// deflate first tries zlib framing and falls back to raw deflate only
// when the zlib header itself is invalid (zlib.ErrHeader); any other
// zlib error is reported as-is. gzip ISIZE is never used to
// pre-allocate. gzip and deflate are read through
// io.ReadAll(io.LimitReader(zr, decodedCap+1)) exactly as before zstd
// support: once decodedCap+1 bytes are out the stream is not read
// further, so a bad trailer behind an over-cap body is never seen (the
// over-cap prefix wins). zstd goes through decodeZstdStream, which
// bounds every read by the remaining cap+1 as well.
// decodedCap is a parameter so tests can inject a small cap instead of
// allocating 64 MiB.
func decodeCapturedBody(raw []byte, enc string, decodedCap int) (decoded []byte, decodeComplete bool, reason string) {
	switch enc {
	case "zstd":
		return decodeZstdStream(raw, decodedCap, zstdBaseReads)
	case "gzip", "deflate":
	default:
		return nil, false, "unsupported encoding " + enc
	}
	var zr io.ReadCloser
	var err error
	switch enc {
	case "gzip":
		zr, err = gzip.NewReader(bytes.NewReader(raw))
	case "deflate":
		zr, err = zlib.NewReader(bytes.NewReader(raw))
		if err == zlib.ErrHeader {
			// Not zlib-framed: try raw deflate. Other zlib errors
			// (corrupt stream after a valid header) must NOT fall
			// back.
			zr = flate.NewReader(bytes.NewReader(raw))
			err = nil
		}
	}
	if err == io.ErrUnexpectedEOF {
		// Header cut short mid-flight: nothing decodable, but it is a
		// truncation, not corruption — an empty prefix is retained.
		return []byte{}, false, "truncated stream header"
	}
	if err != nil {
		return nil, false, err.Error()
	}
	defer zr.Close() //nolint:errcheck
	// Bounded read: one extra byte detects over-cap without unbounded
	// allocation.
	dec, rerr := io.ReadAll(io.LimitReader(zr, int64(decodedCap)+1))
	// Unified clamp: EVERY non-hard-failure return path guarantees
	// len(decoded) <= decodedCap. The bounded read yields at most
	// cap+1 bytes, and a stream truncated mid-flight can still surface
	// the cap+1-th byte together with ErrUnexpectedEOF — that byte must
	// never reach the usage parser.
	overCap := len(dec) > decodedCap
	if overCap {
		dec = dec[:decodedCap]
	}
	switch {
	case rerr == nil:
		if overCap {
			// cap+1 bytes read without EOF: the decoded body exceeds
			// the cap. (Exactly cap bytes followed by a clean EOF is
			// NOT over-cap — the stream genuinely ended at cap.)
			return dec, false, "decoded body exceeds decoded cap"
		}
		return dec, true, ""
	case rerr == io.ErrUnexpectedEOF || rerr == io.EOF:
		// Truncated mid-stream (missing trailer, connection cut): the
		// decoded prefix is retained and parseable, but not complete.
		return dec, false, "truncated compressed stream"
	default:
		// ErrChecksum and friends: corruption — hard failure.
		return nil, false, rerr.Error()
	}
}

// decodeZstdStream decodes a single-layer zstd capture for usage
// parsing; see decodeCapturedBody for the return contract and
// zstdMaxWindow / the work-limit constants for the memory and work
// bounds. baseReads is zstdBaseReads in production and is a parameter
// so tests can exercise the work budget without 64 KiB of frames.
//
// zstd error mapping (klauspost/compress v1.20.5, concurrency 1 so
// every error surfaces from Read together with the bytes decoded so
// far; zstdTracker records the underlying reads, zstdFrameEnd walks
// the frame structure of the capture):
//
//	io.ErrUnexpectedEOF AND the input really ended under the decoder
//	                             (tracker saw a short read):
//	                               • inside a frame, or at a frame
//	                                 boundary where the remaining
//	                                 bytes are a prefix of ONE legal
//	                                 magic (28 B5 2F FD, or
//	                                 5x 2A 4D 18 with the family
//	                                 fixed by byte 0) → truncation,
//	                                 prefix kept, incomplete. A cut
//	                                 inside the first block yields an
//	                                 empty (non-nil) prefix
//	                                 ("truncated stream header" when
//	                                 nothing but the magic was
//	                                 captured).
//	                               • at a frame boundary where the
//	                                 remaining bytes are NOT a magic
//	                                 prefix (garbage tail "xyz", mixed
//	                                 tails 28 2A / 50 B5 2F) → hard
//	                                 failure.
//	io.ErrUnexpectedEOF WITHOUT a short read   entropy decoder overran
//	                             a block it had fully read = malformed
//	                             → hard failure.
//	work limits (tracker.halted) total read budget or consecutive
//	                             zero-output reads exceeded → hard
//	                             failure, reason reported even when the
//	                             library re-labelled the error.
//	io.EOF                       clean end of stream.
//	EMPTY capture                hard failure ("EOF"), like gzip.
//	zstd.ErrMagicMismatch        corruption (bad magic at the start, or
//	                             non-frame garbage after a complete
//	                             frame) → hard failure, like gzip
//	zstd.ErrCRCMismatch          a frame's checksum failed. The frame
//	                             CRC is verified when present and
//	                             when the frame's last block was
//	                             reached before the cap (an over-cap
//	                             stream stops reading at cap+1 and
//	                             never sees later frames) → hard
//	                             failure, like gzip CRC. The library
//	                             verifies the CRC before handing the
//	                             last block over, so a CRC-failed
//	                             block contributes no output at all;
//	                             earlier blocks of the stream that
//	                             already crossed the cap keep the
//	                             over-cap prefix (gzip: bad trailer
//	                             behind an over-cap body is never
//	                             read either)
//	ErrDecoderSizeExceeded /
//	ErrWindowSizeExceeded /
//	ErrWindowSizeTooSmall /
//	ErrFrameSizeExceeded /
//	ErrFrameSizeMismatch /
//	ErrUnknownDictionary,
//	"reserved bit set…", block
//	errors (reserved type, size
//	too big, too small, …)      malformed frame → hard failure
//
// Residual ambiguity (deliberate, mirrors gzip): a cut inside a
// block's payload and a corrupt block-size field both end with the
// decoder asking for bytes the input does not have; both keep the
// decoded prefix with usage_complete=false. No bytes are billed that
// were not produced by a validly framed block, and nothing is ever
// marked complete.
func decodeZstdStream(raw []byte, decodedCap int, baseReads int64) (decoded []byte, decodeComplete bool, reason string) {
	if len(raw) == 0 {
		// An empty zstd input is a legal (empty) stream for the
		// library; gzip treats an empty body as a hard failure and
		// metering must behave the same for every encoding.
		return nil, false, "EOF"
	}
	var dec []byte
	tr := newZstdTracker(raw, func() int64 {
		return baseReads + zstdReadsPerDec*int64(len(dec))
	})
	zr, err := newZstdReader(tr)
	if err != nil {
		return nil, false, err.Error()
	}
	defer zr.Close() //nolint:errcheck
	var rerr error
	buf := make([]byte, 32<<10)
	for {
		remaining := decodedCap + 1 - len(dec)
		if remaining <= 0 {
			break // cap+1 bytes out: over-cap, do not consume further
		}
		if remaining < len(buf) {
			buf = buf[:remaining] // never read past the remaining cap+1
		}
		n, err := zr.Read(buf)
		dec = append(dec, buf[:n]...)
		if n > 0 {
			tr.idle = 0 // output flowed: fresh zero-output window
		}
		if tr.halted != "" {
			// Work limit: nothing is billed, whatever error text the
			// library produced (it may have been swallowed as EOF).
			return nil, false, tr.halted
		}
		if err == io.EOF {
			break // clean end of stream (io.ReadAll semantics)
		}
		if err != nil {
			rerr = err
			break
		}
		if len(dec) > decodedCap {
			break
		}
	}
	// Unified clamp: EVERY non-hard-failure return path guarantees
	// len(decoded) <= decodedCap. The bounded read yields at most
	// cap+1 bytes, and a stream truncated mid-flight can still surface
	// the cap+1-th byte together with ErrUnexpectedEOF — that byte must
	// never reach the usage parser.
	overCap := len(dec) > decodedCap
	if overCap {
		dec = dec[:decodedCap]
	}
	if dec == nil {
		dec = []byte{} // nothing decoded yet: non-nil
	}
	if overCap {
		// cap+1 bytes out: the decoded body exceeds the cap. (Exactly
		// cap bytes followed by a clean EOF is NOT over-cap — the
		// stream genuinely ended at cap.) An error surfacing in the
		// same Read as the cap-crossing output (a cut right behind the
		// cap+1-th byte) is ranked below the over-cap prefix exactly as
		// gzip/deflate do, since they stop at cap+1 and never see
		// their trailer. Work limits returned earlier.
		return dec, false, "decoded body exceeds decoded cap"
	}
	switch {
	case rerr == nil:
		return dec, true, ""
	case errors.Is(rerr, io.ErrUnexpectedEOF):
		if msg := zstdTruncationVerdict(tr, raw, rerr); msg != "" {
			return nil, false, msg
		}
		if len(dec) == 0 && len(raw) <= 4 {
			// Only the 4-byte magic (or less) captured: the frame
			// header is cut short and nothing is decodable yet.
			return dec, false, "truncated stream header"
		}
		// Truncated mid-stream (missing trailer, connection cut): the
		// decoded prefix is retained and parseable, but not complete.
		return dec, false, "truncated compressed stream"
	default:
		// ErrChecksum and friends: corruption — hard failure.
		return nil, false, rerr.Error()
	}
}

// record is one metering record queued for async persistence.
type record struct {
	TS         time.Time
	Model      string
	Prompt     int64
	Cached     int64
	Completion int64
	CostMicro  int64
	Complete   bool
	SourceIP   string
	Status     int // store encoding: 0 unknown; 1 = 200+SSE sentinel; else literal HTTP status
	TTFTMs     *int64
	GenMs      *int64
}

// durationMS converts a duration to whole milliseconds, clamping negative
// values (an injected clock that went backwards) to 0.
func durationMS(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return d.Milliseconds()
}

// timingMS derives the nullable TTFT / generation timings from the
// recorded chunk times. No data bytes at all → both nil. gen_ms exists
// only for event-stream Content-Types (compressed SSE counts; plain
// JSON does not).
func (b *recordingBody) timingMS() (ttftMS, genMS *int64) {
	if b.firstChunkAt.IsZero() {
		return nil, nil
	}
	t := durationMS(b.firstChunkAt.Sub(b.startedAt))
	ttftMS = &t
	if b.sseCT {
		g := durationMS(b.lastChunkAt.Sub(b.firstChunkAt))
		genMS = &g
	}
	return ttftMS, genMS
}

// statusSSESentinel is the stored encoding of "200 + SSE stream". 1xx
// responses are never metered, so it cannot collide with a real status.
const statusSSESentinel = 1

// storeStatus encodes the upstream response for the store status column:
// 200 + SSE stream collapses to statusSSESentinel; anything else is kept
// literally.
func storeStatus(status int, streaming bool) int {
	if status == 200 && streaming {
		return statusSSESentinel
	}
	return status
}

// meterSink serializes metering records into the store on a buffered
// queue with a single consumer goroutine, so the proxy hot path (the
// final Close of a response body) never blocks on SQLite work. Note
// that only the SQLite persistence is asynchronous: usage parsing
// (including gzip/deflate decoding) runs synchronously in the request
// goroutine before submit. When the queue is full the record is dropped
// with a warning — losing one metering row is always preferable to
// stalling the response stream.
type meterSink struct {
	st     *store.Store
	ch     chan record
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

// sinkQueueDepth is the metering queue depth (pending records).
const sinkQueueDepth = 128

func newMeterSink(st *store.Store) *meterSink {
	s := &meterSink{st: st, ch: make(chan record, sinkQueueDepth)}
	s.wg.Add(1)
	go s.run()
	return s
}

func (s *meterSink) run() {
	defer s.wg.Done()
	for rec := range s.ch {
		if err := s.st.InsertRequestTimed(rec.TS, rec.Model, rec.Prompt, rec.Cached, rec.Completion, rec.CostMicro, rec.Complete, rec.Status, rec.SourceIP, rec.TTFTMs, rec.GenMs); err != nil {
			log.Printf("meter store failed: %v", err)
		}
	}
}

// submit enqueues one record; never blocks. Drops (with a warning) when
// the queue is full or the sink is already closed.
func (s *meterSink) submit(rec record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		log.Printf("meter sink closed; dropping record (model=%s)", rec.Model)
		return
	}
	select {
	case s.ch <- rec:
	default:
		log.Printf("meter sink queue full (%d); dropping record (model=%s)", sinkQueueDepth, rec.Model)
	}
}

// close stops accepting new records and waits until every queued record
// has been persisted (graceful-shutdown drain).
func (s *meterSink) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// recordingBody forwards the upstream body untouched while keeping a
// copy (up to captureCap); on Close the captured usage is recorded
// exactly once. Streams cut short of the terminal usage frame record
// whatever was captured with usage_complete=false; bodies with no usage
// at all record zeros with usage_complete=false.
type recordingBody struct {
	rc               io.ReadCloser
	buf              *bytes.Buffer
	p                *Proxy
	srcIP            string
	startedAt        time.Time // p.now() taken on ModifyResponse entry
	firstChunkAt     time.Time // first Read that returned n > 0
	lastChunkAt      time.Time // most recent Read that returned n > 0
	sseCT            bool      // Content-Type is text/event-stream (encoding-independent — drives the status column and gen_ms)
	streaming        bool      // Content-Type is text/event-stream — drives SSE usage parsing
	isJSON           bool      // Content-Type contains json — drives JSON usage parsing
	encKind          string    // "" plain; "gzip"/"deflate"/"zstd" decodable compressed capture
	unsupported      bool      // br/unknown/multi-layer encoding (no capture, no parse)
	enc              string    // normalized Content-Encoding tokens (logging only)
	status           int       // upstream HTTP response status (for the status column)
	attribModel      string    // alias attribution model (request-side snapshot); "" = attribute to the response-echoed model
	once             sync.Once
	sawEOF           bool
	capWarned        bool
	captureTruncated bool // capture exceeded captureCap: n bytes were dropped
}

func (b *recordingBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		// Timing lives OUTSIDE the capture conditions: compressed bodies
		// and over-cap responses keep their first/last chunk times.
		at := b.p.now()
		if b.firstChunkAt.IsZero() {
			b.firstChunkAt = at
		}
		b.lastChunkAt = at
	}
	// Capture compressed (gzip/deflate) bytes too — they are decoded in
	// finish(); unsupported encodings are never captured.
	if n > 0 && !b.unsupported {
		room := captureCap - b.buf.Len()
		if n > room {
			// Real overflow: bytes were read but cannot be stored
			// (room may already be 0). Never infer this from
			// buf.Len() == cap — exactly filling the cap is not
			// truncation.
			b.captureTruncated = true
			if !b.capWarned {
				b.capWarned = true
				log.Printf(captureWarn, captureCap)
			}
		}
		if room > 0 {
			b.buf.Write(p[:min(n, room)])
		}
	}
	if err == io.EOF {
		b.sawEOF = true
	}
	return n, err
}

func (b *recordingBody) Close() error {
	err := b.rc.Close()
	b.finish()
	return err
}

// finish parses the captured body and queues the record for async
// persistence exactly once; it never blocks on the store.
func (b *recordingBody) finish() {
	b.once.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("meter record panic: %v", r)
			}
		}()
		sink := b.p.sinkRef()
		// Non-2xx responses (4xx/5xx error bodies) are NOT recorded:
		// they carry no usage, and a zero-usage row would pollute the
		// request counts and aggregates. 2xx without extractable usage
		// still records (likely an over-cap truncated stream). Checked
		// against the raw status — the SSE sentinel is 1, below 200.
		if b.status < 200 || b.status > 299 {
			return
		}
		st := storeStatus(b.status, b.sseCT)
		ttftMS, genMS := b.timingMS()
		// Model attribution starts from the request-side alias snapshot:
		// the zero-usage early-return paths (unsupported response
		// encoding, decode failure, no extractable usage) must still
		// attribute the row to the ALIAS, not land with Model="".
		// Empty attribModel keeps the response-model path below.
		base := record{TS: b.p.now(), Model: b.attribModel, SourceIP: b.srcIP, Status: st, TTFTMs: ttftMS, GenMs: genMS}
		if b.unsupported {
			// br / unknown / multi-layer encoding: usage cannot be
			// extracted; record the request with zero usage,
			// usage_complete=false, one warning. Passthrough is
			// unaffected either way.
			log.Printf("meter: response has unsupported Content-Encoding %q; usage parsing skipped, passthrough unaffected", b.enc)
			sink.submit(base)
			return
		}
		body := b.buf.Bytes()
		decodeComplete := true
		if b.encKind != "" {
			dec, ok, reason := decodeCapturedBody(body, b.encKind, decodedCap)
			if dec == nil {
				// Hard failure (bad header, CRC/checksum error,
				// garbage): even a parseable prefix must not be
				// billed. Zero usage, one warning.
				log.Printf("meter: %s response decode failed (%s); captured=%dB truncated=%v; usage parsing skipped, passthrough unaffected",
					b.encKind, reason, b.buf.Len(), b.captureTruncated)
				sink.submit(base)
				return
			}
			body, decodeComplete = dec, ok
			if !ok && !b.captureTruncated {
				// Incomplete but a prefix was retained. (When the
				// capture itself hit captureCap, Read already warned
				// about that same cause — do not repeat it here.)
				log.Printf("meter: %s response decode incomplete (%s); captured=%dB decoded=%dB; partial usage parsing, passthrough unaffected",
					b.encKind, reason, b.buf.Len(), len(dec))
			}
		}
		var u *Usage
		switch {
		case b.streaming:
			u = ParseSSE(body)
		case b.isJSON:
			u = ParseBody(body)
		}
		complete := u != nil && b.sawEOF
		if b.encKind != "" {
			complete = u != nil && b.sawEOF && !b.captureTruncated && decodeComplete
		}
		if u == nil {
			sink.submit(base)
			return
		}
		// Billing attribution: the request-side alias snapshot wins over
		// the response-echoed model (aliases rewrite model upstream, so
		// the response echoes the REAL model name while the record —
		// and the price lookup — must use the alias, whose table entry
		// carries the fast 2.5× price).
		model := u.Model
		if b.attribModel != "" {
			model = b.attribModel
		}
		cost := prices.CostMicroUSD(b.p.Prices.PriceFor(model), u.Prompt, u.Cached, u.Completion)
		rec := base
		rec.Model, rec.Prompt, rec.Cached = model, u.Prompt, u.Cached
		rec.Completion, rec.CostMicro, rec.Complete = u.Completion, cost, complete
		sink.submit(rec)
	})
}
