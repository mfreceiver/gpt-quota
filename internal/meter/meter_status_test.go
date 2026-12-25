package meter

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// storeStatus 编码：200+SSE 折叠为哨兵 1（1xx 从不计量，不冲突），
// 其余原样保留。
func TestStoreStatus(t *testing.T) {
	cases := []struct {
		status    int
		streaming bool
		want      int
	}{
		{200, true, 1},
		{200, false, 200},
		{404, false, 404},
		{429, true, 429}, // 非 200 的 event-stream 不折叠
		{500, false, 500},
		{0, false, 0},
	}
	for _, c := range cases {
		if got := storeStatus(c.status, c.streaming); got != c.want {
			t.Errorf("storeStatus(%d,%v) = %d, want %d", c.status, c.streaming, got, c.want)
		}
	}
}

// settle 等待异步 sink 队列清空（submit 立即返回，最多一个批次延迟）。
func settle() { time.Sleep(150 * time.Millisecond) }

// 2xx 记录状态（普通 200 JSON、200 SSE）；非 2xx（404/429）不产生任何
// 计量行。
func TestProxyRecordsUpstreamStatus(t *testing.T) {
	sseBody := "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n data: [DONE]\n\n"
	records := []struct {
		name       string
		code       int
		ct, body   string
		wantRows   int
		wantStatus int
	}{
		{"json200", 200, "application/json", `{"id":"c1","model":"example-model-3","usage":{"prompt_tokens":100,"completion_tokens":20}}`, 1, 200},
		{"sse200", 200, "text/event-stream", sseBody, 1, 1},
		{"err404", 404, "application/json", `{"error":{"message":"model not found"}}`, 0, 0},
		{"err429", 429, "application/json", `{"error":{"message":"rate limited"}}`, 0, 0},
	}
	for _, c := range records {
		t.Run(c.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.ct)
				w.WriteHeader(c.code)
				fmt.Fprint(w, c.body)
			}))
			defer up.Close()
			p, st := newTestProxy(t, up)
			rec := httptest.NewRecorder()
			p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
			if rec.Code != c.code {
				t.Fatalf("passthrough status = %d, want %d", rec.Code, c.code)
			}
			if c.wantRows == 0 {
				settle()
				rows, err := st.Recent(10)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 0 {
					t.Errorf("non-2xx wrote %d metering rows, want 0", len(rows))
				}
				return
			}
			waitForRows(t, st, c.wantRows)
			rows, err := st.Recent(1)
			if err != nil || len(rows) != 1 {
				t.Fatalf("Recent: %v rows=%d", err, len(rows))
			}
			if rows[0].Status != c.wantStatus {
				t.Errorf("recorded status = %d, want %d", rows[0].Status, c.wantStatus)
			}
		})
	}
}

// 聚合回归：404 零值行不进 COUNT / token 聚合；真实 200 行照常。
func TestNon2xxDoesNotPolluteAggregates(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"message":"nope"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"c1","model":"example-model-3","usage":{"prompt_tokens":100,"completion_tokens":20}}`)
	}))
	defer up.Close()
	p, st := newTestProxy(t, up)
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "http://x/v1/chat/completions", nil))
	}
	waitForRows(t, st, 1)
	settle() // 给可能误写的 404 行留出落库时间
	rows, err := st.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (404 rows must not be recorded): %+v", len(rows), rows)
	}
	agg, err := st.Aggregate(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if agg.Count != 1 {
		t.Errorf("aggregate count = %d, want 1", agg.Count)
	}
	if agg.Tokens != 120 {
		t.Errorf("aggregate tokens = %d, want 120", agg.Tokens)
	}
}
