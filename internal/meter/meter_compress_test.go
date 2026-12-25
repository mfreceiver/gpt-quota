package meter

// Compression-aware metering tests: transparent decompression for usage
// parsing of gzip/deflate responses while the passthrough bytes, headers,
// status and timing semantics stay untouched.

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/prices"
)

// gzEncode gzip-compresses the concatenation of parts (each part becomes
// its own gzip member when multistream is wanted).
func gzEncode(t *testing.T, parts ...[]byte) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, p := range parts {
		zw := gzip.NewWriter(&out)
		if _, err := zw.Write(p); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

func zlibEncode(t *testing.T, payload []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := zlib.NewWriter(&out)
	zw.Write(payload) //nolint:errcheck
	zw.Close()
	return out.Bytes()
}

func rawDeflateEncode(t *testing.T, payload []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw, err := flate.NewWriter(&out, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	zw.Write(payload) //nolint:errcheck
	zw.Close()
	return out.Bytes()
}

// captureLogs redirects the standard logger into a buffer for the test.
func captureLogs(t *testing.T) *syncBuf {
	t.Helper()
	var logs syncBuf
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags | log.LUTC)
	})
	return &logs
}

// runProxy sends one POST to the metered proxy and returns the recorder.
func runProxy(p *Proxy, acceptEnc string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", nil)
	if acceptEnc != "" {
		req.Header.Set("Accept-Encoding", acceptEnc)
	}
	p.Handler().ServeHTTP(rec, req)
	return rec
}

// ---------------------------------------------------------------- 1. basics

// Real gzip SSE (responses + chat protocols) and gzip JSON: full usage,
// price, usage_complete=true, 200+SSE status sentinel, no skip warn.
func TestProxyGzipSSEAndJSONMetered(t *testing.T) {
	logs := captureLogs(t)
	cases := []struct {
		name       string
		ct         string
		body       string
		enc        string
		wantModel  string
		wantStatus int
		wantGenNil bool
		// full usage expectation; checkCost computes and asserts the
		// price-table cost from these numbers when set.
		wantPrompt, wantCached, wantCompletion int64
		checkCost                              bool
	}{
		{"gzipSSEResponses", "text/event-stream", sseResponses, "gzip", "example-model-4-alpha", 1, false, 1200, 300, 450, true},
		{"gzipSSEChat", "text/event-stream", sseChat, "gzip", "example-model-3", 1, false, 800, 100, 220, true},
		{"gzipJSON", "application/json", `{"model":"example-model-3","usage":{"prompt_tokens":800,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens":220}}`, "gzip", "example-model-3", 200, true, 800, 100, 220, true},
		{"deflateZlibJSON", "application/json", `{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`, "deflate", "example-model-3", 200, true, 800, 0, 220, false},
		{"identityJSON", "application/json", `{"model":"example-model-3","usage":{"prompt_tokens":7,"completion_tokens":3}}`, "identity", "example-model-3", 200, true, 7, 0, 3, false},
		{"noEncodingJSON", "application/json", `{"model":"example-model-3","usage":{"prompt_tokens":7,"completion_tokens":3}}`, "", "example-model-3", 200, true, 7, 0, 3, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var raw []byte
			switch c.enc {
			case "gzip":
				raw = gzEncode(t, []byte(c.body))
			case "deflate":
				raw = zlibEncode(t, []byte(c.body))
			default:
				raw = []byte(c.body)
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.ct)
				if c.enc != "" {
					w.Header().Set("Content-Encoding", c.enc)
				}
				w.Write(raw) //nolint:errcheck
			}))
			defer up.Close()
			p, st := newTestProxy(t, up)
			rec := runProxy(p, c.enc)
			if !bytes.Equal(rec.Body.Bytes(), raw) {
				t.Error("passthrough bytes mutated")
			}
			waitForRows(t, st, 1)
			rows, _ := st.Recent(1)
			r := rows[0]
			if r.Model != c.wantModel || !r.UsageComplete {
				t.Errorf("row = %+v", r)
			}
			if r.PromptTokens != c.wantPrompt || r.CachedTokens != c.wantCached || r.CompletionTokens != c.wantCompletion {
				t.Errorf("usage = prompt %d/cached %d/completion %d, want %d/%d/%d",
					r.PromptTokens, r.CachedTokens, r.CompletionTokens, c.wantPrompt, c.wantCached, c.wantCompletion)
			}
			if c.checkCost {
				want := prices.CostMicroUSD(p.Prices.PriceFor(c.wantModel), c.wantPrompt, c.wantCached, c.wantCompletion)
				if r.CostMicro != want {
					t.Errorf("cost = %d, want %d", r.CostMicro, want)
				}
			}
			if r.Status != c.wantStatus {
				t.Errorf("status = %d, want %d", r.Status, c.wantStatus)
			}
			if c.wantGenNil && r.GenMs != nil {
				t.Errorf("json gen_ms = %v, want nil", *r.GenMs)
			}
			if !c.wantGenNil && r.GenMs == nil {
				t.Error("sse gen_ms must be recorded")
			}
			if r.TTFTMs == nil {
				t.Error("ttft must be recorded")
			}
		})
	}
	for _, bad := range []string{"skipped", "decode failed", "decode incomplete", "partial usage parsing", "capture cap"} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("success path must not warn (%q): %q", bad, logs.String())
		}
	}
}

