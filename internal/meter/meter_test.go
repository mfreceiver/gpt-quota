package meter

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

const sseResponses = `event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"hi"}

event: response.completed
data: {"type":"response.completed","response":{"id":"r1","model":"example-model-4-alpha","usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":300},"output_tokens":450}}}

data: [DONE]

`

const sseChat = `data: {"id":"c1","model":"example-model-3","choices":[{"delta":{"content":"he"}}]}

data: {"id":"c1","model":"example-model-3","choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":800,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens":220}}

data: [DONE]

`

func TestParseSSEResponsesProtocol(t *testing.T) {
	u := ParseSSE([]byte(sseResponses))
	if u == nil {
		t.Fatal("no usage parsed")
	}
	if u.Model != "example-model-4-alpha" || u.Prompt != 1200 || u.Cached != 300 || u.Completion != 450 {
		t.Errorf("usage = %+v", u)
	}
}

func TestParseSSEChatProtocol(t *testing.T) {
	u := ParseSSE([]byte(sseChat))
	if u == nil {
		t.Fatal("no usage parsed")
	}
	if u.Model != "example-model-3" || u.Prompt != 800 || u.Cached != 100 || u.Completion != 220 {
		t.Errorf("usage = %+v", u)
	}
}

func TestParseSSECutStream(t *testing.T) {
	// stream ends before response.completed / terminal usage
	cut := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"
	if u := ParseSSE([]byte(cut)); u != nil {
		t.Errorf("partial stream yielded usage: %+v", u)
	}
}

func TestParseBodyNonStream(t *testing.T) {
	u := ParseBody([]byte(`{"id":"c2","model":"example-model-2","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":25,"prompt_tokens_details":{"cached_tokens":10}}}`))
	if u == nil || u.Model != "example-model-2" || u.Prompt != 50 || u.Completion != 25 || u.Cached != 10 {
		t.Errorf("usage = %+v", u)
	}
}

