package server

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/store"
)

// 「最近 20 个请求」状态列渲染：0/历史→—，1→SSE，其它→状态码；
// usage 不完整时后缀「· 部分」；列名「完整」消失；「输出（含推理）」
// 全部更名为「输出」；单价表拆为 输入/缓存/输出 三列。
func TestStatusColumnAndPriceTableRender(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		base := time.Unix(1789990000, 0)
		st.InsertRequestStatus(base, "example-model-4-alpha", 600, 100, 400, 780, true, 0, "")                       //nolint:errcheck // 未知/历史
		st.InsertRequestStatus(base.Add(time.Second), "example-model-4-alpha", 600, 100, 400, 780, true, 1, "")      //nolint:errcheck // SSE
		st.InsertRequestStatus(base.Add(2*time.Second), "example-model-4-alpha", 600, 100, 400, 780, true, 200, "")  //nolint:errcheck // 普通 200
		st.InsertRequestStatus(base.Add(3*time.Second), "example-model-4-alpha", 600, 100, 400, 780, false, 1, "")   //nolint:errcheck // SSE 截断
		st.InsertRequestStatus(base.Add(4*time.Second), "example-model-4-alpha", 600, 100, 400, 780, false, 200, "") //nolint:errcheck // 200 截断
		st.InsertRequestStatus(base.Add(5*time.Second), "example-model-4-alpha", 10, 0, 0, 0, false, 404, "")        //nolint:errcheck // 直接插库的历史错误行（页面仍能显示）
		st.InsertRequestStatus(base.Add(6*time.Second), "example-model-4-alpha", 10, 0, 0, 0, false, 429, "")        //nolint:errcheck // 同上
	})
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	// 列头：状态列（右对齐）取代「完整」；输出列名统一为「输出」。
	for _, want := range []string{
		"<th class=\"r\">费用</th><th class=\"r\">状态</th>",
		"<td class=\"r\">SSE</td>", "<td class=\"r\">200</td>", "<td class=\"r\">—</td>",
		"<td class=\"r\">404 · 部分</td>", "<td class=\"r\">429 · 部分</td>",
		"<td class=\"r\">SSE · 部分</td>", "<td class=\"r\">200 · 部分</td>",
		"<th class=\"r\">输入</th><th class=\"r\">输入（缓存）</th><th class=\"r\">输出</th>",
		"每百万 token 金额（USD）",
		"<thead><tr><th class=\"name\">模型</th><th class=\"name\">实际模型</th><th class=\"r\">输入</th><th class=\"r\">缓存</th><th class=\"r\">输出</th></tr></thead>",
	} {
		barMustContain(t, page, want)
	}
	for _, banned := range []string{
		"完整</th>", "输出（含推理）", "<th>单价</th>", "ZgotmplZ",
		"<span class=\"tag\">部分</span>",
	} {
		barMustNotContain(t, page, banned)
	}
	// 版式（结构性断言，不断言整条 CSS 规则原文）：两栏布局规则、
	// 单列窗口容器、thead、tabular-nums、横向滚动容器。
	for _, want := range []string{
		".layout { display: grid; grid-template-columns: 420px minmax(0, 1fr);",
		".windows { display: grid;",
		"<thead>", "tabular-nums", ".tblwrap",
	} {
		barMustContain(t, page, want)
	}
	barMustNotContain(t, page, "max-width: 480px")
	// 账户元信息区 + 窗口卡：套餐/查询时间在标题行下的 meta 区，窗口
	// 数据在 rail 内 grid 容器的独立卡。
	barMustContain(t, page, `<div>套餐：<b>`)
	barMustContain(t, page, "查询时间：")
	barMustContain(t, page, `<div class="windows">`)
	barMustContain(t, page, `<div class="card">
    <div class="whead">5小时额度 · 已用`)
	// 旧的窗口分隔线方案已删。
	barMustNotContain(t, page, `border-top:1px solid #2a2e3a">`)
	// 数据表都有横向滚动容器（逐日+最近请求，窗口模型表已删）；模型名
	// 列可断行、数值列 nowrap。单价表主表收进默认折叠的 details 后，
	// zebra 表仍为 3；tblwrap 滚动容器（含 tabindex/role 无障碍属性）共 4。
	if n := strings.Count(page, `<table class="zebra">`); n != 3 {
		t.Errorf("zebra tables = %d, want 3 (price main inside collapsed details + fold + recent requests)", n)
	}
	if n := strings.Count(page, `<div class="tblwrap" tabindex="0" role="region"`); n != 4 {
		t.Errorf("tblwrap scroll containers = %d, want 4 (daily + recent + price main + price fold)", n)
	}
	barMustContain(t, page, "overflow-x: auto")
	barMustContain(t, page, ".tblwrap th, .tblwrap td { white-space: nowrap; }")
	barMustContain(t, page, ".tblwrap td.name, .tblwrap th.name { white-space: normal; overflow-wrap: break-word; min-width: 8rem; }")
	barMustContain(t, page, `<th class="name">模型</th>`)
}