// ------------------------------------------------------- 2. multi-member gzip

func TestDecodeMultiMemberGzip(t *testing.T) {
	// usage in the LAST member
	dec, ok, reason := decodeCapturedBody(gzEncode(t,
		[]byte("data: {\"delta\":\"a\"}\n\n"),
		[]byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\n"),
	), "gzip", 1<<20)
	if !ok || reason != "" {
		t.Fatalf("ok=%v reason=%q", ok, reason)
	}
	if u := ParseSSE(dec); u == nil || u.Prompt != 9 || u.Model != "example-model-3" {
		t.Errorf("usage = %+v", u)
	}

	// a JSON line split across members must reassemble
	dec, ok, _ = decodeCapturedBody(gzEncode(t,
		[]byte(`{"model":"example-model-3","us`),
		[]byte(`age":{"prompt_tokens":5,"completion_tokens":2}}`),
	), "gzip", 1<<20)
	if !ok {
		t.Fatal("split-line members must decode complete")
	}
	if u := ParseBody(dec); u == nil || u.Prompt != 5 {
		t.Errorf("split-line usage = %+v", u)
	}

	// multiple usage frames: the LAST one wins
	dec, _, _ = decodeCapturedBody(gzEncode(t,
		[]byte("data: {\"model\":\"m\",\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"),
		[]byte("data: {\"model\":\"m\",\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":2}}\n\n"),
	), "gzip", 1<<20)
	if u := ParseSSE(dec); u.Prompt != 2 {
		t.Errorf("last usage must win, got %+v", u)
	}

	// empty member is harmless
	dec, ok, _ = decodeCapturedBody(gzEncode(t, []byte("data: x\n\n"), nil), "gzip", 1<<20)
	if !ok || !bytes.Contains(dec, []byte("data: x")) {
		t.Errorf("empty member broke decode: ok=%v", ok)
	}
}

// Trailing member truncated (missing trailer): earlier usage retained as
// partial (usage_complete=false), TTFT/gen still recorded.
func TestProxyGzipTrailingMemberTruncated(t *testing.T) {
	good := "data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\n"
	full := gzEncode(t, []byte(good), []byte("data: [DONE]\n\n"))
	cut := full[:len(full)-3] // damage the second member's trailer
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(cut) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	runProxy(p, "gzip")
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	r := rows[0]
	if r.PromptTokens != 800 || r.Model != "example-model-3" {
		t.Errorf("partial usage must be retained, got %+v", r)
	}
	if r.UsageComplete {
		t.Error("truncated stream must record usage_complete=false")
	}
	if r.TTFTMs == nil || r.GenMs == nil {
		t.Error("timings must survive truncation")
	}
}

// ------------------------------------------------------------- 3. truncation

