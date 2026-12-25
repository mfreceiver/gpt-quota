package meter

// Single-layer zstd response metering tests (an upstream that negotiates
// zstd for clients sending `Accept-Encoding: zstd`): the captured bytes
// are decoded for usage parsing only; passthrough bytes, headers,
// status and timing semantics stay untouched. br, unknown tokens and
// multi-token lists are still skipped wholesale (see
// TestProxyUnsupportedEncodingsSkipped in meter_compress_test.go).

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/mfreceiver/gpt-quota/internal/prices"
)

// zstdEncodeFrames zstd-compresses each part into its own frame;
// concatenated frames form one zstd stream (what a flushing upstream
// sends as separate frames).
func zstdEncodeFrames(t *testing.T, opts []zstd.EOption, parts ...[]byte) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, p := range parts {
		zw, err := zstd.NewWriter(nil, opts...)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(zw.EncodeAll(p, nil)) //nolint:errcheck
		zw.Close()
	}
	return out.Bytes()
}

func zstdEncode(t *testing.T, payload []byte) []byte {
	t.Helper()
	return zstdEncodeFrames(t, nil, payload)
}

var zstdEncoders = []struct {
	name string
	opts []zstd.EOption
}{
	{"default", nil},
	{"crc", []zstd.EOption{zstd.WithEncoderCRC(true)}},
	{"bestCompression", []zstd.EOption{zstd.WithEncoderCRC(true), zstd.WithEncoderLevel(zstd.SpeedBestCompression)}}, {"noCRC", []zstd.EOption{zstd.WithEncoderCRC(false)}},
}

// ------------------------------------------------------------ 1. full usage

// Real zstd SSE (responses + chat protocols) and zstd JSON through the
// proxy: full usage, price, usage_complete=true, status sentinel, no
// skip/decode warning, passthrough byte-exact.
func TestProxyZstdSSEAndJSONMetered(t *testing.T) {
	logs := captureLogs(t)
	cases := []struct {
		name                                   string
		ct                                     string
		body                                   string
		wantModel                              string
		wantStatus                             int
		wantPrompt, wantCached, wantCompletion int64
	}{
		{"zstdSSEResponses", "text/event-stream", sseResponses, "example-model-4-alpha", 1, 1200, 300, 450},
		{"zstdSSEChat", "text/event-stream", sseChat, "example-model-3", 1, 800, 100, 220},
		{"zstdJSON", "application/json", `{"model":"example-model-3","usage":{"prompt_tokens":800,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens":220}}`, "example-model-3", 200, 800, 100, 220},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := zstdEncode(t, []byte(c.body))
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.ct)
				w.Header().Set("Content-Encoding", "zstd")
				w.Write(raw) //nolint:errcheck
			}))
			defer up.Close()
			p, st := newTestProxy(t, up)
			rec := runProxy(p, "zstd")
			if !bytes.Equal(rec.Body.Bytes(), raw) || rec.Header().Get("Content-Encoding") != "zstd" {
				t.Error("passthrough bytes/header mutated")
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
			want := prices.CostMicroUSD(p.Prices.PriceFor(c.wantModel), c.wantPrompt, c.wantCached, c.wantCompletion)
			if r.CostMicro != want {
				t.Errorf("cost = %d, want %d", r.CostMicro, want)
			}
			if r.Status != c.wantStatus {
				t.Errorf("status = %d, want %d", r.Status, c.wantStatus)
			}
			// JSON is non-streaming: gen_ms is nil by design.
			if r.TTFTMs == nil || (c.wantStatus == 1 && r.GenMs == nil) {
				t.Error("timings must be recorded")
			}
		})
	}
	for _, bad := range []string{"skipped", "decode failed", "decode incomplete", "partial usage parsing", "capture cap"} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("success path must not warn (%q): %q", bad, logs.String())
		}
	}
}

// Every encoder flavour the upstream may choose (checksummed frames,
// best-compression level) round-trips to the identical decoded body.
func TestDecodeZstdEncoderVariants(t *testing.T) {
	for _, e := range zstdEncoders {
		t.Run(e.name, func(t *testing.T) {
			payload := []byte(sseChat)
			raw := zstdEncodeFrames(t, e.opts, payload)
			dec, ok, reason := decodeCapturedBody(raw, "zstd", 1<<20)
			if !ok || reason != "" || !bytes.Equal(dec, payload) {
				t.Errorf("ok=%v reason=%q dec=%q", ok, reason, dec)
			}
		})
	}
}

// ------------------------------------------------------- 2. multi-frame

// Two concatenated frames: both decoded (usage in the LAST frame, a
// JSON line split across frames reassembles, last usage wins).
func TestDecodeMultiFrameZstd(t *testing.T) {
	dec, ok, reason := decodeCapturedBody(zstdEncodeFrames(t, zstdEncoders[1].opts,
		[]byte("data: {\"delta\":\"a\"}\n\n"),
		[]byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\n"),
	), "zstd", 1<<20)
	if !ok || reason != "" {
		t.Fatalf("ok=%v reason=%q", ok, reason)
	}
	if u := ParseSSE(dec); u == nil || u.Prompt != 9 || u.Model != "example-model-3" {
		t.Errorf("usage = %+v", u)
	}

	dec, ok, _ = decodeCapturedBody(zstdEncodeFrames(t, zstdEncoders[1].opts,
		[]byte(`{"model":"example-model-3","us`),
		[]byte(`age":{"prompt_tokens":5,"completion_tokens":2}}`),
	), "zstd", 1<<20)
	if !ok {
		t.Fatal("split-line frames must decode complete")
	}
	if u := ParseBody(dec); u == nil || u.Prompt != 5 {
		t.Errorf("split-line usage = %+v", u)
	}

	// three frames (the two flushed chunks of the streaming test
	// below form one frame; here: plain, crc, best-compression)
	dec, ok, _ = decodeCapturedBody(zstdEncodeFrames(t, zstdEncoders[1].opts,
		[]byte("data: {\"model\":\"m\",\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"),
		[]byte("data: {\"model\":\"m\",\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":2}}\n\n"),
	), "zstd", 1<<20)
	if !ok {
		t.Fatal("two usage frames must decode complete")
	}
	if u := ParseSSE(dec); u.Prompt != 2 {
		t.Errorf("last usage must win, got %+v", u)
	}

	mixed := append(zstdEncode(t, []byte("data: x\n\n")), zstdEncodeFrames(t, zstdEncoders[2].opts, []byte("data: y\n\n"))...)
	dec, ok, reason = decodeCapturedBody(mixed, "zstd", 1<<20)
	if !ok || reason != "" || !bytes.Contains(dec, []byte("data: x")) || !bytes.Contains(dec, []byte("data: y")) {
		t.Errorf("plain+checksummed frames: ok=%v reason=%q dec=%q", ok, reason, dec)
	}
}