// 空窗口：不渲染 .windows 容器（避免空 grid 的多余间距）。
func TestWindowsEmptyNoGridContainer(t *testing.T) {
	noWin := `{
  "user_id": "u1", "account_id": "acct1", "email": "x@example.com", "plan_type": "plus",
  "rate_limit": {"allowed": true, "limit_reached": false},
  "credits": {"has_credits": false}
}`
	srv, _ := setup(t, 200, noWin, true, nil) // 无窗口数据
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	barMustNotContain(t, page, `<div class="windows">`)
	barMustContain(t, page, "上游未返回窗口数据")
	barMustNotContain(t, page, "ZgotmplZ")
}

// 恶意数据（超长/含尖括号的模型名）不产生 ZgotmplZ，也不破坏页面。
func TestHostileModelNames(t *testing.T) {
	long := strings.Repeat("m", 500)
	evil := `<script>alert(1)</script>`
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		st.InsertRequest(time.Unix(1789990000, 0), evil+"x", 10, 0, 5, 1, true) //nolint:errcheck
		st.InsertRequest(time.Unix(1789990100, 0), long, 10, 0, 5, 1, true)     //nolint:errcheck
	})
	c := jarClient(t)
	resp, err := c.Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	barMustNotContain(t, page, "ZgotmplZ")
	barMustNotContain(t, page, "<script>alert(1)</script>x") // html/template 转义而非原文注入
	barMustContain(t, page, "&lt;script&gt;alert(1)&lt;/script&gt;")
}

// 斑马纹镶边行：单价表主区/折叠区与最近请求表挂 table.zebra（偶数行
// CSS 着色），逐日汇总保留 day-a/day-b 按日期交替、不加 zebra。
func TestZebraStripingTables(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, nil)
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page := readAll(t, resp)
	if n := strings.Count(page, `<table class="zebra">`); n != 3 {
		t.Errorf("zebra tables = %d, want 3 (price main + fold + recent requests)", n)
	}
	if !strings.Contains(page, "table.zebra tbody tr:nth-child(even) td { background: #212634; }") {
		t.Error("zebra stripe CSS rule missing")
	}
	if strings.Contains(page, `<table class="zebra">
    <tr><th class="name">日期</th>`) {
		t.Error("daily table must keep day-a/day-b striping, not zebra")
	}
}