func TestDecodeTruncation(t *testing.T) {
	full := gzEncode(t, []byte(`{"model":"m","usage":{"prompt_tokens":1,"completion_tokens":1}}`))

	// header too short → truncation (empty prefix retained), not hard fail
	dec, ok, reason := decodeCapturedBody(full[:3], "gzip", 1<<20)
	if dec == nil || ok || reason == "" {
		t.Errorf("short header: dec=%v ok=%v reason=%q, want retained non-nil incomplete", dec != nil, ok, reason)
	}

	// only the gzip trailer missing
	dec, ok, _ = decodeCapturedBody(full[:len(full)-2], "gzip", 1<<20)
	if dec == nil || ok {
		t.Errorf("missing trailer: dec=%v ok=%v, want prefix retained incomplete", dec != nil, ok)
	}
	if u := ParseBody(dec); u == nil || u.Prompt != 1 {
		t.Errorf("prefix usage should parse, got %+v", u)
	}
}

// HTTP-level EOF but the gzip stream is incomplete: usage_complete MUST
// be false even though a full usage frame decodes from the prefix.
func TestProxyHTTPEOFButGzipIncomplete(t *testing.T) {
	payload := []byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\n")
	full := gzEncode(t, payload)
	cut := full[:len(full)-4] // drop part of the trailer
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(cut) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	runProxy(p, "gzip")
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].PromptTokens != 800 {
		t.Errorf("prefix usage retained: %+v", rows[0])
	}
	if rows[0].UsageComplete {
		t.Error("incomplete gzip must not set usage_complete even with HTTP EOF")
	}
}

// HTTP body NOT fully drained (no EOF seen) but the gzip member happens
// to be complete: usage_complete stays false because sawEOF is false.
func TestRecordingBodyGzipCompleteButNoHTTPEOF(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base.Add(100*time.Millisecond)))
	raw := gzEncode(t, []byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4}}\n\n"))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: raw}, // no io.EOF after the data
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		encKind:   "gzip",
		status:    200,
		startedAt: base,
	}
	// Read the whole gzip body but never see io.EOF.
	if _, err := b.Read(make([]byte, len(raw)+1)); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	p.Close()
	rows, err := st.Recent(1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Recent: %v %d", err, len(rows))
	}
	if rows[0].PromptTokens != 8 {
		t.Errorf("usage = %+v, want parsed prefix", rows[0])
	}
	if rows[0].UsageComplete {
		t.Error("no HTTP EOF must keep usage_complete=false")
	}
}

// Usage AFTER the break point (cut mid-frame in the second member): no
// complete usage frame decodes, zero usage recorded.
func TestProxyGzipUsageAfterBreak(t *testing.T) {
	prefix := gzEncode(t, []byte("data: {\"delta\":\"hi\"}\n\n"))
	second := gzEncode(t, []byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\n"))
	// cut the second member shortly after its 10-byte gzip header,
	// mid-usage-frame.
	cut := append(append([]byte{}, prefix...), second[:14]...)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(cut) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	runProxy(p, "gzip")
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].PromptTokens != 0 || rows[0].UsageComplete {
		t.Errorf("usage after break must be zero/incomplete, got %+v", rows[0])
	}
}

// ------------------------------------------------------------------- 4. caps

// Injected small decoded cap: cap-1 / exact cap / cap+1, with a highly
// inflatable little gzip (no 64 MiB allocation anywhere).
func TestDecodeCapturedBodyDecodedCap(t *testing.T) {
	payload := []byte(strings.Repeat("a", 3000))
	raw := gzEncode(t, payload)
	const cap = 2000

	// decoded smaller than cap → complete
	dec, ok, _ := decodeCapturedBody(gzEncode(t, []byte(strings.Repeat("a", cap-1))), "gzip", cap)
	if !ok || len(dec) != cap-1 {
		t.Errorf("cap-1: ok=%v len=%d", ok, len(dec))
	}

	// decoded exactly cap → complete
	dec, ok, _ = decodeCapturedBody(gzEncode(t, []byte(strings.Repeat("a", cap))), "gzip", cap)
	if !ok || len(dec) != cap {
		t.Errorf("exact cap: ok=%v len=%d", ok, len(dec))
	}

	// decoded cap+1 → over-cap: exactly cap bytes, incomplete, reason set
	dec, ok, reason := decodeCapturedBody(raw, "gzip", cap)
	if ok || reason == "" || len(dec) != cap {
		t.Errorf("cap+1: ok=%v len=%d reason=%q", ok, len(dec), reason)
	}
	if !bytes.HasPrefix(payload, dec) {
		t.Error("over-cap prefix must be the first cap decoded bytes")
	}
}