// ------------------------------------------------------------- 3. caps

// Injected small decoded cap: cap-1 / exact cap / cap+1 with a tiny
// zstd blob (no big allocation anywhere).
func TestDecodeZstdDecodedCap(t *testing.T) {
	const cap = 2000
	// decoded smaller than cap → complete
	dec, ok, _ := decodeCapturedBody(zstdEncode(t, []byte(strings.Repeat("a", cap-1))), "zstd", cap)
	if !ok || len(dec) != cap-1 {
		t.Errorf("cap-1: ok=%v len=%d", ok, len(dec))
	}
	// decoded exactly cap → complete
	dec, ok, _ = decodeCapturedBody(zstdEncode(t, []byte(strings.Repeat("a", cap))), "zstd", cap)
	if !ok || len(dec) != cap {
		t.Errorf("exact cap: ok=%v len=%d", ok, len(dec))
	}
	// decoded cap+1 → over-cap: exactly cap bytes, incomplete, same
	// reason wording as gzip/deflate.
	payload := []byte(strings.Repeat("a", cap+1))
	raw := zstdEncode(t, payload)
	if len(raw) >= cap {
		t.Fatalf("blob must stay tiny, got %d bytes", len(raw))
	}
	dec, ok, reason := decodeCapturedBody(raw, "zstd", cap)
	if ok || reason != "decoded body exceeds decoded cap" || len(dec) != cap {
		t.Errorf("cap+1: ok=%v len=%d reason=%q", ok, len(dec), reason)
	}
	if !bytes.HasPrefix(payload, dec) {
		t.Error("over-cap prefix must be the first cap decoded bytes")
	}
	// a multi-frame stream cut by the cap at a frame boundary keeps
	// the capped prefix, incomplete.
	raw = zstdEncodeFrames(t, zstdEncoders[1].opts, []byte(strings.Repeat("a", cap)), []byte("second-frame"))
	dec, ok, reason = decodeCapturedBody(raw, "zstd", cap)
	if ok || len(dec) != cap || reason != "decoded body exceeds decoded cap" {
		t.Errorf("frame boundary: ok=%v len=%d reason=%q", ok, len(dec), reason)
	}
}

// Real 64 MiB decodedCap through the full pipeline: a tiny zstd blob
// that inflates past 64 MiB keeps a decodedCap-byte prefix, warns once
// with the decoded-cap reason, records zero/incomplete usage and keeps
// timings.
func TestRecordingBodyZstdDecodedCapOverflowReal(t *testing.T) {
	logs := captureLogs(t)
	raw := zstdEncode(t, bytes.Repeat([]byte{0}, decodedCap+4096))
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
		encKind:   "zstd",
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
	if !strings.Contains(logs.String(), "zstd response decode incomplete") || !strings.Contains(logs.String(), "partial usage parsing") {
		t.Errorf("decoded-cap warn must use partial wording: %q", logs.String())
	}
}

// -------------------------------------------------------- 4. truncation