func TestProxyPassthroughNoMutation(t *testing.T) {
	var gotPath, gotQuery, gotMethod, gotHost, gotAuth, gotCT string
	var gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotMethod, gotHost, gotAuth = r.URL.Path, r.URL.RawQuery, r.Method, r.Host, r.Header.Get("Authorization")
		gotCT = r.Header.Get("X-Custom")
		buf := make([]byte, 64)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(207)
		w.Write([]byte(`{"ok":true}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)

	req := httptest.NewRequest("POST", "http://sidecar/v1/chat/completions?stream=true", strings.NewReader(`{"a":1}`))
	req.Header.Set("Authorization", "Bearer sk-test")
	req.Header.Set("X-Custom", "keepme")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)

	if rec.Code != 207 {
		t.Errorf("status = %d, want passthrough 207", rec.Code)
	}
	if rec.Header().Get("X-Upstream") != "yes" {
		t.Error("upstream response headers not passed through")
	}
	if gotPath != "/v1/chat/completions" || gotQuery != "stream=true" || gotMethod != "POST" {
		t.Errorf("request mutated: %s %s?%s", gotMethod, gotPath, gotQuery)
	}
	if gotHost == "" || strings.Contains(gotHost, "sidecar") {
		t.Errorf("Host not rewritten to upstream: %q", gotHost)
	}
	if gotAuth != "Bearer sk-test" || gotCT != "keepme" {
		t.Errorf("headers dropped: auth=%q custom=%q", gotAuth, gotCT)
	}
	if strings.TrimSpace(gotBody) != `{"a":1}` {
		t.Errorf("body mutated: %q", gotBody)
	}
}

func TestProxyStreamingUnbufferedAndRecords(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, sseResponses)
		fl.Flush()
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/responses", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "response.completed") || !strings.Contains(body, "[DONE]") {
		t.Errorf("stream body not fully passed through: %q", body)
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	r := rows[0]
	// example-model-4-alpha: expected cost is prices.CostMicroUSD over the
	// seed entry (prompt 1200 with 300 cached, completion 450).
	want := prices.CostMicroUSD(p.Prices.PriceFor("example-model-4-alpha"), 1200, 300, 450)
	if r.Model != "example-model-4-alpha" || r.PromptTokens != 1200 || r.CachedTokens != 300 || r.CompletionTokens != 450 {
		t.Errorf("recorded row = %+v", r)
	}
	if r.CostMicro != want {
		t.Errorf("cost = %d, want %d", r.CostMicro, want)
	}
	if !r.UsageComplete {
		t.Error("complete stream should record usage_complete=true")
	}
}

func TestProxyPartialStreamOnDisconnect(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		w.(http.Flusher).Flush()
		// connection ends without response.completed
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/responses", nil))
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].UsageComplete {
		t.Error("cut stream must record usage_complete=false")
	}
	// 截断流仍有真实的首/末 chunk 时间：ttft 与 gen 均非 NULL。
	if rows[0].TTFTMs == nil {
		t.Error("cut stream must record non-NULL ttft_ms")
	}
	if rows[0].GenMs == nil {
		t.Error("cut stream must record non-NULL gen_ms")
	}
}

func TestParseSSEChatUsageNullKeepsPriorUsage(t *testing.T) {
	// chat terminal frame with "usage":null must not produce a zero Usage
	// (which would be treated as a valid terminal state) nor overwrite an
	// earlier valid usage.
	s := `data: {"id":"c1","model":"example-model-3","choices":[{"delta":{"content":"he"}}],"usage":{"prompt_tokens":800,"completion_tokens":220}}

data: {"id":"c1","model":"example-model-3","choices":[{"finish_reason":"stop"}],"usage":null}

data: [DONE]

`
	u := ParseSSE([]byte(s))
	if u == nil {
		t.Fatal("usage:null frame must not discard the earlier valid usage")
	}
	if u.Prompt != 800 || u.Completion != 220 {
		t.Errorf("usage = %+v, want earlier frame's 800/220", u)
	}
}

func TestParseSSEChatUsageNullOnlyNoUsage(t *testing.T) {
	s := `data: {"id":"c1","model":"example-model-3","choices":[{"finish_reason":"stop"}],"usage":null}

data: [DONE]

`
	if u := ParseSSE([]byte(s)); u != nil {
		t.Errorf("usage:null-only stream must yield nil, got %+v", u)
	}
}

func TestProxyChatUsageNullNotComplete(t *testing.T) {
	// end-to-end: a chat stream whose terminal frame has usage:null must
	// record usage_complete=false (no terminal usage was actually seen).
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"example-model-3\",\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":null}\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].UsageComplete {
		t.Error("usage:null terminal frame must not set usage_complete=true")
	}
	if rows[0].Model != "" || rows[0].PromptTokens != 0 {
		t.Errorf("usage:null must record zero usage, got %+v", rows[0])
	}
}

func TestProxySwitchingProtocolsNotWrappedOrMetered(t *testing.T) {
	// 101 Switching Protocols: the body is a hijacked duplex connection.
	// The proxy must not wrap it in recordingBody (io.ReadCloser only) —
	// it must pass the upgraded connection through and record nothing.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream test server cannot hijack")
			return
		}
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		w.WriteHeader(http.StatusSwitchingProtocols)
		conn, buf, _ := hj.Hijack()
		defer conn.Close()
		buf.WriteString("upgraded-payload")
		buf.Flush()
	}))
	defer up.Close()
	proxy, st := newTestProxy(t, up)
	px := httptest.NewServer(proxy.Handler())
	defer px.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(px.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /v1/realtime HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", strings.TrimPrefix(px.URL, "http://"))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	payload, _ := io.ReadAll(br)
	if string(payload) != "upgraded-payload" {
		t.Errorf("upgraded body not passed through: %q", payload)
	}
	// no metering row may be recorded for an upgrade response
	if a, err := st.Aggregate(time.Time{}); err != nil || a.Count != 0 {
		t.Errorf("upgrade response must not be metered, got count=%d err=%v", a.Count, err)
	}
}

func TestProxyUpstreamErrorFailClosed(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom") // force proxy error handler via connection reset
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "upstream unavailable") {
		t.Errorf("body = %q", rec.Body.String())
	}
}

func TestProxyNonV1NotFound(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://x/admin/keys", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestProxyNonStreamJSONRecords(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"c2","model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220,"prompt_tokens_details":{"cached_tokens":100}}}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
	if !strings.Contains(rec.Body.String(), "prompt_tokens") {
		t.Errorf("json body not passed through: %q", rec.Body.String())
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-model-3" || rows[0].PromptTokens != 800 || !rows[0].UsageComplete {
		t.Errorf("recorded row = %+v", rows[0])
	}
}

func TestParseSSEBigFrame(t *testing.T) {
	// a usage frame bigger than the default 64KB scanner buffer must still parse
	big := strings.Repeat("x", 300*1024)
	frame := fmt.Sprintf(`data: {"type":"response.completed","response":{"model":"example-model-4-gamma","usage":{"input_tokens":1,"output_tokens":2},"big":"%s"}}`, big)
	if u := ParseSSE([]byte(frame + "\n\ndata: [DONE]\n\n")); u == nil || u.Model != "example-model-4-gamma" {
		t.Fatal("large frame usage not parsed")
	}
}

func TestProxyGzipJSONRecords(t *testing.T) {
	// A response still carrying Content-Encoding: gzip is now metered:
	// the compressed bytes are captured, decoded in finish() and parsed.
	// Passthrough stays byte-exact and Content-Encoding is preserved.
	// No skip warning may be logged on the success path.
	var logs syncBuf
	log.SetOutput(&logs)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags | log.LUTC)
	}()
	payload := []byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220,"prompt_tokens_details":{"cached_tokens":100}}}`)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(payload) //nolint:errcheck
	zw.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gz.Bytes()) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", nil)
	// An explicit Accept-Encoding disables the transport's transparent
	// gzip decompression, so the proxy really sees Content-Encoding.
	req.Header.Set("Accept-Encoding", "gzip")
	p.Handler().ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("Content-Encoding stripped: %q", rec.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(rec.Body.Bytes(), gz.Bytes()) {
		t.Error("compressed body mutated in passthrough")
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].Model != "example-model-3" || rows[0].PromptTokens != 800 || rows[0].CachedTokens != 100 || rows[0].CompletionTokens != 220 {
		t.Errorf("gzip json row = %+v", rows[0])
	}
	if !rows[0].UsageComplete {
		t.Error("complete gzip json must record usage_complete=true")
	}
	want := prices.CostMicroUSD(p.Prices.PriceFor("example-model-3"), 800, 100, 220)
	if rows[0].CostMicro != want {
		t.Errorf("cost = %d, want %d", rows[0].CostMicro, want)
	}
	if s := logs.String(); strings.Contains(s, "skipped") || strings.Contains(s, "decode failed") {
		t.Errorf("success path must not warn, logs: %q", s)
	}
}

func waitForRows(t *testing.T, st *store.Store, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a, err := st.Aggregate(time.Time{}); err == nil && a.Count >= int64(n) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("rows never appeared in store")
}

// syncBuf is a synchronized io.Writer for capturing log output while the
// sink consumer goroutine may log concurrently.
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestProxyCloseDrainsQueuedRecords(t *testing.T) {
	// Close must PERSIST every queued record before returning: after
	// ServeHTTP returns, the record may still be on the async queue —
	// Close (graceful-shutdown drain) synchronizes it into the store.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	p.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
	p.Close() // no polling: the row must already be persisted
	a, err := st.Aggregate(time.Time{})
	if err != nil || a.Count != 1 {
		t.Fatalf("after Close: count=%d err=%v, want 1 persisted row", a.Count, err)
	}
	if a.Tokens != 1020 {
		t.Errorf("tokens = %d, want 1020", a.Tokens)
	}
}

func TestMeterSinkQueueFullDropsAndWarns(t *testing.T) {
	// Deterministic: build a sink WITHOUT a running consumer, overflow
	// the queue, then start the consumer and close (drain).
	var logs syncBuf
	log.SetOutput(&logs)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags | log.LUTC)
	}()

	st, err := store.Open(t.TempDir()+"/m.db", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &meterSink{st: st, ch: make(chan record, sinkQueueDepth)}

	const submitted = sinkQueueDepth + 10
	for i := 0; i < submitted; i++ {
		s.submit(record{TS: time.Now(), Model: "m", Prompt: 1})
	}
	if got := len(s.ch); got != sinkQueueDepth {
		t.Fatalf("queued = %d, want %d (10 dropped)", got, sinkQueueDepth)
	}
	if !strings.Contains(logs.String(), "queue full") {
		t.Error("overflow must log a warning")
	}
	// Start the consumer late and drain: exactly the queued records persist.
	s.wg.Add(1)
	go s.run()
	s.close()
	a, err := st.Aggregate(time.Time{})
	if err != nil || a.Count != int64(sinkQueueDepth) {
		t.Fatalf("count=%d err=%v, want %d", a.Count, err, sinkQueueDepth)
	}
	// Submits after close are dropped, not panics.
	s.submit(record{TS: time.Now(), Model: "late"})
	if !strings.Contains(logs.String(), "dropping record") {
		t.Error("post-close submit must be dropped with a warning")
	}
}