// P2 regression: a gzip stream whose decoded output is exactly cap+1
// bytes AND is truncated (8-byte trailer stripped) must still hand the
// parser at most cap bytes — the cap+1-th byte must never leak through
// the ErrUnexpectedEOF path.
func TestDecodeTruncatedOverCapClamp(t *testing.T) {
	payload := []byte(`{"model":"m","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := gzEncode(t, payload)
	cut := raw[:len(raw)-8] // strip CRC32+ISIZE trailer
	dec, ok, reason := decodeCapturedBody(cut, "gzip", len(payload)-1)
	if dec == nil || ok || reason == "" {
		t.Fatalf("dec=%v ok=%v reason=%q, want retained incomplete prefix", dec != nil, ok, reason)
	}
	if len(dec) != len(payload)-1 {
		t.Errorf("len(decoded) = %d, want %d (cap+1-th byte must be clamped)", len(dec), len(payload)-1)
	}
}

// Member boundary exactly at the decoded cap: the next member is dropped,
// prefix retained, incomplete.
func TestDecodeCapAtMemberBoundary(t *testing.T) {
	const cap = 100
	raw := gzEncode(t, []byte(strings.Repeat("a", cap)), []byte("second-member"))
	dec, ok, reason := decodeCapturedBody(raw, "gzip", cap)
	if ok || len(dec) != cap || reason == "" {
		t.Errorf("member boundary: ok=%v len=%d reason=%q", ok, len(dec), reason)
	}
}

// Real 64 MiB decodedCap through the full pipeline: a tiny gzip that
// inflates past 64 MiB keeps a decodedCap-byte prefix, warns once with
// the decoded-cap reason, records zero/incomplete usage and keeps
// timings. (The compressed capture itself is far below captureCap, so
// captureTruncated stays false — the two caps are independent.)
func TestRecordingBodyDecodedCapOverflowReal(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates ~128 MiB transiently")
	}
	logs := captureLogs(t)
	raw := gzEncode(t, bytes.Repeat([]byte{0}, decodedCap+4096))
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base, base.Add(50*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: raw, err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		encKind:   "gzip",
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if b.captureTruncated || b.capWarned {
		t.Errorf("small compressed body must not hit capture cap: truncated=%v warned=%v", b.captureTruncated, b.capWarned)
	}
	if row.PromptTokens != 0 || row.UsageComplete {
		t.Errorf("decoded over-cap row = %+v", row)
	}
	if row.TTFTMs == nil || row.GenMs == nil {
		t.Error("timings must survive decoded cap overflow")
	}
	if n := strings.Count(logs.String(), "decoded cap"); n != 1 {
		t.Errorf("decoded-cap warn count = %d, want 1 (logs %q)", n, logs.String())
	}
	if !strings.Contains(logs.String(), "partial usage parsing") {
		t.Errorf("decoded-cap warn must use partial wording: %q", logs.String())
	}
}

// Capture-side overflow semantics without a 64 MiB network body: prefill
// the capture buffer to captureCap-1 so one small Read overflows. Real
// overflow (n > room) sets captureTruncated + one capWarned; the capture
// warn cause is not repeated by finish().
func TestRecordingBodyCaptureOverflowSemantics(t *testing.T) {
	logs := captureLogs(t)
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base, base.Add(10*time.Millisecond)))
	prefilled := bytes.Repeat([]byte{0}, captureCap-1)
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte{0x1f, 0x8b, 0xff}, err: io.EOF}, // n=3 > room=1
		}},
		buf:       bytes.NewBuffer(prefilled),
		p:         p,
		isJSON:    true,
		encKind:   "gzip",
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if !b.captureTruncated {
		t.Error("n > room must set captureTruncated")
	}
	if !b.capWarned || strings.Count(logs.String(), "capture cap") != 1 {
		t.Errorf("capture-cap warn exactly once: warned=%v count=%d logs=%q", b.capWarned, strings.Count(logs.String(), "capture cap"), logs.String())
	}
	if row.UsageComplete {
		t.Error("capture-truncated body must record usage_complete=false")
	}
}

// captureTruncated is set ONLY on real overflow: n == room (exactly
// filling the capture) must NOT set it; only a later Read with n > 0
// once room is 0 does. captureCap is a production constant, so the
// boundary is exercised by prefilling the buffer to captureCap-2 and
// reading exactly 2 bytes, then 1 more.
func TestCaptureTruncatedOnlyOnRealOverflow(t *testing.T) {
	logs := captureLogs(t)
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base, base.Add(10*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte{0x1f, 0x8b}}, // n == room == 2: exact fill, no truncation
			{b: []byte{0x08}},       // room == 0, n == 1 > 0: real overflow
			{b: nil, err: io.EOF},
		}},
		buf:       bytes.NewBuffer(bytes.Repeat([]byte{0}, captureCap-2)),
		p:         p,
		isJSON:    true,
		encKind:   "gzip",
		status:    200,
		startedAt: base,
	}
	// First read fills the capture exactly: no truncation yet.
	p1 := make([]byte, 2)
	if _, err := b.Read(p1); err != nil {
		t.Fatal(err)
	}
	if b.captureTruncated || b.capWarned {
		t.Fatalf("exact fill (n == room) must not truncate/warn: truncated=%v warned=%v", b.captureTruncated, b.capWarned)
	}
	// Second read overflows with room == 0: truncation + one warning.
	if _, err := b.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if !b.captureTruncated || !b.capWarned {
		t.Fatalf("overflow with room==0 must set captureTruncated+capWarned: truncated=%v warned=%v", b.captureTruncated, b.capWarned)
	}
	if n := strings.Count(logs.String(), "capture cap"); n != 1 {
		t.Errorf("capture-cap warn count = %d, want 1 (logs %q)", n, logs.String())
	}
	drainBody(t, p, st, b)
	if b.capWarned && strings.Count(logs.String(), "capture cap") != 1 {
		t.Errorf("finish must not repeat the capture-cap warn: %q", logs.String())
	}
}

// A small body touches neither flag and logs nothing.
func TestCaptureNoFlagsOnSmallBody(t *testing.T) {
	// gzip of exactly captureCap decoded bytes still compresses far
	// below the capture cap: no truncation, full decode, no warn.
	logs := captureLogs(t)
	raw := gzEncode(t, bytes.Repeat([]byte{0}, 1024))
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base, base.Add(10*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: raw, err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		isJSON:    true,
		encKind:   "gzip",
		status:    200,
		startedAt: base,
	}
	drainBody(t, p, st, b)
	if b.captureTruncated || b.capWarned {
		t.Errorf("small body must not truncate/warn: truncated=%v warned=%v", b.captureTruncated, b.capWarned)
	}
	if s := logs.String(); s != "" {
		t.Errorf("no logs expected, got %q", s)
	}
}

// ----------------------------------------------------------- 5. corrupt gzip

func TestProxyCorruptCompressedZeroUsage(t *testing.T) {
	validJSON := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)

	corruptCRC := gzEncode(t, validJSON)
	corruptCRC[len(corruptCRC)-8] ^= 0xFF // CRC32 field

	zBytes := zlibEncode(t, validJSON)
	corruptAdler := append([]byte{}, zBytes...)
	corruptAdler[len(corruptAdler)-1] ^= 0xFF // adler32 field

	garbageTail := append(append([]byte{}, gzEncode(t, validJSON)...), []byte("garbage-tail")...)

	cases := []struct {
		name string
		enc  string
		body []byte
		// raw-deflate random garbage may decode garbage bytes and hit
		// unexpected EOF instead of a corruption error — still zero
		// usage and one warn, just with the partial wording.
		allowPartial bool
	}{
		{"crcError", "gzip", corruptCRC, false},
		{"adlerError", "deflate", corruptAdler, false},
		{"badHeader", "gzip", []byte("this is not gzip at all"), false},
		{"garbageTail", "gzip", garbageTail, false},
		{"randomBytes", "deflate", bytes.Repeat([]byte{0xAB, 0xCD}, 64), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLogs(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", c.enc)
				w.Write(c.body) //nolint:errcheck
			}))
			defer up.Close()
			p, st := newTestProxy(t, up)
			rec := runProxy(p, c.enc)
			if !bytes.Equal(rec.Body.Bytes(), c.body) || rec.Code != 200 {
				t.Error("passthrough affected by corruption")
			}
			waitForRows(t, st, 1)
			rows, _ := st.Recent(1)
			if rows[0].PromptTokens != 0 || rows[0].UsageComplete || rows[0].Model != "" {
				t.Errorf("corrupt stream must record zero usage, got %+v", rows[0])
			}
			if c.allowPartial {
				if got := strings.Count(logs.String(), "decode failed") + strings.Count(logs.String(), "decode incomplete"); got != 1 {
					t.Errorf("warn count = %d, want 1 (logs %q)", got, logs.String())
				}
				return
			}
			if n := strings.Count(logs.String(), "decode failed"); n != 1 {
				t.Errorf("decode-failed warn count = %d, want 1 (logs %q)", n, logs.String())
			}
			if strings.Contains(logs.String(), "partial usage parsing") {
				t.Errorf("hard failure must not be reported as partial: %q", logs.String())
			}
		})
	}
}

// Hard-corrupted prefix (checksum) must not be billed even when a whole
// usage frame decodes before the corruption point.
func TestDecodeChecksumErrorIsHardFail(t *testing.T) {
	raw := gzEncode(t, []byte(`{"model":"m","usage":{"prompt_tokens":800,"completion_tokens":220}}`))
	raw[len(raw)-8] ^= 0xFF
	dec, ok, _ := decodeCapturedBody(raw, "gzip", 1<<20)
	if dec != nil || ok {
		t.Errorf("checksum error must hard-fail, got dec=%v ok=%v", dec != nil, ok)
	}
}

// --------------------------------------------------------------- 6. deflate

func TestDecodeDeflateRawAndZlib(t *testing.T) {
	payload := []byte(`{"model":"m","usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	// zlib-framed
	dec, ok, _ := decodeCapturedBody(zlibEncode(t, payload), "deflate", 1<<20)
	if !ok || !bytes.Equal(dec, payload) {
		t.Errorf("zlib deflate: ok=%v dec=%q", ok, dec)
	}
	// raw deflate
	dec, ok, _ = decodeCapturedBody(rawDeflateEncode(t, payload), "deflate", 1<<20)
	if !ok || !bytes.Equal(dec, payload) {
		t.Errorf("raw deflate: ok=%v dec=%q", ok, dec)
	}
	// corrupt zlib (valid 2-byte header, broken stream) must NOT fall
	// back to raw
	z := zlibEncode(t, payload)
	z[2] ^= 0xFF
	if dec, _, _ := decodeCapturedBody(z, "deflate", 1<<20); dec != nil {
		t.Errorf("corrupt zlib must not fall back to raw, got %q", dec)
	}
	// truncated zlib keeps its prefix
	z = zlibEncode(t, payload)
	if dec, ok, _ := decodeCapturedBody(z[:len(z)-2], "deflate", 1<<20); dec == nil || ok {
		t.Errorf("truncated zlib: dec=%v ok=%v", dec != nil, ok)
	}
}

// br / unknown / multi-layer (incl. every zstd combination) /
// multi-value / mixed-case headers → skip with exactly one warning,
// zero usage, passthrough untouched. Single-layer zstd is SUPPORTED
// (meter_zstd_test.go) and deliberately not in this table.
func TestProxyUnsupportedEncodingsSkipped(t *testing.T) {

	cases := []struct {
		name   string
		setHdr func(h http.Header)
	}{
		{"br", func(h http.Header) { h.Set("Content-Encoding", "br") }},
		{"unknown", func(h http.Header) { h.Set("Content-Encoding", "xz") }},
		{"multiLayerZstdGzip", func(h http.Header) { h.Set("Content-Encoding", "zstd, gzip") }},
		{"multiLayerGzipZstd", func(h http.Header) { h.Set("Content-Encoding", "gzip, zstd") }},
		{"multiLayerZstdZstd", func(h http.Header) { h.Set("Content-Encoding", "zstd, zstd") }},
		{"multiLayer", func(h http.Header) { h.Set("Content-Encoding", "gzip, gzip") }},
		{"multiValue", func(h http.Header) {
			h.Add("Content-Encoding", "gzip")
			h.Add("Content-Encoding", "deflate")
		}},
		{"upperCase", func(h http.Header) { h.Set("Content-Encoding", "GZIP, br") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLogs(t)
			body := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				c.setHdr(w.Header())
				w.Write(body) //nolint:errcheck
			}))
			defer up.Close()
			p, st := newTestProxy(t, up)
			rec := runProxy(p, "gzip, br, zstd")
			if !bytes.Equal(rec.Body.Bytes(), body) {
				t.Error("passthrough mutated")
			}
			waitForRows(t, st, 1)
			rows, _ := st.Recent(1)
			if rows[0].PromptTokens != 0 || rows[0].UsageComplete {
				t.Errorf("unsupported encoding must record zero incomplete usage, got %+v", rows[0])
			}
			if n := strings.Count(logs.String(), "unsupported Content-Encoding"); n != 1 {
				t.Errorf("unsupported warn count = %d, want 1 (logs %q)", n, logs.String())
			}
		})
	}
}