// Error mapping at the decode boundary.
func TestDecodeZstdTruncationAndCorruptionMapping(t *testing.T) {
	usage := []byte(`{"model":"m","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := zstdEncodeFrames(t, zstdEncoders[1].opts, usage)

	// empty capture → hard failure like gzip
	if dec, _, _ := decodeCapturedBody(nil, "zstd", 1<<20); dec != nil {
		t.Errorf("empty zstd must hard-fail, got %q", dec)
	}
	// short frame header → truncation with an EMPTY NON-NIL prefix
	for n := 1; n <= 4; n++ {
		dec, ok, reason := decodeCapturedBody(raw[:n], "zstd", 1<<20)
		if dec == nil || ok || reason != "truncated stream header" {
			t.Errorf("short header %d: dec=%v ok=%v reason=%q, want empty retained incomplete", n, dec != nil, ok, reason)
		}
	}
	// cut inside the single block → truncation, nothing decodable:
	// empty non-nil prefix, zero usage
	for n := 5; n < len(raw); n++ {
		dec, ok, reason := decodeCapturedBody(raw[:n], "zstd", 1<<20)
		if dec == nil || ok || reason != "truncated compressed stream" || len(dec) != 0 {
			t.Fatalf("cut at %d/%d: dec=%v ok=%v reason=%q len=%d, want empty truncated prefix", n, len(raw), dec != nil, ok, reason, len(dec))
		}
	}
	// bad magic / not zstd at all / CRC mismatch → hard failure
	badMagic := append([]byte{}, raw...)
	badMagic[0] ^= 0xFF
	badCRC := append([]byte{}, raw...)
	badCRC[len(badCRC)-1] ^= 0xFF
	for _, c := range [][]byte{badMagic, []byte("this is not zstd at all"), badCRC} {
		if dec, ok, reason := decodeCapturedBody(c, "zstd", 1<<20); dec != nil || ok || reason == "" {
			t.Errorf("corrupt stream must hard-fail, got dec=%q ok=%v reason=%q", dec, ok, reason)
		}
	}
	if _, _, reason := decodeCapturedBody(badCRC, "zstd", 1<<20); !strings.Contains(reason, "CRC") {
		t.Errorf("CRC mismatch reason = %q", reason)
	}
	// A checksum-invalid frame AFTER a frame that already carried the
	// usage: the usage frame must NOT be billed as a prefix.
	dec, ok, reason := decodeCapturedBody(append(append([]byte{}, raw...), badCRC...), "zstd", 1<<20)
	if dec != nil || ok || !strings.Contains(reason, "CRC") {
		t.Errorf("usage frame + CRC-bad frame: dec=%q ok=%v reason=%q, want hard failure", dec, ok, reason)
	}
	// Skippable frame (50 2A 4D 18 + size + payload) between two
	// frames is skipped; cut inside it is a truncation with the usage
	// of the first frame retained as a prefix.
	skip := []byte{0x50, 0x2a, 0x4d, 0x18, 4, 0, 0, 0, 1, 2, 3, 4}
	dec, ok, reason = decodeCapturedBody(append(append(append([]byte{}, raw...), skip...), raw...), "zstd", 1<<20)
	if !ok || reason != "" || !bytes.Equal(dec, append(append([]byte{}, usage...), usage...)) {
		t.Errorf("skippable frame: ok=%v reason=%q dec=%q", ok, reason, dec)
	}
	dec, ok, reason = decodeCapturedBody(append(append([]byte{}, raw...), skip[:10]...), "zstd", 1<<20)
	if !bytes.Equal(dec, usage) || ok || reason != "truncated compressed stream" {
		t.Errorf("cut skippable frame: ok=%v reason=%q dec=%q, want usage prefix", ok, reason, dec)
	}
	// Trailing 1–3 bytes: a magic prefix is a cut frame (truncation,
	// usage of the frame kept, incomplete); anything else is garbage
	// (hard failure, nothing billed).
	for _, tail := range [][]byte{{0x28}, {0x28, 0xb5}, {0x28, 0xb5, 0x2f}, {0x50}, {0x5f, 0x2a}, {0x50, 0x2a, 0x4d}} {
		dec, ok, reason = decodeCapturedBody(append(append([]byte{}, raw...), tail...), "zstd", 1<<20)
		if !bytes.Equal(dec, usage) || ok || reason != "truncated compressed stream" {
			t.Errorf("magic tail %x: ok=%v reason=%q dec=%q, want usage prefix", tail, ok, reason, dec)
		}
	}
	for _, tail := range [][]byte{{'x'}, {'x', 'y'}, {'x', 'y', 'z'}, {0x28, 'x'}, {0x28, 0xb5, 'x'}, {0x50, 'x'},
		// mixed families: 28 (zstd) + 2A (skippable), 50 (skippable) + B5 2F (zstd)
		{0x28, 0x2a}, {0x50, 0xb5}, {0x50, 0xb5, 0x2f}, {0x5a, 0xb5}, {0x28, 0xb5, 0x4d}, {0x28, 0xb5, 0x2f, 0x18}} {
		dec, ok, reason = decodeCapturedBody(append(append([]byte{}, raw...), tail...), "zstd", 1<<20)
		if dec != nil || ok || !(strings.Contains(reason, "not a zstd frame") || strings.Contains(reason, "magic number mismatch")) {
			t.Errorf("garbage tail %x: dec=%q ok=%v reason=%q, want hard failure", tail, dec, ok, reason)
		}
	}
	// A four-byte tail that is a complete legal magic IS the start of
	// the next frame, cut right after the magic → truncation.
	for _, tail := range [][]byte{{0x28, 0xb5, 0x2f, 0xfd}, {0x5f, 0x2a, 0x4d, 0x18}} {
		dec, ok, reason = decodeCapturedBody(append(append([]byte{}, raw...), tail...), "zstd", 1<<20)
		if !bytes.Equal(dec, usage) || ok || reason != "truncated compressed stream" {
			t.Errorf("magic-only tail %x: ok=%v reason=%q dec=%q, want usage prefix", tail, ok, reason, dec)
		}
	}

	// Window fixtures. The encoder emits non-single-segment frames with
	// a checksum: magic(4) FHD(1) Window_Descriptor(1) blocks… CRC(4),
	// so a legal frame with any window is magic+FHD+descriptor+rest.
	rest := raw[6:]
	withWindow := func(wd byte) []byte {
		return append(append(append([]byte{}, raw[:5]...), wd), rest...)
	}
	// 0x80 = exponent 16, mantissa 0 → exactly 64 MiB == zstdMaxWindow:
	// accepted and decodes byte-exact.
	dec, ok, reason = decodeCapturedBody(withWindow(0x80), "zstd", 1<<20)
	if !ok || reason != "" || !bytes.Equal(dec, usage) {
		t.Errorf("64 MiB window: ok=%v reason=%q dec=%q", ok, reason, dec)
	}
	// 0x81 = 64 MiB + 1/8 → 72 MiB > zstdMaxWindow: refused up front.
	if dec, ok, reason = decodeCapturedBody(withWindow(0x81), "zstd", 1<<20); dec != nil || ok || reason != "window size exceeded" {
		t.Errorf("72 MiB window: dec=%v ok=%v reason=%q, want nil / window size exceeded", dec != nil, ok, reason)
	}
	// Single-segment frame whose Frame_Content_Size is one byte over
	// zstdMaxWindow: refused at the header (ErrDecoderSizeExceeded).
	singleSegment := func(fcs uint64) []byte {
		out := append([]byte{}, raw[:4]...)
		out = append(out, 0xE4) // FCS_Field_Size=3 (8 bytes) | Single_Segment | Content_Checksum
		var sz [8]byte
		for i := 0; i < 8; i++ {
			sz[i] = byte(fcs >> (8 * i))
		}
		out = append(out, sz[:]...)
		return append(out, rest...)
	}
	if dec, ok, reason = decodeCapturedBody(singleSegment(uint64(decodedCap)+1), "zstd", 1<<20); dec != nil || ok || reason != "decompressed size exceeds configured limit" {
		t.Errorf("single segment over cap: dec=%v ok=%v reason=%q", dec != nil, ok, reason)
	}
	// Single-segment at exactly 64 MiB passes the size check (the body
	// then fails on the content-size mismatch, which proves the limit
	// itself was not hit).
	if _, ok, reason = decodeCapturedBody(singleSegment(uint64(decodedCap)), "zstd", 1<<20); ok || strings.Contains(reason, "exceeds configured limit") || !strings.Contains(reason, "frame size does not match") {
		t.Errorf("single segment at cap: ok=%v reason=%q, want frame size mismatch", ok, reason)
	}
	// A non-zero unknown dictionary ID is refused at the frame header.
	withDict := append(append([]byte{}, raw[:4]...), 0x05, 0x00, 0x99) // checksum | 1-byte dict ID, small window
	withDict = append(withDict, rest...)
	if dec, ok, reason = decodeCapturedBody(withDict, "zstd", 1<<20); dec != nil || ok || !strings.Contains(reason, "dictionary") {
		t.Errorf("unknown dictionary: dec=%v ok=%v reason=%q, want nil / dictionary", dec != nil, ok, reason)
	}
	// Garbage at the start (shorter or longer than the magic) is NOT a
	// cut header: hard failure (a magic prefix would be "truncated").
	for _, g := range [][]byte{[]byte("x"), []byte("xy"), []byte("xyz"), []byte("28 B"), []byte("xyzw")} {
		if dec, ok, reason = decodeCapturedBody(g, "zstd", 1<<20); dec != nil || ok || !(strings.Contains(reason, "not a zstd frame") || strings.Contains(reason, "magic number mismatch")) {
			t.Errorf("garbage %q: dec=%v ok=%v reason=%q, want hard failure", g, dec != nil, ok, reason)
		}
	}
}

// Two-frame stream, the second frame cut mid-flight: the usage of the
// first frame is retained as partial (usage_complete=false), timings
// survive, one "decode incomplete" warning.
func TestProxyZstdSecondFrameTruncated(t *testing.T) {
	logs := captureLogs(t)
	good := "data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\n"
	full := zstdEncodeFrames(t, zstdEncoders[1].opts, []byte(good), []byte("data: [DONE]\n\n"))
	cut := full[:len(full)-5] // damage the second frame's trailer
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "zstd")
		w.Write(cut) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := runProxy(p, "zstd")
	if !bytes.Equal(rec.Body.Bytes(), cut) {
		t.Error("passthrough bytes mutated")
	}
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
	if n := strings.Count(logs.String(), "zstd response decode incomplete"); n != 1 {
		t.Errorf("decode-incomplete warn count = %d, want 1 (logs %q)", n, logs.String())
	}
}

// Single frame cut inside its only block (nothing decodable): zero
// usage, usage_complete=false, at HTTP EOF.
func TestProxyZstdUsageAfterBreak(t *testing.T) {
	logs := captureLogs(t)
	full := zstdEncodeFrames(t, zstdEncoders[1].opts, []byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\n"))
	cut := full[:len(full)/2]
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "zstd")
		w.Write(cut) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	runProxy(p, "zstd")
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].PromptTokens != 0 || rows[0].UsageComplete || rows[0].Model != "" {
		t.Errorf("usage after break must be zero/incomplete, got %+v", rows[0])
	}
	if strings.Count(logs.String(), "decode incomplete") != 1 || strings.Contains(logs.String(), "decode failed") {
		t.Errorf("truncation must warn once as incomplete: %q", logs.String())
	}
}

// HTTP body NOT fully drained (no EOF seen) but the zstd stream is
// complete: usage_complete stays false because sawEOF is false.
func TestRecordingBodyZstdCompleteButNoHTTPEOF(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base.Add(100*time.Millisecond)))
	raw := zstdEncodeFrames(t, zstdEncoders[1].opts, []byte("data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4}}\n\n"))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: raw}, // no io.EOF after the data
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		encKind:   "zstd",
		status:    200,
		startedAt: base,
	}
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

// --------------------------------------------------------- 5. corruption

// Corrupt zstd through the proxy: nothing billed even though a whole
// usage frame decodes before the checksum error, one "decode failed"
// warning, passthrough byte-exact.
func TestProxyCorruptZstdZeroUsage(t *testing.T) {
	validJSON := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := zstdEncodeFrames(t, zstdEncoders[1].opts, validJSON)
	badMagic := append([]byte{}, raw...)
	badMagic[2] ^= 0xFF
	badCRC := append([]byte{}, raw...)
	badCRC[len(badCRC)-1] ^= 0xFF
	garbageTail := append(append([]byte{}, raw...), []byte("garbage-tail")...)
	reservedBit := append([]byte{}, raw...)
	reservedBit[4] |= 0x08 // Reserved_Segment_Size bit in Frame_Header_Descriptor

	cases := []struct {
		name, wantReason string
		body             []byte
	}{
		{"badMagic", "magic number mismatch", badMagic},
		{"notZstd", "magic number mismatch", []byte("this is not zstd at all")},
		{"crcMismatch", "CRC check failed", badCRC},
		{"garbageTail", "magic number mismatch", garbageTail},
		{"reservedBit", "reserved bit set", reservedBit},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLogs(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "zstd")
				w.Write(c.body) //nolint:errcheck
			}))
			defer up.Close()
			p, st := newTestProxy(t, up)
			rec := runProxy(p, "zstd")
			if !bytes.Equal(rec.Body.Bytes(), c.body) || rec.Code != 200 || rec.Header().Get("Content-Encoding") != "zstd" {
				t.Error("passthrough affected by corruption")
			}
			waitForRows(t, st, 1)
			rows, _ := st.Recent(1)
			if rows[0].PromptTokens != 0 || rows[0].UsageComplete || rows[0].Model != "" {
				t.Errorf("corrupt stream must record zero usage, got %+v", rows[0])
			}
			if n := strings.Count(logs.String(), "zstd response decode failed"); n != 1 {
				t.Errorf("decode-failed warn count = %d, want 1 (logs %q)", n, logs.String())
			}
			if !strings.Contains(logs.String(), c.wantReason) {
				t.Errorf("warn reason must mention %q: %q", c.wantReason, logs.String())
			}
			if strings.Contains(logs.String(), "partial usage parsing") {
				t.Errorf("hard failure must not be reported as partial: %q", logs.String())
			}
		})
	}
}

// ----------------------------------------------- 6. normalization, passthrough

// Mixed-case/whitespace header " ZStd " is metered (normalized) and
// does not warn; the header value itself is relayed verbatim.
func TestProxyZstdHeaderNormalization(t *testing.T) {
	logs := captureLogs(t)
	body := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := zstdEncode(t, body)
	var upstreamAcceptEncoding []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAcceptEncoding = r.Header.Values("Accept-Encoding")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Add("Content-Encoding", " ZStd ")
		w.Write(raw) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := runProxy(p, "zstd")
	if len(upstreamAcceptEncoding) != 1 || upstreamAcceptEncoding[0] != "zstd" {
		t.Errorf("upstream Accept-Encoding = %q, want the client's raw [zstd]", upstreamAcceptEncoding)
	}
	// net/http trims the surrounding whitespace on the wire; the
	// token's own case must be relayed untouched and the request's
	// Accept-Encoding must reach the upstream unchanged.
	if got := rec.Header().Get("Content-Encoding"); got != "ZStd" || !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Errorf("header/bytes must be relayed verbatim: %q", got)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].PromptTokens != 800 || !rows[0].UsageComplete {
		t.Errorf("normalized zstd must be metered, got %+v", rows[0])
	}
	if s := logs.String(); strings.Contains(s, "unsupported") || strings.Contains(s, "decode") {
		t.Errorf("mixed-case zstd must not warn: %q", s)
	}
}

// Upstream streams ONE zstd frame in two flushed chunks (Flush, then
// Close): the client must receive byte-identical output with
// Content-Encoding preserved and the first chunk before the second is
// sent; the concatenated chunks decode to the complete stream and are
// fully metered.
func TestProxyZstdSSEByteExactStreaming(t *testing.T) {
	var full bytes.Buffer
	zw, err := zstd.NewWriter(&full)
	if err != nil {
		t.Fatal(err)
	}
	mark := func() int { return full.Len() }
	if _, err := zw.Write([]byte("data: {\"delta\":\"hello\"}\n\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Flush(); err != nil {
		t.Fatal(err)
	}
	n := mark()
	if _, err := zw.Write([]byte("data: {\"delta\":\"world\"}\n\ndata: {\"id\":\"c1\",\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\ndata: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	part1, part2 := full.Bytes()[:n], full.Bytes()[n:]

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "zstd")
		w.Write(part1) //nolint:errcheck
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Write(part2) //nolint:errcheck
		w.(http.Flusher).Flush()
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	px := httptest.NewServer(p.Handler())
	defer px.Close()

	// A buffering regression would otherwise hang the suite: bound
	// every client wait and always let the upstream handler finish.
	client := &http.Client{Timeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", px.URL+"/v1/chat/completions", nil)
	req.Header.Set("Accept-Encoding", "zstd")
	resp, err := client.Do(req)
	if err != nil {
		releaseUpstream()
		t.Fatal(err)
	}
	defer resp.Body.Close()
	defer releaseUpstream()
	if resp.Header.Get("Content-Encoding") != "zstd" {
		t.Fatalf("Content-Encoding = %q, want zstd", resp.Header.Get("Content-Encoding"))
	}
	head := make([]byte, len(part1))
	if _, err := io.ReadFull(resp.Body, head); err != nil {
		t.Fatalf("first flushed chunk not delivered promptly: %v", err)
	}
	if !bytes.Equal(head, part1) {
		t.Error("first chunk bytes differ")
	}
	releaseUpstream()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("second chunk: %v", err)
	}
	if !bytes.Equal(rest, part2) {
		t.Error("second chunk bytes differ")
	}
	if !bytes.Equal(append(append([]byte{}, head...), rest...), full.Bytes()) {
		t.Error("full stream not byte-exact")
	}
	// the first flushed chunk alone is a valid INCOMPLETE frame prefix
	dec, ok, reason := decodeCapturedBody(part1, "zstd", 1<<20)
	if ok || reason != "truncated compressed stream" || string(dec) != "data: {\"delta\":\"hello\"}\n\n" {
		t.Errorf("flushed prefix: ok=%v reason=%q dec=%q", ok, reason, dec)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if !rows[0].UsageComplete || rows[0].TTFTMs == nil || rows[0].PromptTokens != 800 || rows[0].CompletionTokens != 220 {
		t.Errorf("streamed zstd must be fully metered, got %+v", rows[0])
	}
}

// ------------------------------------------------- 7. work budget, verdicts

// zstdTruncationVerdict decision table at the decode boundary.
func TestZstdTruncationVerdict(t *testing.T) {
	usage := []byte(`{"model":"m","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := zstdEncodeFrames(t, zstdEncoders[1].opts, usage)
	ueof := io.ErrUnexpectedEOF

	// The decoder asks for bytes the input does not have and the input
	// ends inside the frame → truncation.
	tr := newZstdTracker(raw[:len(raw)/2], func() int64 { return 1 << 20 })
	io.Copy(io.Discard, io.LimitReader(tr, 1<<20)) //nolint:errcheck // consumes everything (short read)
	if !tr.short {
		t.Fatal("tracker must record the short read")
	}
	if msg := zstdTruncationVerdict(tr, raw[:len(raw)/2], ueof); msg != "" {
		t.Errorf("cut inside frame must be truncation, got %q", msg)
	}
	// Input ends at a frame boundary under a magic prefix → truncation.
	for _, tail := range [][]byte{{0x28}, {0x28, 0xb5}, {0x5f, 0x2a, 0x4d}} {
		tailed := append(append([]byte{}, raw...), tail...)
		tr = newZstdTracker(tailed, func() int64 { return 1 << 20 })
		io.Copy(io.Discard, tr) //nolint:errcheck
		if msg := zstdTruncationVerdict(tr, tailed, ueof); msg != "" {
			t.Errorf("magic tail %x must be truncation, got %q", tail, msg)
		}
	}
	// Mixed-family tails are garbage, not a cut frame.
	for _, tail := range [][]byte{{0x28, 0x2a}, {0x50, 0xb5}, {0x50, 0xb5, 0x2f}, {0x28, 0xb5, 0x4d}} {
		tailed := append(append([]byte{}, raw...), tail...)
		tr = newZstdTracker(tailed, func() int64 { return 1 << 20 })
		io.Copy(io.Discard, tr) //nolint:errcheck
		if msg := zstdTruncationVerdict(tr, tailed, ueof); !strings.Contains(msg, "not a zstd frame") {
			t.Errorf("mixed tail %x must hard-fail, got %q", tail, msg)
		}
	}
	// A work limit that fired is reported first, whatever error the
	// library re-labelled it to and whether or not a short read was
	// seen (bytebuf.skipN turns the budget error into ErrUnexpectedEOF
	// without a short read).
	tr = newZstdTracker(raw, func() int64 { return 2 })
	buf := make([]byte, 4)
	for i := 0; i < 3; i++ {
		tr.Read(buf) //nolint:errcheck // third read is refused
	}
	if tr.halted == "" || tr.short {
		t.Fatalf("tracker must halt on the budget without a short read: halted=%q short=%v", tr.halted, tr.short)
	}
	if msg := zstdTruncationVerdict(tr, raw, ueof); !strings.Contains(msg, "work budget") {
		t.Errorf("halted tracker must report the budget, got %q", msg)
	}
	tr = newZstdTracker(raw, func() int64 { return 1 << 30 })
	for i := 0; i <= zstdMaxIdleReads; i++ {
		buf := make([]byte, 1)
		tr.Read(buf)    //nolint:errcheck
		tr.idle = i + 1 // keep the zero-output window from resetting
	}
	if tr.halted != errZstdIdleReads.Error() {
		t.Errorf("idle limit: halted=%q", tr.halted)
	}
	if _, err := tr.Read(buf); err == nil {
		t.Error("a halted tracker must refuse further reads")
	}
	// Same short read, but the bytes after the complete frame are
	// garbage → hard failure (M2).
	tail := append(append([]byte{}, raw...), 'x', 'y', 'z')
	tr = newZstdTracker(tail, func() int64 { return 1 << 20 })
	io.Copy(io.Discard, tr) //nolint:errcheck
	if msg := zstdTruncationVerdict(tr, tail, ueof); !strings.Contains(msg, "not a zstd frame") {
		t.Errorf("garbage tail must hard-fail, got %q", msg)
	}
	// io.ErrUnexpectedEOF with NO short read: the library overran a
	// block it had completely read → malformed, nothing billed (M1).
	tr = newZstdTracker(raw, func() int64 { return 1 << 20 })
	if msg := zstdTruncationVerdict(tr, raw, ueof); !strings.HasPrefix(msg, "malformed zstd block") {
		t.Errorf("overrun without short read must hard-fail, got %q", msg)
	}
	// Even with a short read somewhere earlier, a capture that is a
	// garbage stream from the first byte hard-fails.
	for _, g := range [][]byte{[]byte("x"), []byte("xy"), []byte("xyz")} {
		tr = newZstdTracker(g, func() int64 { return 1 << 20 })
		io.Copy(io.Discard, tr) //nolint:errcheck
		if msg := zstdTruncationVerdict(tr, g, ueof); !strings.Contains(msg, "not a zstd frame") {
			t.Errorf("garbage start %q must hard-fail, got %q", g, msg)
		}
	}
}

// Empty frames produce no output, so decodedCap never trips; the
// compressed-side work limits stop the decode with a hard failure in
// bounded time and nothing is billed. (Known v1.20.5 behaviour: every
// skippable frame is println'ed by the library; the test output shows
// those lines, the application log does not.)
func TestDecodeZstdEmptyFrameWorkBudget(t *testing.T) {
	empty := zstdEncode(t, nil)
	var many bytes.Buffer
	const frames = 400000 // 9 bytes each = 3.6 MB, well under captureCap
	for i := 0; i < frames; i++ {
		many.Write(empty) //nolint:errcheck
	}
	start := time.Now()
	dec, ok, reason := decodeCapturedBody(many.Bytes(), "zstd", 1<<20)
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("work limits must stop the decode quickly, took %v", el)
	}
	if dec != nil || ok || !strings.Contains(reason, "work budget") && !strings.Contains(reason, "zero-output") {
		t.Errorf("empty-frame flood: dec=%v ok=%v reason=%q, want nil / work budget", dec != nil, ok, reason)
	}
	// Skippable frames are the other zero-output shape.
	var skippable bytes.Buffer
	skip := []byte{0x50, 0x2a, 0x4d, 0x18, 4, 0, 0, 0, 1, 2, 3, 4}
	for i := 0; i < 400000; i++ {
		skippable.Write(skip) //nolint:errcheck
	}
	start = time.Now()
	dec, ok, reason = decodeCapturedBody(skippable.Bytes(), "zstd", 1<<20)
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("work limits must stop the decode quickly, took %v", el)
	}
	if dec != nil || ok || !strings.Contains(reason, "work budget") && !strings.Contains(reason, "zero-output") {
		t.Errorf("skippable-frame flood: dec=%v ok=%v reason=%q, want nil / work budget", dec != nil, ok, reason)
	}

	usage := []byte(`{"model":"m","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	usageFrame := zstdEncodeFrames(t, zstdEncoders[1].opts, usage)
	// A tiny first frame keeps the total budget (base + 4×decoded)
	// below zstdMaxIdleReads, so the budget is the limit that fires.
	tiny := zstdEncodeFrames(t, zstdEncoders[1].opts, []byte("abcd"))

	// The consecutive zero-output limit inherits NO credit from earlier
	// output: a meaningful usage prefix followed by a stretch of empty
	// frames is a hard failure with the zero-output reason, long before
	// the total budget (65536 + 4×len(usage)) could be exhausted.
	body := append(append([]byte{}, usageFrame...), bytes.Repeat(empty, 2000)...)
	start = time.Now()
	dec, ok, reason = decodeZstdStream(body, 1<<20, zstdBaseReads)
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("idle limit must stop the decode quickly, took %v", el)
	}
	if dec != nil || ok || !strings.Contains(reason, "zero-output") {
		t.Errorf("usage prefix + empty-frame stretch: dec=%q ok=%v reason=%q, want nil / zero-output", dec, ok, reason)
	}

	// The total budget: the same shape with the skippable-frame stretch,
	// where the library skips through the payload with io.CopyN (bytebuf
	// skipN) — a refused read there is re-labelled io.ErrUnexpectedEOF by
	// the library, and the budget reason must still win.
	bigSkip := []byte{0x50, 0x2a, 0x4d, 0x18, 0, 1, 0, 0} // 256 bytes of payload
	bigSkip = append(bigSkip, bytes.Repeat([]byte{7}, 256)...)
	body = append(append([]byte{}, tiny...), bytes.Repeat(bigSkip, 2000)...)
	// baseReads 50 (+16 for the four decoded bytes) < zstdMaxIdleReads:
	// the budget, not the idle limit, is the limit that fires inside
	// the skipped payload.
	dec, ok, reason = decodeZstdStream(body, 1<<20, 50)
	if dec != nil || ok || !strings.Contains(reason, "work budget") {
		t.Errorf("budget inside skipped payload: dec=%q ok=%v reason=%q, want nil / work budget", dec, ok, reason)
	}
	// And the same for empty frames with the idle limit out of the way:
	// the budget alone stops a long run of one-block frames.
	body = append(append([]byte{}, tiny...), bytes.Repeat(empty, 2000)...)
	dec, ok, reason = decodeZstdStream(body, 1<<20, 50)
	if dec != nil || ok || !strings.Contains(reason, "work budget") {
		t.Errorf("budget on empty frames: dec=%q ok=%v reason=%q, want nil / work budget", dec, ok, reason)
	}
	// Exactly budget reads are allowed, budget+1 is not (no extra read).
	tr := newZstdTracker(usageFrame, func() int64 { return 3 })
	buf := make([]byte, 1)
	for i := 0; i < 3; i++ {
		if _, err := tr.Read(buf); err != nil {
			t.Fatalf("read %d within budget refused: %v", i, err)
		}
	}
	if _, err := tr.Read(buf); err == nil || tr.halted == "" {
		t.Errorf("read past budget must be refused: err=%v halted=%q", err, tr.halted)
	}

	// A legitimate stream of ≥20k real wire-format events stays
	// complete and byte-exact: one small frame per SSE event, with
	// flushed multi-block frames, empty frames and skippable frames
	// interleaved — the way a streaming encoder with Flush() and a
	// proxy that prepends skippable metadata would shape it.
	zw, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer zw.Close()
	var legit, want bytes.Buffer
	for i := 0; i < 20000; i++ {
		event := fmt.Sprintf("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"tok-%d\",\"item_id\":\"msg_1\"}\n\n", i)
		want.WriteString(event)
		legit.Write(zw.EncodeAll([]byte(event), nil)) //nolint:errcheck // one frame per event
		switch {
		case i%97 == 0: // empty frame (encoder flush with nothing buffered)
			legit.Write(empty)
		case i%101 == 0: // skippable frame with metadata
			legit.Write(skip)
		case i%500 == 0: // a larger multi-block frame
			big := strings.Repeat(fmt.Sprintf("data: {\"i\":%d}\n\n", i), 20000)
			want.WriteString(big)
			legit.Write(zw.EncodeAll([]byte(big), nil)) //nolint:errcheck
		}
	}
	dec, ok, reason = decodeCapturedBody(legit.Bytes(), "zstd", decodedCap)
	if !ok || reason != "" || !bytes.Equal(dec, want.Bytes()) {
		t.Errorf("20k real events: ok=%v reason=%q len=%d want %d equal=%v", ok, reason, len(dec), want.Len(), bytes.Equal(dec, want.Bytes()))
	}
}

// gzip/deflate keep their pre-zstd read semantics: once decodedCap+1
// bytes are out the stream is not read further, so a corrupt trailer
// behind an over-cap body never turns the over-cap prefix into a hard
// failure. zstd must behave the same at its cap.
func TestDecodeOverCapBadTrailerKeepsPrefix(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1 KiB, cap 600
	cap := 600
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(payload) //nolint:errcheck
	zw.Close()        //nolint:errcheck
	gzipBad := gz.Bytes()
	gzipBad[len(gzipBad)-8] ^= 0xFF // CRC32 in the trailer

	var zl bytes.Buffer
	dw := zlib.NewWriter(&zl)
	dw.Write(payload) //nolint:errcheck
	dw.Close()        //nolint:errcheck
	deflateBad := zl.Bytes()
	deflateBad[len(deflateBad)-4] ^= 0xFF // Adler-32

	zstdGood := zstdEncodeFrames(t, zstdEncoders[1].opts, payload) // CRC frame
	zstdBad := append([]byte{}, zstdGood...)
	zstdBad[len(zstdBad)-1] ^= 0xFF
	// zstd: a good over-cap frame followed by a CRC-bad frame. (The
	// library verifies a block's CRC before handing the block over, so
	// a single frame whose only block fails CRC yields nothing at all —
	// hard failure, the conservative path; see decodeZstdStream.)
	zstdTailBad := append(append([]byte{}, zstdGood...), zstdBad...)

	for _, c := range []struct {
		name, enc string
		raw       []byte
	}{
		{"gzip", "gzip", gzipBad}, {"deflate", "deflate", deflateBad}, {"zstd", "zstd", zstdTailBad},
	} {
		dec, ok, reason := decodeCapturedBody(c.raw, c.enc, cap)
		if dec == nil || ok || reason != "decoded body exceeds decoded cap" || !bytes.Equal(dec, payload[:cap]) {
			t.Errorf("%s over cap + bad trailer: dec=%v(len %d) ok=%v reason=%q, want %d-byte prefix / over cap", c.name, dec != nil, len(dec), ok, reason, cap)
		}
	}
	// Control: the same corrupt trailers under the cap are hard failures.
	for _, c := range []struct {
		name, enc string
		raw       []byte
	}{
		{"gzip", "gzip", gzipBad}, {"deflate", "deflate", deflateBad}, {"zstd", "zstd", zstdBad},
	} {
		if dec, ok, reason := decodeCapturedBody(c.raw, c.enc, 1<<20); dec != nil || ok || reason == "" {
			t.Errorf("%s bad trailer under cap: dec=%v ok=%v reason=%q, want hard failure", c.name, dec != nil, ok, reason)
		}
	}
	// Regression for the 32 KiB over-read: exactly cap+2 decoded bytes in
	// a good frame, then a CRC-bad frame — the read slice is bounded by
	// the remaining cap+1, so the second frame is never consumed and
	// the cap prefix wins.
	zstd2 := zstdEncodeFrames(t, zstdEncoders[1].opts, payload[:cap+2], zstdBad)
	if dec, ok, reason := decodeCapturedBody(zstd2, "zstd", cap); dec == nil || ok || reason != "decoded body exceeds decoded cap" || !bytes.Equal(dec, payload[:cap]) {
		t.Errorf("zstd cap+2 + bad next frame: dec=%v ok=%v reason=%q", dec != nil, ok, reason)
	}
	// Single CRC-failed block: the library withholds the block's
	// output, so nothing is decodable — hard failure, nothing billed.
	if dec, ok, reason := decodeCapturedBody(zstdBad, "zstd", cap); dec != nil || ok || !strings.Contains(reason, "CRC") {
		t.Errorf("zstd single frame bad CRC over cap: dec=%v ok=%v reason=%q, want nil / CRC", dec != nil, ok, reason)
	}
}

// zstdMagicPrefix picks ONE family by byte 0; a prefix mixing the
// Zstandard and skippable magics is not a frame start.
func TestZstdMagicPrefixFamilies(t *testing.T) {
	for _, ok := range [][]byte{{0x28}, {0x28, 0xb5}, {0x28, 0xb5, 0x2f}, {0x28, 0xb5, 0x2f, 0xfd},
		{0x50}, {0x5f}, {0x5a, 0x2a}, {0x50, 0x2a, 0x4d}, {0x50, 0x2a, 0x4d, 0x18}} {
		if !zstdMagicPrefix(ok) {
			t.Errorf("%x is a legal magic prefix", ok)
		}
	}
	for _, bad := range [][]byte{{0x29}, {0x4f}, {0x60}, {0x28, 0x2a}, {0x28, 0xb5, 0x4d}, {0x50, 0xb5}, {0x50, 0xb5, 0x2f}, {0x50, 0x2a, 0x2f},
		{0x50, 0x2a, 0x4d, 0x18, 0x28}, {0x28, 0xb5, 0x2f, 0xfd, 0x00}} {
		if zstdMagicPrefix(bad) {
			t.Errorf("%x must not be a magic prefix", bad)
		}
	}
}

// zstdFrameEnd must not overflow on a skippable frame whose size field
// is near 1<<32 (int wrap on 32-bit platforms → negative offset →
// panic); it reports a cut frame instead.
func TestZstdFrameEndSkippableSizeOverflow(t *testing.T) {
	usage := []byte(`{"model":"m","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	raw := zstdEncodeFrames(t, zstdEncoders[1].opts, usage)
	for _, size := range [][]byte{{0xff, 0xff, 0xff, 0xff}, {0xf8, 0xff, 0xff, 0xff}, {0x00, 0x00, 0x00, 0x80}, {0x10, 0x00, 0x00, 0x00}} {
		skip := append([]byte{0x50, 0x2a, 0x4d, 0x18}, size...)
		skip = append(skip, 1, 2, 3)
		body := append(append([]byte{}, raw...), skip...)
		off, okFrame := zstdFrameEnd(body)
		if !okFrame || off != len(raw) {
			t.Errorf("size %x: off=%d ok=%v, want %d / true", size, off, okFrame, len(raw))
		}
		dec, ok, reason := decodeCapturedBody(body, "zstd", 1<<20)
		if !bytes.Equal(dec, usage) || ok || reason != "truncated compressed stream" {
			t.Errorf("size %x: dec=%q ok=%v reason=%q, want usage prefix / truncated", size, dec, ok, reason)
		}
	}
}

// Mixed-family and garbage tails behind a realistic multi-frame body
// (usage frame, data frame, RLE frame, skippable frame) are hard
// failures; a legal magic prefix of either family is a cut frame.
func TestDecodeZstdTailsAfterRealFrames(t *testing.T) {
	usage := []byte("data: {\"model\":\"example-model-3\",\"usage\":{\"prompt_tokens\":800,\"completion_tokens\":220}}\n\n")
	body := zstdEncodeFrames(t, zstdEncoders[1].opts, usage, []byte("data: [DONE]\n\n"))
	// RLE frame: magic, FHD 0x00 (no checksum, no FCS, window descriptor), window 1 KiB,
	// one last RLE block of 3 × 'A' (header: last=1 type=1 size=3 → 0x1B 00 00).
	body = append(body, 0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x00, 0x1b, 0x00, 0x00, 'A')
	body = append(body, 0x50, 0x2a, 0x4d, 0x18, 2, 0, 0, 0, 0xbe, 0xef)
	want := append(append([]byte{}, usage...), []byte("data: [DONE]\n\nAAA")...)
	if dec, ok, reason := decodeCapturedBody(body, "zstd", 1<<20); !ok || reason != "" || string(dec) != string(want) {
		t.Fatalf("base body: ok=%v reason=%q dec=%q", ok, reason, dec)
	}
	for _, tail := range [][]byte{{0x28, 0x2a}, {0x50, 0xb5}, {0x50, 0xb5, 0x2f}, {0x5a, 0xb5, 0x2f}, {0x28, 0xb5, 0x4d}, {'x', 'y', 'z'}} {
		dec, ok, reason := decodeCapturedBody(append(append([]byte{}, body...), tail...), "zstd", 1<<20)
		if dec != nil || ok || !strings.Contains(reason, "not a zstd frame") {
			t.Errorf("tail %x: dec=%v ok=%v reason=%q, want hard failure", tail, dec != nil, ok, reason)
		}
	}
	for _, tail := range [][]byte{{0x28}, {0x28, 0xb5}, {0x28, 0xb5, 0x2f}, {0x50}, {0x5f, 0x2a}, {0x50, 0x2a, 0x4d}} {
		dec, ok, reason := decodeCapturedBody(append(append([]byte{}, body...), tail...), "zstd", 1<<20)
		if !bytes.Equal(dec, want) || ok || reason != "truncated compressed stream" {
			t.Errorf("magic tail %x: ok=%v reason=%q dec=%q, want prefix kept / truncated", tail, ok, reason, dec)
		}
	}
	// Through the proxy: a mixed tail bills nothing; a magic tail keeps
	// the usage incomplete.
	for _, c := range []struct {
		tail     []byte
		billed   bool
		complete bool
	}{
		{[]byte{0x28, 0x2a}, false, false},
		{[]byte{0x50, 0xb5, 0x2f}, false, false},
		{[]byte{0x5f, 0x2a}, true, false},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "zstd")
			w.Write(append(append([]byte{}, body...), c.tail...)) //nolint:errcheck
		}))
		p, st := newTestProxy(t, up)
		rec := runProxy(p, "zstd")
		if !bytes.Equal(rec.Body.Bytes(), append(append([]byte{}, body...), c.tail...)) {
			t.Errorf("tail %x: passthrough mutated", c.tail)
		}
		waitForRows(t, st, 1)
		rows, _ := st.Recent(1)
		if (rows[0].PromptTokens == 800) != c.billed || rows[0].UsageComplete != c.complete {
			t.Errorf("tail %x: row %+v, want billed=%v complete=%v", c.tail, rows[0], c.billed, c.complete)
		}
		p.Close()
		up.Close()
	}
}

// The budget is enforced through the proxy too: a flood of empty
// frames behind one usage frame records zero usage with one explicit
// "decode failed" warning and passthrough byte-exact.
func TestProxyZstdEmptyFrameFloodZeroUsage(t *testing.T) {
	logs := captureLogs(t)
	usage := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)
	body := zstdEncodeFrames(t, zstdEncoders[1].opts, usage)
	empty := zstdEncode(t, nil)
	for i := 0; i < 100000; i++ {
		body = append(body, empty...)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "zstd")
		w.Write(body) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := runProxy(p, "zstd")
	if !bytes.Equal(rec.Body.Bytes(), body) || rec.Header().Get("Content-Encoding") != "zstd" {
		t.Error("passthrough bytes/header mutated")
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].PromptTokens != 0 || rows[0].UsageComplete || rows[0].Model != "" {
		t.Errorf("flood must record zero usage, got %+v", rows[0])
	}
	if n := strings.Count(logs.String(), "zstd response decode failed"); n != 1 || !(strings.Contains(logs.String(), "work budget") || strings.Contains(logs.String(), "zero-output")) {
		t.Errorf("want one decode-failed warn naming a work limit: %q", logs.String())
	}
}