func TestProxyCaptureCapOverflow(t *testing.T) {
	// A JSON body LARGER than the 64 MiB capture cap: passthrough must
	// stay byte-exact, capture is abandoned with ONE warn log, and the
	// row is recorded with usage_complete=false (terminal usage lost).
	if captureCap != 64<<20 {
		t.Fatalf("captureCap = %d, want 64 MiB", captureCap)
	}
	var logs syncBuf
	log.SetOutput(&logs)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags | log.LUTC)
	}()

	pad := strings.Repeat("x", int(captureCap)+4096)
	body := `{"pad":"` + pad + `","model":"example-model-3","usage":{"prompt_tokens":800,"completion_tokens":220}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body)) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)

	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
	if got := rec.Body.Len(); got != len(body) {
		t.Errorf("passthrough body = %d bytes, want %d (must be untouched)", got, len(body))
	}
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if n := strings.Count(logs.String(), "capture cap"); n != 1 {
		t.Errorf("capture-cap warn count = %d, want exactly 1 (log: %q)", n, logs.String())
	}
	waitForRows(t, st, 1)
	rows, _ := st.Recent(1)
	if rows[0].UsageComplete {
		t.Error("over-cap body must record usage_complete=false")
	}
	if rows[0].PromptTokens != 0 {
		t.Errorf("over-cap body must record zero usage, got %+v", rows[0])
	}
	// 计时在捕获条件之外：超帽 JSON body 的首字节时间仍记录
	//（非流式 → gen 为 NULL 属正常）。
	if rows[0].TTFTMs == nil {
		t.Error("over-cap body must still record non-NULL ttft_ms")
	}
}

func TestProxyModelsListNotMetered(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"example-model-5-alpha"}]}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://x/v1/models", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "example-model-5-alpha") {
		t.Fatalf("passthrough broken: %d %q", rec.Code, rec.Body.String())
	}
	p.Close() // drain sink before reading the store
	rows, err := st.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("GET /v1/models must not be metered, got %d rows", len(rows))
	}
}

func TestProxyRecordsSourceIP(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"model":"example-model-3","usage":{"prompt_tokens":10,"completion_tokens":5}}`)) //nolint:errcheck
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://x/v1/chat/completions", nil)
	req.Header.Set("X-Real-IP", "203.0.113.7")
	p.Handler().ServeHTTP(rec, req)
	p.Close() // drain sink
	rows, err := st.Recent(1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	if rows[0].SourceIP != "203.0.113.7" {
		t.Errorf("source_ip = %q, want 203.0.113.7", rows[0].SourceIP)
	}
}