// Supported single-layer encodings survive case/whitespace/multi-value
// normalization ("GZIP ", split across two header lines).
func TestProxyEncodingNormalization(t *testing.T) {
	logs := captureLogs(t)
	body := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := gzEncode(t, body)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Add("Content-Encoding", " GZip ")
		w.Write(raw) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	runProxy(p, "gzip")
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].PromptTokens != 800 || !rows[0].UsageComplete {
		t.Errorf("normalized gzip must be metered, got %+v", rows[0])
	}
	if s := logs.String(); strings.Contains(s, "unsupported") {
		t.Errorf("mixed-case gzip must not warn: %q", s)
	}
}

// --------------------------------------------- 7. end-to-end byte-exact flush

// Upstream streams gzip SSE in two flushed chunks: the client must
// receive byte-identical output whether or not metering wraps it, keep
// Content-Encoding, and get the first chunk before the second is sent.
func TestProxyGzipSSEByteExactStreaming(t *testing.T) {
	part1 := gzEncode(t, []byte("data: {\"delta\":\"hello\"}\n\n"))
	part2 := gzEncode(t, []byte("data: {\"delta\":\"world\"}\n\ndata: [DONE]\n\n"))
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(part1) //nolint:errcheck
		w.(http.Flusher).Flush()
		<-release
		w.Write(part2) //nolint:errcheck
		w.(http.Flusher).Flush()
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	px := httptest.NewServer(p.Handler())
	defer px.Close()

	req, _ := http.NewRequest("POST", px.URL+"/v1/chat/completions", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	head := make([]byte, len(part1))
	if _, err := io.ReadFull(resp.Body, head); err != nil {
		t.Fatalf("first flushed chunk not delivered promptly: %v", err)
	}
	if !bytes.Equal(head, part1) {
		t.Error("first chunk bytes differ")
	}
	close(release)
	rest, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(rest, part2) {
		t.Error("second chunk bytes differ")
	}
	if !bytes.Equal(append(append([]byte{}, head...), rest...), append(append([]byte{}, part1...), part2...)) {
		t.Error("full stream not byte-exact")
	}
}

// ------------------------------------------------------ 8. timing regression

// Compressed success path: timings are the ORIGINAL compressed chunk
// times, identical to the pre-change encoded semantics.
func TestRecordingBodyGzipSuccessTiming(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	raw := gzEncode(t, []byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"example-model-4-alpha\",\"usage\":{\"input_tokens\":1200,\"output_tokens\":450}}}\n\n"))
	p, st := newTimingProxy(t, clockAt(base.Add(100*time.Millisecond), base.Add(700*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: raw[:len(raw)/2]},
			{b: raw[len(raw)/2:], err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		encKind:   "gzip",
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs == nil || *row.TTFTMs != 100 {
		t.Errorf("ttft_ms = %v, want 100", row.TTFTMs)
	}
	if row.GenMs == nil || *row.GenMs != 600 {
		t.Errorf("gen_ms = %v, want 600", row.GenMs)
	}
	if !row.UsageComplete || row.Status != 1 || row.PromptTokens != 1200 {
		t.Errorf("row = %+v", row)
	}
}

// TestPathBaseGzipNegotiationNotCompressed (P3): default Transport
// scenario behind a path-carrying upstream base URL. The client
// explicitly offers gzip; the upstream ignores the offer and answers
// uncompressed: the models augmentation must still run (the response
// is identity-encoded regardless of what the client offered).
func TestPathBaseGzipNegotiationNotCompressed(t *testing.T) {
	const body = `{"object":"list","data":[{"id":"example-model-5-alpha"}]}`
	seen := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Accept-Encoding") //nolint:errcheck
		// Exact-path check: this handler only serves the augmented
		// models route behind the /base base URL.
		if r.URL.Path != "/base/v1/models" {
			t.Errorf("upstream path = %q, want exactly /base/v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, _ := newConfiguredProxy(t, up,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"example-alias-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500},"example-model-5-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500}}}`,
		`{"aliases":[{"alias":"example-alias-alpha","model":"example-model-5-alpha","tier":""}]}`)
	u, _ := url.Parse(up.URL + "/base")
	p.Upstream = u
	fe := httptest.NewServer(p.Handler())
	t.Cleanup(fe.Close)

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	req, _ := http.NewRequest(http.MethodGet, fe.URL+"/v1/models", nil)
	req.Header.Set("Accept-Encoding", "gzip") // client offers compression
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	// The upstream must have seen the client's explicit gzip offer on
	// the exact augmented path.
	select {
	case ae := <-seen:
		if ae != "gzip" {
			t.Errorf("upstream Accept-Encoding = %q, want the client's explicit gzip offer", ae)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream snapshot")
	}
	if !strings.Contains(string(got), `"example-alias-alpha"`) {
		t.Errorf("uncompressed models response behind /base was not augmented: %s", got)
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("Content-Encoding = %q, want none (upstream did not compress)", resp.Header.Get("Content-Encoding"))
	}
}

// TestPathBaseGzipNegotiationCompressed (P3): the client offers gzip
// and the upstream honors it: the gzip bytes, Content-Encoding and
// Content-Length must be relayed verbatim — NO augmentation (the body
// must not be decompressed, rewritten or recompressed). The upstream
// compresses CONDITIONALLY, only when it really received the client's
// gzip offer on the exact /base/v1/models path.
func TestPathBaseGzipNegotiationCompressed(t *testing.T) {
	gz := gzEncode(t, []byte(`{"object":"list","data":[{"id":"example-model-5-alpha"}]}`))
	type upstreamSeen struct {
		acceptEnc string
		path      string
	}
	seen := make(chan upstreamSeen, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- upstreamSeen{acceptEnc: r.Header.Get("Accept-Encoding"), path: r.URL.Path} //nolint:errcheck
		if r.URL.Path != "/base/v1/models" {
			t.Errorf("upstream path = %q, want exactly /base/v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Accept-Encoding") == "gzip" {
			// Conditional compression: honor the negotiated gzip.
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
			w.Write(gz) //nolint:errcheck
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"example-model-5-alpha"}]}`) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	p, _ := newConfiguredProxy(t, up,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"example-alias-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500},"example-model-5-alpha":{"in_micro":100,"cached_micro":10,"out_micro":500}}}`,
		`{"aliases":[{"alias":"example-alias-alpha","model":"example-model-5-alpha","tier":""}]}`)
	u, _ := url.Parse(up.URL + "/base")
	p.Upstream = u
	fe := httptest.NewServer(p.Handler())
	t.Cleanup(fe.Close)

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	req, _ := http.NewRequest(http.MethodGet, fe.URL+"/v1/models", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	// The upstream really negotiated gzip on the exact path — otherwise
	// the byte-for-byte assertions below would trivially hold on the
	// uncompressed fallback body.
	select {
	case s := <-seen:
		if s.acceptEnc != "gzip" {
			t.Fatalf("upstream Accept-Encoding = %q, want gzip (offer must reach the upstream)", s.acceptEnc)
		}
		if s.path != "/base/v1/models" {
			t.Fatalf("upstream path = %q, want /base/v1/models", s.path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream snapshot")
	}
	if !bytes.Equal(got, gz) {
		t.Error("compressed models response behind /base must be relayed verbatim (no decompress/augment/recompress)")
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip preserved", resp.Header.Get("Content-Encoding"))
	}
	if resp.ContentLength != int64(len(gz)) {
		t.Errorf("client ContentLength = %d, want %d (framed Content-Length relayed verbatim)", resp.ContentLength, len(gz))
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(gz)) {
		t.Errorf("Content-Length header = %q, want %d", cl, len(gz))
	}
}
