package server

import (
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

func i64p(v int64) *int64 { return &v }

// 最近请求表：TTFT 秒一位小数、速度整数、NULL 显示 —、列顺序在
// 状态之后，无生成列；逐日表：TTFT/速度，NULL 显示 —。
func TestPageTimingColumnsRender(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		mid := time.Unix(1789990000, 0).In(quotaTZ)
		mid = time.Date(mid.Year(), mid.Month(), mid.Day(), 0, 0, 0, 0, quotaTZ)
		// 完整 SSE：ttft 120 / gen 2000 / completion 400 → 200 tok/s。
		st.InsertRequestTimed(mid.Add(time.Hour), "example-model-4-alpha", 600, 100, 400, 780, true, 1, "", i64p(120), i64p(2000)) //nolint:errcheck
		// 历史行：全部 —。
		st.InsertRequestStatus(mid.Add(2*time.Hour), "example-model-4-alpha", 600, 100, 400, 780, true, 0, "") //nolint:errcheck
		// 单 chunk SSE：gen=0 → 速度 —。
		st.InsertRequestTimed(mid.Add(3*time.Hour), "example-model-4-alpha", 1, 0, 1, 0, true, 1, "", i64p(50), i64p(0)) //nolint:errcheck
	})
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page := readAll(t, resp)
	// 最近请求列头顺序：状态 → TTFT → 速度（生成列已移除；TTFT/速度
	// 为移动端可隐藏的 .opt 列）。
	barMustContain(t, page, `<th class="r">状态</th><th class="r opt">TTFT</th><th class="r opt">速度</th>`)
	barMustContain(t, page, `<td class="r">SSE</td><td class="r opt">0.1</td><td class="r opt">200</td>`)
	barMustContain(t, page, `<td class="r opt">0.1</td><td class="r opt">—</td>`)
	// 逐日表列头：费用 → TTFT → 速度（文案不再带均值字样）。
	barMustContain(t, page, `<th class="r">费用</th><th class="r opt">TTFT</th><th class="r opt">速度</th>`)
	// A=120ms,B=NULL,C=50ms → 均值 85ms→0.1s（一位小数四舍五入）；速度仅 A 样本 200。
	barMustContain(t, page, `<td class="r opt">0.1</td><td class="r opt">200</td>`)
}

// 空库：最近请求空态 colspan=10，逐日汇总空态 colspan=10。
func TestPageEmptyColspans(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page := readAll(t, resp)
	if !strings.Contains(page, `colspan="10"`) {
		t.Error("request empty state must use colspan=10")
	}
	if !strings.Contains(page, `colspan="10"`) {
		t.Error("daily empty state must use colspan=10")
	}
}

// fmtTok：逐日汇总 token 列的自适应渲染 — ≥999_950（%.1f 四舍五入
// 后即一位百万）→ "%.1fM"，≥1K → "%.1fK"，否则原值。M 阈值取
// 999_950 避免 999_950–999_999 渲染成 "1000.0K"。
func TestFmtTok(t *testing.T) {
	cases := map[int64]string{
		0:        "0",
		1:        "1",
		999:      "999",
		1000:     "1.0K",
		99999:    "100.0K",
		100000:   "100.0K",
		999949:   "999.9K",
		999950:   "1.0M",
		999999:   "1.0M",
		1000000:  "1.0M",
		1499999:  "1.5M",
		2500000:  "2.5M",
		12345678: "12.3M",
	}
	for in, want := range cases {
		if got := fmtTok(in); got != want {
			t.Errorf("fmtTok(%d) = %q, want %q", in, got, want)
		}
	}
}

// fmtUSD 边界：<0.00005 归零 $0.00；<0.00995 四位小数；9999 micro
// （=$0.009999）与 10000 micro 都落在两位小数分支、同为 $0.01（阈值
// 0.00995 的目的：避免 9999 显示四位小数 $0.0100 而 10000 是 $0.01
// 的不一致）；负数 -$ 前缀。
func TestFmtUSDBoundaries(t *testing.T) {
	cases := map[int64]string{
		0:     "$0.00",
		1:     "$0.00",
		49:    "$0.00",
		9949:  "$0.0099",
		9999:  "$0.01",
		10000: "$0.01",
		-4000: "-$0.0040",
		-2:    "$0.00",
		-9949: "-$0.0099",
		-9999: "-$0.01",
	}
	for in, want := range cases {
		if got := fmtUSD(in); got != want {
			t.Errorf("fmtUSD(%d) = %q, want %q", in, got, want)
		}
	}
}

// 逐日汇总表 token 四列以自适应 K/M 渲染；「最近 20 个请求」表保持
// 原始计数。
func TestDailyTokensAdaptiveRender(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		mid := time.Unix(1789990000, 0).In(quotaTZ)
		mid = time.Date(mid.Year(), mid.Month(), mid.Day(), 0, 0, 0, 0, quotaTZ)
		// 1.2M prompt / 200K cached / 800K out → 净输入 1.0M、缓存 0.2M、
		// 输出 0.8M、总计 2.0M。
		st.InsertRequestTimed(mid.Add(time.Hour), "example-model-4-alpha", 1200000, 200000, 800000, 780, true, 1, "", nil, nil) //nolint:errcheck
		// 小值行：600 prompt / 100 cached / 400 out（原始 token）→
		// 各列均远低于 0.1M。
		st.InsertRequestStatus(mid.Add(2*time.Hour), "example-model-4-alpha", 600, 100, 400, 780, true, 0, "") //nolint:errcheck
	})
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page := readAll(t, resp)
	// 空库之外仅有逐日表有 <tr class="day-…"> 行；逐行匹配列序列。
	i := strings.Index(page, `class="day-a"`)
	if i < 0 {
		t.Fatal("daily row missing")
	}
	j := strings.Index(page[i:], "</tr>")
	row := page[i : i+j]
	// 聚合两行（同日同模型）：净输入 (1200000-200000)+500=1000500 →
	// 1.0M；缓存 200100 → 200.1K；输出 800400 → 800.4K；总计
	// 2001000 → 2.0M。
	for _, want := range []string{
		`<td class="r">1.0M</td>`, `<td class="r">200.1K</td>`,
		`<td class="r">800.4K</td>`, `<td class="r">2.0M</td>`,
	} {
		if !strings.Contains(row, want) {
			t.Errorf("daily row missing %s: %s", want, row)
		}
	}
	// 最近请求表保持原始 token 计数（两行均出现）。
	for _, want := range []string{
		`<td class="r">1000000</td>`, `<td class="r">800000</td>`,
		`<td class="r">500</td>`, `<td class="r">400</td>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("recent-request table lost raw token counts (%s missing)", want)
		}
	}
}