// 结构补强（纯字符串可测）：thead 总数、data-reset-at 可解析、
// 逐日表 rowspan 之和 == 数据行数、合计行费用 == 各行费用之和、
// .opt 列头在逐日与最近请求两张表都出现。
func TestPageStructureInvariants(t *testing.T) {
	srv, _ := setup(t, 200, whamPlusBody, true, func(st *store.Store) {
		day1 := time.Unix(1789990000, 0).In(quotaTZ)
		day1 = time.Date(day1.Year(), day1.Month(), day1.Day(), 0, 0, 0, 0, quotaTZ)
		day2 := day1.AddDate(0, 0, -1)
		// 两天各两个模型 → 两个 rowspan=2 的日期格。
		st.InsertRequestStatus(day1.Add(time.Hour), "example-model-4-alpha", 600, 100, 400, 780, true, 0, "")     //nolint:errcheck
		st.InsertRequestStatus(day1.Add(2*time.Hour), "example-alias-beta-fast", 600, 100, 400, 780, true, 0, "") //nolint:errcheck
		st.InsertRequestStatus(day2.Add(time.Hour), "example-model-4-alpha", 600, 100, 400, 780, true, 0, "")     //nolint:errcheck
		st.InsertRequestStatus(day2.Add(2*time.Hour), "example-alias-beta-fast", 1200, 0, 800, 1560, true, 0, "") //nolint:errcheck
		st.InsertRequestStatus(day2.Add(3*time.Hour), "example-model-4-alpha", 600, 0, 400, 780, true, 0, "")     //nolint:errcheck
	})
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page := readAll(t, resp)
	// 四张表（逐日 / 最近请求 / 单价主表 / 不常用模型）各有 thead。
	if n := strings.Count(page, "<thead>"); n != 4 {
		t.Errorf("<thead> count = %d, want 4", n)
	}
	// 倒计时元素：至少一个，data-reset-at 值可 ParseInt。
	atRe := regexp.MustCompile(`data-reset-at="(-?\d+)"`)
	ats := atRe.FindAllStringSubmatch(page, -1)
	if len(ats) == 0 {
		t.Fatal("no data-reset-at elements on page")
	}
	for _, m := range ats {
		if _, err := strconv.ParseInt(m[1], 10, 64); err != nil {
			t.Errorf("data-reset-at value %q not parseable: %v", m[1], err)
		}
	}
	// 逐日表：rowspan 之和 == 数据行数（class="day-…" 计数）。
	spanRe := regexp.MustCompile(`<td rowspan="(\d+)">`)
	rowSpans := 0
	for _, m := range spanRe.FindAllStringSubmatch(page, -1) {
		v, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("rowspan %q: %v", m[1], err)
		}
		rowSpans += v
	}
	if rows := strings.Count(page, `class="day-`); rows == 0 || rowSpans != rows {
		t.Errorf("rowspan sum = %d, daily rows = %d, want equal and non-zero", rowSpans, rows)
	}
	// 合计行：费用 == 各数据行费用之和（各行 2 位小数显示的容差内）。
	if !strings.Contains(page, `<tr class="total">`) {
		t.Fatal("daily totals row missing")
	}
	// 数据行费用：…<td class="r">$X</td><td class="r opt">数值…（合计行
	// 的 opt 单元格为空，不会匹配）。
	rowCostRe := regexp.MustCompile(`<td class="r">(\$-?[\d.]+)</td><td class="r opt">[0-9—]`)
	var sum float64
	n := 0
	for _, m := range rowCostRe.FindAllStringSubmatch(page, -1) {
		f, err := strconv.ParseFloat(strings.TrimPrefix(m[1], "$"), 64)
		if err != nil {
			t.Fatalf("row cost %q: %v", m[1], err)
		}
		sum += f
		n++
	}
	totRe := regexp.MustCompile(`<tr class="total">.*?<td class="r">(\$-?[\d.]+)</td><td class="r opt"></td>`)
	m := totRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("daily totals cost cell not found")
	}
	total, err := strconv.ParseFloat(strings.TrimPrefix(m[1], "$"), 64)
	if err != nil {
		t.Fatalf("total cost %q: %v", m[1], err)
	}
	if diff := total - sum; diff < -0.006*float64(n) || diff > 0.006*float64(n) {
		t.Errorf("total cost %s != sum of row costs %.4f (rows=%d)", m[1], sum, n)
	}
	// .opt 列头：逐日与最近请求两张表的 TTFT 列头都带 opt。
	if c := strings.Count(page, `<th class="r opt">TTFT</th>`); c != 2 {
		t.Errorf("opt TTFT headers = %d, want 2 (daily + recent)", c)
	}
}
