package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

const whamExhaustedBody = `{
  "plan_type": "plus",
  "rate_limit": {
    "allowed": false, "limit_reached": true,
    "primary_window": {"used_percent": 100, "limit_window_seconds": 18000, "reset_after_seconds": 1000, "reset_at": 1790000000},
    "secondary_window": {"used_percent": 12.5, "limit_window_seconds": 604800, "reset_after_seconds": 100000, "reset_at": 1790500000}
  },
  "rate_limit_reached_type": {"type":"rate_limit_reached"}
}`

func getQuotaPage(t *testing.T, baseURL string) string {
	t.Helper()
	resp, err := http.DefaultClient.Do(withAuth(baseURL+"/", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET / = %d %s: %s", resp.StatusCode, ct, page)
	}
	return page
}

func TestExhaustedQuotaEndpoints(t *testing.T) {
	const localModel = "test-local-metered-model"
	srv, _ := setup(t, http.StatusOK, whamExhaustedBody, true, func(st *store.Store) {
		if err := st.InsertRequest(time.Unix(1789990000, 0), localModel, 600, 0, 400, 12345, true); err != nil {
			t.Fatal(err)
		}
	})
	page := getQuotaPage(t, srv.URL)
	mustContain(t, page, "dashboard",
		`套餐：<b>plus</b> · <span class="badge badge-exhausted">账号额度已用尽</span>`,
		"逐日汇总", "最近 20 个请求", "模型单价表",
	)
	if count := strings.Count(page, `<td class="name">`+localModel); count != 2 {
		t.Errorf("local request appears %d times, want one row each in daily and recent requests", count)
	}
	_, windows, ok := strings.Cut(page, "<div class=\"whead\">5小时额度 · 已用 100.0%")
	if !ok {
		t.Fatal("missing full primary window")
	}
	primary, secondary, ok := strings.Cut(windows, "<div class=\"whead\">周额度 · 已用 12.5%")
	if !ok {
		t.Fatal("missing partially used secondary window")
	}
	// 恢复倒计时改为结构断言：前缀 + data-reset-at 走时 span + 相同文本。
	mustContain(t, primary, "primary window", ">额度已用尽</span>",
		`预计恢复剩余 <span data-reset-at="`, `">0h 16m 40s</span>`)
	barMustNotContain(t, secondary, ">额度已用尽</span>")
	barMustNotContain(t, secondary, "预计恢复剩余")
	barMustNotContain(t, page, "当前不可用")

	resp, err := http.DefaultClient.Do(withAuth(srv.URL+"/usage", "sekrit"))
	if err != nil {
		t.Fatal(err)
	}
	body := readAll(t, resp)
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "application/json" {
		t.Fatalf("GET /usage = %d %s: %s", resp.StatusCode, ct, body)
	}
	var upstream, got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(whamExhaustedBody), &upstream); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"rate_limit", "rate_limit_reached_type"} {
		var compact bytes.Buffer
		if err := json.Compact(&compact, upstream[field]); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got[field], compact.Bytes()) {
			t.Errorf("/usage %s = %s, want %s", field, got[field], compact.Bytes())
		}
	}
	var meter Meter
	if err := json.Unmarshal(got["meter"], &meter); err != nil {
		t.Fatal(err)
	}
	if len(meter.Windows) != 2 || meter.Windows[0].MeteredTokens != 1000 {
		t.Errorf("/usage meter windows = %+v, want both windows and 1000 locally metered tokens in primary", meter.Windows)
	}
}

func TestQuotaPageStates(t *testing.T) {
	for _, tc := range []struct {
		name, rateLimit string
		want, absent    []string
	}{
		{
			name:      "exhausted account without windows",
			rateLimit: `{"allowed":false,"limit_reached":true}`,
			want:      []string{"账号额度已用尽", "上游未返回窗口数据"},
			absent:    []string{`<div class="windows">`, "预计恢复剩余", "恢复时间未知"},
		},
		{
			name: "exhausted window without reset overrides idle",
			rateLimit: `{"allowed":false,"limit_reached":true,
				"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_after_seconds":18000},
				"secondary_window":{"used_percent":12.5,"reset_at":1790500000}}`,
			want:   []string{"账号额度已用尽", "5小时额度 · 已用 100.0%", ">额度已用尽</span>", "恢复时间未知"},
			absent: []string{"未激活</span>", "暂无请求，将从收到请求后开始计算", "预计恢复剩余"},
		},
		{
			name: "exhausted window past reset",
			rateLimit: `{"allowed":false,"limit_reached":true,
				"primary_window":{"used_percent":101,"reset_at":1789998999}}`,
			want:   []string{"账号额度已用尽", "5小时额度 · 已用 101.0%", ">额度已用尽</span>", "重置时间已到，刷新确认"},
			absent: []string{"预计恢复剩余", "恢复时间未知", "周额度"},
		},
		{
			name:      "denied without exhaustion evidence",
			rateLimit: `{"allowed":false,"secondary_window":{"used_percent":12.5,"reset_at":1790500000}}`,
			want:      []string{"当前不可用", "周额度 · 已用 12.5%"},
			absent:    []string{"额度已用尽", "100.0%", "预计恢复剩余", "恢复时间未知"},
		},
		{
			name:      "full window does not imply account exhaustion",
			rateLimit: `{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":100,"reset_at":1790000000}}`,
			want:      []string{"5小时额度 · 已用 100.0%", ">额度已用尽</span>", `预计恢复剩余 <span data-reset-at="`, `">0h 16m 40s</span>`},
			absent:    []string{"账号额度已用尽", "当前不可用", "周额度"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"plan_type":"plus","rate_limit":` + tc.rateLimit + `}`
			srv, _ := setup(t, http.StatusOK, body, true, nil)
			page := getQuotaPage(t, srv.URL)
			mustContain(t, page, "dashboard", tc.want...)
			for _, absent := range tc.absent {
				barMustNotContain(t, page, absent)
			}
		})
	}
}
