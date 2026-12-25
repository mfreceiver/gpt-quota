package meter

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

// scriptChunk is one scripted underlying Read result.
type scriptChunk struct {
	b   []byte
	err error
}

// scriptReader is a fake io.ReadCloser returning scripted chunks.
type scriptReader struct {
	chunks []scriptChunk
}

func (r *scriptReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	c := r.chunks[0]
	r.chunks = r.chunks[1:]
	n := copy(p, c.b)
	return n, c.err
}

func (r *scriptReader) Close() error { return nil }

// newBuf is a trivial alias to keep the test bodies short.
func newBuf() *bytes.Buffer { return &bytes.Buffer{} }

// clockAt returns an injectable clock popping successive times; the last
// entry repeats forever (finish's TS read).
func clockAt(times ...time.Time) func() time.Time {
	i := 0
	return func() time.Time {
		if i < len(times) {
			t := times[i]
			i++
			return t
		}
		return times[len(times)-1]
	}
}

// drainBody reads b to EOF, then Close (which records), then drains the
// sink and returns the single recorded row.
func drainBody(t *testing.T, p *Proxy, st *store.Store, b *recordingBody) store.Request {
	t.Helper()
	buf := make([]byte, 1<<20)
	for {
		_, err := b.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("unexpected read error: %v", err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	p.Close()
	rows, err := st.Recent(1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Recent: err=%v rows=%d", err, len(rows))
	}
	return rows[0]
}

// newTimingProxy builds a Proxy with a real store for direct
// recordingBody exercises.
func newTimingProxy(t *testing.T, now func() time.Time) (*Proxy, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir()+"/m.db", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Proxy{Prices: loadSeedPrices(t), Store: st, Now: now}, st
}

// 标准 SSE：ModifyResponse 起点 0ms，首 chunk 120ms，中间 800ms，末次
// 2120ms → ttft_ms=120、gen_ms=2000；完整 usage 落库，速度可推导
// （450*1000/2000 = 225）。
func TestRecordingBodyStandardSSETiming(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base.Add(120*time.Millisecond), base.Add(800*time.Millisecond), base.Add(2120*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")},
			{b: []byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"example-model-4-alpha\",\"usage\":{\"input_tokens\":1200,\"output_tokens\":450}}}\n\n")},
			{b: []byte("data: [DONE]\n\n")},
			{err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs == nil || *row.TTFTMs != 120 {
		t.Errorf("ttft_ms = %v, want 120", row.TTFTMs)
	}
	if row.GenMs == nil || *row.GenMs != 2000 {
		t.Errorf("gen_ms = %v, want 2000", row.GenMs)
	}
	if !row.UsageComplete || row.Status != 1 {
		t.Errorf("usage_complete=%v status=%d, want true/1", row.UsageComplete, row.Status)
	}
	if row.TokensPerSec == nil || *row.TokensPerSec != 225 {
		t.Errorf("tokens_per_sec = %v, want 225", row.TokensPerSec)
	}
	if row.CompletionTokens != 450 || row.Model != "example-model-4-alpha" {
		t.Errorf("usage row = %+v", row)
	}
}

// 首次与最后一次读取同返 (n>0, io.EOF)：首末时间都更新，sawEOF 仍为真。
func TestRecordingBodyFirstAndLastChunkSameEOF(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base.Add(50*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte("data: {\"id\":\"c1\",\"model\":\"m\",\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"), err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs == nil || *row.TTFTMs != 50 {
		t.Errorf("ttft_ms = %v, want 50", row.TTFTMs)
	}
	if row.GenMs == nil || *row.GenMs != 0 {
		t.Errorf("gen_ms = %v, want 0 (single chunk)", row.GenMs)
	}
	if !row.UsageComplete {
		t.Error("EOF returned with data must still set usage_complete=true")
	}
	if row.TokensPerSec != nil {
		t.Errorf("gen_ms=0 must yield nil speed, got %v", *row.TokensPerSec)
	}
}

// 完全没有 n>0 的读取：两个耗时均为 NULL。
func TestRecordingBodyEmptyBodyNullTimings(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{err: nil}, // (0, nil): no time point
			{err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs != nil || row.GenMs != nil || row.TokensPerSec != nil {
		t.Errorf("empty body timings = %v/%v/%v, want all nil", row.TTFTMs, row.GenMs, row.TokensPerSec)
	}
	if row.UsageComplete {
		t.Error("no data read must leave usage_complete=false")
	}
}

// 非流式 JSON：完整 usage 照常落库，TTFT 记录，gen 为 NULL（普通 body
// 耗时不冒充 token 生成时间）。
func TestRecordingBodyJSONTimingNoGen(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base.Add(100*time.Millisecond), base.Add(200*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte(`{"id":"c2","model":"example-model-3","usage":{"prompt_tokens":50,"completion_tokens":25}}`)},
			{err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		isJSON:    true,
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs == nil || *row.TTFTMs != 100 {
		t.Errorf("ttft_ms = %v, want 100", row.TTFTMs)
	}
	if row.GenMs != nil || row.TokensPerSec != nil {
		t.Errorf("json gen/speed = %v/%v, want nil/nil", row.GenMs, row.TokensPerSec)
	}
	if !row.UsageComplete || row.Status != 200 || row.PromptTokens != 50 {
		t.Errorf("json usage row = %+v", row)
	}
}

// 压缩 SSE（解码硬失败）：usage 仍为零且不完整，但压缩字节的
// TTFT/生成间隔可记录。
func TestRecordingBodyEncodedSSETiming(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	p, st := newTimingProxy(t, clockAt(base.Add(100*time.Millisecond), base.Add(500*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte("not-a-gzip")},
			{b: []byte("-stream"), err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		encKind:   "gzip",
		enc:       "gzip",
		status:    200,
		startedAt: base,
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs == nil || *row.TTFTMs != 100 {
		t.Errorf("ttft_ms = %v, want 100", row.TTFTMs)
	}
	if row.GenMs == nil || *row.GenMs != 400 {
		t.Errorf("gen_ms = %v, want 400", row.GenMs)
	}
	if row.UsageComplete || row.PromptTokens != 0 {
		t.Errorf("encoded row = %+v, want zero incomplete usage", row)
	}
	if row.TokensPerSec != nil {
		t.Errorf("encoded row speed = %v, want nil", *row.TokensPerSec)
	}
}

// 时钟倒退：负耗时钳为 0，不产生负列值。
func TestRecordingBodyClockBackwardsClamped(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	// startedAt later than both chunk times.
	p, st := newTimingProxy(t, clockAt(base, base.Add(500*time.Millisecond)))
	b := &recordingBody{
		rc: &scriptReader{chunks: []scriptChunk{
			{b: []byte("data: hi\n\n")},
			{b: []byte("data: [DONE]\n\n"), err: io.EOF},
		}},
		buf:       newBuf(),
		p:         p,
		sseCT:     true,
		streaming: true,
		status:    200,
		startedAt: base.Add(1000 * time.Millisecond),
	}
	row := drainBody(t, p, st, b)
	if row.TTFTMs == nil || *row.TTFTMs != 0 {
		t.Errorf("ttft_ms = %v, want clamped 0", row.TTFTMs)
	}
	if row.GenMs == nil || *row.GenMs != 500 {
		t.Errorf("gen_ms = %v, want 500", row.GenMs)
	}
}

func TestDurationMS(t *testing.T) {
	if got := durationMS(-time.Second); got != 0 {
		t.Errorf("durationMS(-1s) = %d, want 0", got)
	}
	if got := durationMS(1500 * time.Millisecond); got != 1500 {
		t.Errorf("durationMS(1.5s) = %d, want 1500", got)
	}
	if got := durationMS(999 * time.Microsecond); got != 0 {
		t.Errorf("durationMS(999µs) = %d, want 0 (sub-ms)", got)
	}
}

// timingMS：无数据 → (nil,nil)；非 SSE → gen 为 nil。
func TestTimingMSNilMatrix(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	b := &recordingBody{p: &Proxy{}, startedAt: base}
	if tt, g := b.timingMS(); tt != nil || g != nil {
		t.Errorf("no-data timingMS = %v/%v, want nil/nil", tt, g)
	}
	b.firstChunkAt = base.Add(time.Second)
	b.lastChunkAt = base.Add(3 * time.Second)
	tt, g := b.timingMS()
	if tt == nil || *tt != 1000 || g != nil {
		t.Errorf("non-SSE timingMS = %v/%v, want 1000/nil", tt, g)
	}
}

// 端到端（httptest 假上游经 Handler/ModifyResponse 完整路径）+ 可注入
// 脚本时钟：ModifyResponse 的 now() 是第一次调用（startedAt=base），
// 之后所有 n>0 读取都得到脚本末值 → ttft=120、gen=1200 与真实网络
// 时序/读分块无关，专防 startedAt 赋值丢失回归（否则 ttft 为巨值）。
// 上游在两个 chunk 间阻塞等 release：客户端先读到首 chunk 再放行，
// 保证末次读取必在首读之后发生。
func TestProxyEndToEndTTFTScriptedClock(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"model\":\"example-model-4-alpha\",\"usage\":{\"input_tokens\":100,\"output_tokens\":60}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	p, st := newTimingProxy(t, clockAt(base, base.Add(120*time.Millisecond), base.Add(1320*time.Millisecond)))
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.Upstream = u
	px := httptest.NewServer(p.Handler())
	defer px.Close()

	resp, err := http.Post(px.URL+"/v1/responses", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	head := make([]byte, 16)
	if _, err := io.ReadFull(resp.Body, head); err != nil {
		t.Fatalf("first chunk not delivered: %v", err)
	}
	close(release) // 首读已完成，放行末段
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("drain body: %v", err)
	}
	p.Close() // drain the async sink
	rows, err := st.Recent(1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Recent: err=%v rows=%d", err, len(rows))
	}
	row := rows[0]
	if row.TTFTMs == nil || *row.TTFTMs != 120 {
		t.Errorf("ttft_ms = %v, want 120 (startedAt lost?)", row.TTFTMs)
	}
	if row.GenMs == nil || *row.GenMs != 1200 {
		t.Errorf("gen_ms = %v, want 1200", row.GenMs)
	}
	if row.TokensPerSec == nil || *row.TokensPerSec != 50 {
		t.Errorf("tokens_per_sec = %v, want 60*1000/1200=50", row.TokensPerSec)
	}
	if !row.UsageComplete || row.Model != "example-model-4-alpha" {
		t.Errorf("e2e row = %+v", row)
	}
}
