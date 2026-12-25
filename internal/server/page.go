package server

import (
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/prices"
)

// pageWindow is the rendered form of one APIWindow (formatting only —
// every computed value comes from the API layer).
type pageWindow struct {
	Label       string
	Kind        string
	Used        float64
	HasUsed     bool
	StartTxt    string  // local YYYY-MM-DD HH:MM; "" → render —
	SpanTxt     string  // short-window span "HH:mm~HH:mm(+1)"; empty → long format
	ElapsedTxt  string  // elapsed fraction of the window, e.g. "43.2%" ("" = unknown)
	ElapsedPct  float64 // 0-100, tick position on the bar
	HasElapsed  bool
	TickCore    string // tick fill: adaptive dark/light neutral (set via tickColors)
	TickOutline string // tick 1px outline: inverse of TickCore
	Idle        bool   // upstream reset_after == window: no request in the whole span
	Exhausted   bool   // upstream used_percent >= 100
	RecoveryTxt string // exhausted window's recovery status, based only on reset_at
	// RecoveryLive: exhausted 且 reset_at 在未来 → 恢复倒计时挂
	// data-reset-at 走时；否则 RecoveryTxt 保持纯文本。
	RecoveryLive bool
	ResetTxt     string // local YYYY-MM-DD HH:MM
	ResetInTxt   string // countdown; — = window not yet metered
	// ResetAtUnix: upstream reset_at as a unix timestamp (0 = unknown);
	// emitted as data-reset-at so the inline JS can keep the countdown
	// ticking client-side (the server text is a render-time snapshot).
	ResetAtUnix  int64
	CostTxt      string // metered spend folded from the price table (may include fallback-priced rows)
	EstPoolTxt   string // metered ÷ used_percent; N/A = no calibration point
	FallbackNote bool   // window total includes rows of models missing from the current price table
}

type pageDetail struct {
	Rows        []requestRow
	Total       int64
	Page        int
	Pages       int
	PrevHref    string
	NextHref    string
	HasPrev     bool
	HasNext     bool
	Models      []string
	ModelFilter string
}

type requestRow struct {
	TS, Model                  string
	Prompt, Cached, Completion int64
	CostTxt                    string
	Complete                   bool
	// StatusTxt renders the upstream response status column: "—" for
	// unknown/legacy rows, "SSE" for a 200 stream, else the code.
	StatusTxt string
	// Timing cells: TTFT in seconds (1 decimal), whole tok/s;
	// "—" when the metric is NULL/unavailable. gen_ms stays API-only
	// and is not rendered on the page.
	TTFTxt          string
	TokensPerSecTxt string
}

// formatSecs renders an optional seconds metric with one decimal
// ("—" for nil).
func formatSecs(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f", *v)
}

// formatRate renders an optional speed metric as a whole number ("—" for nil).
func formatRate(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.0f", *v)
}

// statusTxt maps the stored status encoding (0 unknown; 1 = 200+SSE
// sentinel; else literal HTTP status) to its page cell text. When the
// usage is incomplete (truncated capture) the code gains a "· 部分"
// suffix so the status column doubles as the completeness marker.
func statusTxt(status int, complete bool) string {
	var base string
	switch status {
	case 0:
		return "—"
	case 1:
		base = "SSE"
	default:
		base = strconv.Itoa(status)
	}
	if !complete {
		base += " · 部分"
	}
	return base
}

// fmtUSD renders a micro-USD amount as a dollar string: amounts under
// ~one cent (in absolute value) keep four decimals so small per-request
// costs don't collapse to "$0.00"; everything else uses two decimals.
// The 0.00995 threshold avoids "9999 micro → $0.0100" next to
// "10000 micro → $0.01"; sub-display-precision dust (<5e-5) collapses
// to "$0.00"; negatives render as "-$…".
func fmtUSD(micro int64) string {
	v := float64(micro) / 1e6
	a := v
	if a < 0 {
		a = -a
	}
	switch {
	case a < 0.00005:
		return "$0.00"
	case a < 0.00995:
		if v < 0 {
			return fmt.Sprintf("-$%.4f", -v)
		}
		return fmt.Sprintf("$%.4f", v)
	default:
		if v < 0 {
			return fmt.Sprintf("-$%.2f", -v)
		}
		return fmt.Sprintf("$%.2f", v)
	}
}

// fmtTok renders a token count adaptively for the 逐日汇总 table:
// ≥~1M → "%.1fM", ≥1K → "%.1fK", else the raw count. The 999_950
// M-threshold prevents %.1f rounding from printing "1000.0K" just
// below a million. The 最近请求 table keeps raw counts.
func fmtTok(n int64) string {
	switch {
	case n >= 999_950:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return strconv.Itoa(int(n))
	}
}

type pageDayModelRow struct {
	Date string
	// RowClass alternates per DATE (not per row) so all rows of one day
	// share a background, and adjacent days differ.
	RowClass string
	// DateSpan: rowspan for the date cell — the number of model rows of
	// this date on its FIRST row, 0 on the following rows (no date cell).
	DateSpan int
	DailyModelUsage
	// 均值列的已格式化文本；"—" 表示无有效样本。
	AvgTTFTxt          string
	AvgTokensPerSecTxt string
}

// pageDayLink is one fixed daily-summary range (今天/近3天/近7天/近14天).
type pageDayLink struct {
	Label  string
	Href   string
	Active bool
}

type pagePriceRow struct {
	Model string
	// ActualTxt: 别名行写当前指向的真实模型（如 example-alias-beta-fast →
	// example-model-6-beta），真实模型行写 "—"。
	ActualTxt string
	// Tag: "fast" / "ultrafast" 档位徽章；空串不渲染。
	Tag       string
	InTxt     string
	CachedTxt string
	OutTxt    string
	// New: 名称以 example-model-8- 开头的裸模型行渲染 "New" 徽章；别名行不加。
	New bool
}

// pageDailyTotals is the 合计 row of the 逐日汇总 table (rendered only
// when the range has at least one row).
type pageDailyTotals struct {
	Has                          bool
	Requests, NetIn, Cached, Out int64
	Total                        int64 // tokens = NetIn+Cached+Out
	CostMicro                    int64
}

type pageData struct {
	PlanType    string
	Exhausted   bool
	Unavailable bool
	FetchedAt   string
	Windows     []pageWindow
	GeneratedAt string
	Name        string
	DayLinks    []pageDayLink
	Detail      pageDetail
	DailyRows   []pageDayModelRow
	DailyTotals pageDailyTotals
	PriceRows   []pagePriceRow
	// PriceFoldRows: 不常用裸模型（不在 CommonBareModels 白名单内），
	// 渲染进默认折叠的 <details> 区块。
	PriceFoldRows []pagePriceRow
}

var pageFuncs = template.FuncMap{
	"usd": func(m int64) string {
		return fmtUSD(m)
	},
	// 输入与输入（缓存）互斥展示：净输入 = prompt − cached（cached ⊂ prompt）。
	"sub": func(a, b int64) int64 { return a - b },
	// 总计 = 净输入 + 缓存 + 输出（= prompt + completion）。
	"sum": func(vals ...int64) (t int64) {
		for _, v := range vals {
			t += v
		}
		return
	},
	// 用量条填充色（101 点色标；≥100 终态紫墨）。
	"usedFill": func(used float64) string {
		return usedFillColor(used)
	},
	// 百分比夹紧 [0,100]，用于条形宽度。
	"clampPct": func(v float64) float64 {
		return clampPct(v)
	},
	// 档位徽章展示文案：tier id（小写，dedupe/mirror 逻辑用）→ 首字母
	// 大写的页面文案（fast → Fast, ultrafast → Ultrafast）。
	"tierLabel": func(tier string) string {
		if tier == "" {
			return ""
		}
		return strings.ToUpper(tier[:1]) + tier[1:]
	},
	// 逐日汇总 token 列自适应 K/M 渲染（见 fmtTok）。
	"fmtM": fmtTok,
}

var pageTmpl = template.Must(template.New("index").Funcs(pageFuncs).Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{if .Name}}模型用量计量统计·{{.Name}}{{else}}模型用量计量统计{{end}}</title>
<style>
:root { color-scheme: dark; }
body { font-family: system-ui, sans-serif; background: #111318; color: #e6e6e6; font-size: .9rem; margin: 1.5rem auto 2.5rem; max-width: min(1280px, 100%); padding: 0 1.25rem; }
h1 { font-size: 1.5rem; margin: 0; }
h2 { font-size: 1.05rem; margin: .2rem 0; }
.titlerow { display: flex; align-items: center; justify-content: space-between; gap: .6rem; flex-wrap: nowrap; margin-bottom: .6rem; }
.titlerow h1 { min-width: 0; overflow-wrap: anywhere; }
.titlerow button.ghost { flex: none; }
/* 标题行下方的元信息区：套餐/查询时间/无窗口提示不再独占整卡。 */
.meta { color: #8b90a0; font-size: .78rem; margin-bottom: 1rem; }
.meta b { color: #e6e6e6; }
.card { background: #1b1e27; border: 1px solid #262b38; border-radius: 10px; padding: 1rem 1.2rem; margin-bottom: 1rem; }
/* 两栏：≥1180px 时左侧 420px rail 放窗口卡（元信息在 .layout 之外的
   标题区），右侧 main 放三张数据表；窄屏回落单栏（DOM 顺序 rail → main）。 */
@media (min-width: 1180px) {
  .layout { display: grid; grid-template-columns: 420px minmax(0, 1fr); gap: 1rem; align-items: start; }
  .rail { position: sticky; top: 1rem; }
}
/* 窗口卡：rail 420px 内自然单列，641–1179px 单栏布局时并排。 */
.windows { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(340px, 100%), 1fr)); gap: .8rem; margin-bottom: .8rem; }
.windows .card { margin-bottom: 0; }
/* 数据表：滚动容器无条件生效（两栏区表格也可能超出卡片宽度）；
   表头 sticky 只在真正放得下的宽屏启用。 */
.tblwrap { overflow-x: auto; }
.tblwrap table { min-width: 640px; }
.tblwrap th, .tblwrap td { white-space: nowrap; }
.tblwrap td.name, .tblwrap th.name { white-space: normal; overflow-wrap: break-word; min-width: 8rem; }
.tblwrap thead th { box-shadow: inset 0 -1px 0 #2a2e3a; }
@media (min-width: 1400px) {
  .tblwrap thead th { position: sticky; top: 0; background: #20242f; z-index: 2; }
}
.bar { background: #2a2e3a; border-radius: 6px; height: 10px; margin: .4rem 0; position: relative; }
.bar > div { height: 100%; border-radius: 6px; }
.muted { color: #8b90a0; font-size: .78rem; }
table { border-collapse: separate; border-spacing: 0; width: 100%; font-size: .82rem; }
td, th { padding: 6px 8px; text-align: left; border-bottom: 1px solid #2a2e3a; overflow-wrap: anywhere; }
td.r, th.r { text-align: right; font-variant-numeric: tabular-nums; }
.tag { color: #e0a030; font-size: .78rem; white-space: nowrap; }
/* 单价表档位徽章：中性灰底（类名保留测试断言）。 */
.badge { display: inline-block; font-size: .7rem; line-height: 1; padding: 2px 6px; border-radius: 999px; vertical-align: middle; }
.badge-fast, .badge-ultrafast { background: #2c303c; color: #c3c8d6; }
/* 新模型徽章：绿色系，与档位徽章同风格。 */
.badge-new { background: #1f4a2c; color: #8fe3a8; }
.badge-exhausted { background: #30213f; color: #dec5ff; }
/* 折叠区（不常用模型 + 单价表整卡）。 */
details.fold { margin-top: .6rem; }
details.fold summary { cursor: pointer; color: #8b90a0; font-size: .85rem; }
details.fold summary:hover { color: #e6e6e6; }
details.fold[open] summary { margin-bottom: .3rem; }
details.pricefold { margin-top: 0; }
details.pricefold > summary { color: #e6e6e6; font-size: 1.05rem; }
details.pricefold > summary h2 { display: inline; margin: 0; font-size: 1.05rem; }
/* 未激活标签：黄字、与标题行同字号（继承父级，不缩小）。 */
.idletag { color: #f0c94a; }
.seg { display: inline-flex; background: #2a2e3a; border-radius: 999px; padding: 3px; gap: 2px; }
.seg a { color: #a7adbd; text-decoration: none; font-size: .8rem; padding: .25rem .8rem; border-radius: 999px; }
.seg a.active { background: #4c8dff; color: #fff; font-weight: bold; }
.tick { position: absolute; top: -2px; bottom: -2px; width: 3px; border-radius: 2px; transform: translateX(-50%); z-index: 1; pointer-events: none; }
td.empty { text-align: center; }
/* 逐日表按日期交替（rowspan 分组下同日同色），hover 高亮。 */
tr.day-a td { background: #212634; }
tr.day-b td { background: #262c3c; }
tbody tr:hover td, table.zebra tbody tr:hover td { background: #2b3244; }
/* 逐日汇总合计行。 */
tr.total td { font-weight: 700; border-top: 2px solid #4a4f60; }
/* 镶边行（斑马纹）：非逐日数据表偶数行底色，比卡片底 #1b1e27 略亮一档；
   逐日表保留按日期交替的 day-a/day-b。 */
table.zebra tbody tr:nth-child(even) td { background: #212634; }
select, button.link, input.ts { background: #2a2e3a; border: 1px solid #4a4f60; color: #e6e6e6; border-radius: 6px; padding: .15rem; }
button.link { padding: .15rem .8rem; font-size: .8rem; }
button.ghost { background: #2a2e3a; border: 1px solid #4a4f60; color: #e6e6e6; border-radius: 6px; padding: .25rem .9rem; font-size: .8rem; cursor: pointer; }
button.ghost:hover { border-color: #8b90a0; background: #323749; }
button.ghost:focus-visible { outline: 2px solid #8b90a0; outline-offset: 1px; }
/* 窗口卡：标题行大数字，金额/推算两列小 KPI。 */
.whead { font-size: 1.15rem; font-weight: 600; line-height: 1.3; }
.whead .badge { margin-left: .4rem; }
.kpis { display: grid; grid-template-columns: 1fr 1fr; gap: .4rem; margin-top: .4rem; }
.kpis .klabel { display: block; color: #8b90a0; font-size: .78rem; }
.kpis .kval { font-size: .95rem; }
/* 移动端：隐藏 TTFT/速度次要列、收窄表最小宽度；右侧边框提示可横滚。 */
@media (max-width: 640px) {
  .opt { display: none; }
  .tblwrap table { min-width: 480px; }
  .tblwrap { border-right: 2px solid #4a4f60; }
  .whead { font-size: 1rem; }
}
</style>
</head>
<body>
<div class="titlerow">
  <h1>模型用量计量统计{{if .Name}} · {{.Name}}{{end}}</h1>
  <button type="button" id="forget" class="ghost">登出</button>
</div>
<div class="meta">
  <div>套餐：<b>{{.PlanType}}</b>{{if .Exhausted}} · <span class="badge badge-exhausted">账号额度已用尽</span>{{else if .Unavailable}} · <span class="tag">当前不可用</span>{{end}}</div>
  <div>查询时间：{{.FetchedAt}}</div>
  {{if not .Windows}}<div>上游未返回窗口数据</div>{{end}}
</div>
<div class="layout">
<div class="rail">
{{if .Windows}}<div class="windows">
  {{range .Windows}}
  <div class="card">
    <div class="whead">{{.Label}} · {{if .Idle}}<span class="idletag">未激活</span>{{else}}已用 {{if .HasUsed}}{{printf "%.1f" .Used}}%{{else}}—{{end}}{{if .ElapsedTxt}} · 已流逝 {{.ElapsedTxt}}{{end}}{{end}}{{if .Exhausted}} <span class="badge badge-exhausted">额度已用尽</span>{{end}}</div>
    {{if .Exhausted}}
    {{if .RecoveryLive}}<div class="muted">预计恢复剩余 <span data-reset-at="{{.ResetAtUnix}}">{{.ResetInTxt}}</span></div>{{else}}<div class="muted">{{.RecoveryTxt}}</div>{{end}}
    {{else if .Idle}}
    <div class="muted">暂无请求，将从收到请求后开始计算</div>
    {{else}}
    <div class="muted">{{if .SpanTxt}}{{.SpanTxt}}{{else}}{{if .StartTxt}}{{.StartTxt}}{{else}}—{{end}}~{{.ResetTxt}}{{end}}（剩余 {{if .ResetAtUnix}}<span data-reset-at="{{.ResetAtUnix}}">{{.ResetInTxt}}</span>{{else}}{{.ResetInTxt}}{{end}}）</div>
    {{end}}
    <div class="bar">{{if .HasElapsed}}<span class="tick" style="left:{{printf "%.1f" .ElapsedPct}}%;background:{{.TickCore}};box-shadow:0 0 0 1px {{.TickOutline}}"></span>{{end}}{{if .HasUsed}}<div style="width:{{printf "%.1f" (clampPct .Used)}}%;background:{{usedFill .Used}}{{if ge .Used 100.0}};box-shadow:inset 0 0 0 1px #8f7fb8{{end}}"></div>{{end}}</div>
    <div class="kpis">
      <div><span class="klabel">已用金额</span><span class="kval">{{.CostTxt}}{{if .FallbackNote}}　<span class="tag">含回退价</span>{{end}}</span></div>
      <div><span class="klabel">推算额度</span><span class="kval">{{.EstPoolTxt}}</span></div>
    </div>
  </div>
  {{end}}
</div>{{end}}
</div>
<div class="main">
<div class="card" id="daily-card">
  <h2>逐日汇总</h2>
  <div class="seg" style="margin:.4rem 0 .6rem">
    {{range .DayLinks}}<a href="{{.Href}}"{{if .Active}} class="active"{{end}}>{{.Label}}</a>{{end}}
  </div>
  <div class="tblwrap" tabindex="0" role="region" aria-label="逐日汇总表（可横向滚动）"><table>
    <thead><tr><th class="name">日期</th><th class="name">模型</th><th class="r">请求数</th><th class="r">输入</th><th class="r">输入（缓存）</th><th class="r">输出</th><th class="r">总计</th><th class="r">费用</th><th class="r opt">TTFT</th><th class="r opt">速度</th></tr></thead>
    <tbody>
    {{range .DailyRows}}
    <tr class="{{.RowClass}}">{{if .DateSpan}}<td rowspan="{{.DateSpan}}">{{.Date}}</td>{{end}}<td class="name">{{.Model}}{{if .CurrentPriceMissing}} <span class="tag">现价表缺此模型</span>{{end}}</td><td class="r">{{.Requests}}</td><td class="r">{{fmtM (sub .Prompt .Cached)}}</td><td class="r">{{fmtM .Cached}}</td><td class="r">{{fmtM .Completion}}</td><td class="r">{{fmtM (sum (sub .Prompt .Cached) .Cached .Completion)}}</td><td class="r">{{usd .CostMicro}}</td><td class="r opt">{{.AvgTTFTxt}}</td><td class="r opt">{{.AvgTokensPerSecTxt}}</td></tr>
    {{end}}
    {{if .DailyTotals.Has}}<tr class="total"><td colspan="2">合计</td><td class="r">{{.DailyTotals.Requests}}</td><td class="r">{{fmtM .DailyTotals.NetIn}}</td><td class="r">{{fmtM .DailyTotals.Cached}}</td><td class="r">{{fmtM .DailyTotals.Out}}</td><td class="r">{{fmtM .DailyTotals.Total}}</td><td class="r">{{usd .DailyTotals.CostMicro}}</td><td class="r opt"></td><td class="r opt"></td></tr>{{end}}
    {{if not .DailyRows}}<tr><td colspan="10" class="muted empty">本时段暂无数据</td></tr>{{end}}
    </tbody>
  </table></div>
</div>
<div class="card" id="detail-card">
  <h2>最近 20 个请求</h2>
  <div class="tblwrap" tabindex="0" role="region" aria-label="最近请求表（可横向滚动）"><table class="zebra">
    <thead><tr><th>时间</th><th class="name">模型</th><th class="r">输入</th><th class="r">输入（缓存）</th><th class="r">输出</th><th class="r">总计</th><th class="r">费用</th><th class="r">状态</th><th class="r opt">TTFT</th><th class="r opt">速度</th></tr></thead>
    <tbody>
    {{range .Detail.Rows}}
    <tr><td>{{.TS}}</td><td class="name">{{.Model}}</td><td class="r">{{sub .Prompt .Cached}}</td><td class="r">{{.Cached}}</td><td class="r">{{.Completion}}</td><td class="r">{{sum (sub .Prompt .Cached) .Cached .Completion}}</td><td class="r">{{.CostTxt}}</td><td class="r">{{.StatusTxt}}</td><td class="r opt">{{.TTFTxt}}</td><td class="r opt">{{.TokensPerSecTxt}}</td></tr>
    {{end}}
    {{if not .Detail.Rows}}<tr><td colspan="10" class="muted empty">暂无请求</td></tr>{{end}}
    </tbody>
  </table></div>
</div>
<div class="card">
<details class="fold pricefold">
  <summary><h2>模型单价表（{{len .PriceRows}}）</h2></summary>
  <div class="muted">每百万 token 金额（USD）</div>
  <div class="tblwrap" tabindex="0" role="region" aria-label="模型单价表（可横向滚动）"><table class="zebra">
    <thead><tr><th class="name">模型</th><th class="name">实际模型</th><th class="r">输入</th><th class="r">缓存</th><th class="r">输出</th></tr></thead>
    <tbody>
    {{range .PriceRows}}<tr><td class="name">{{.Model}}{{if .New}} <span class="badge badge-new">New</span>{{end}}{{if .Tag}} <span class="badge badge-{{.Tag}}">{{tierLabel .Tag}}</span>{{end}}</td><td class="name">{{.ActualTxt}}</td><td class="r">{{.InTxt}}</td><td class="r">{{.CachedTxt}}</td><td class="r">{{.OutTxt}}</td></tr>{{end}}
    </tbody>
  </table>
  {{if .PriceFoldRows}}<details class="fold">
    <summary>不常用模型（{{len .PriceFoldRows}}）</summary>
    <div class="tblwrap" tabindex="0" role="region" aria-label="不常用模型单价表（可横向滚动）"><table class="zebra">
      <thead><tr><th class="name">模型</th><th class="name">实际模型</th><th class="r">输入</th><th class="r">缓存</th><th class="r">输出</th></tr></thead>
      <tbody>
      {{range .PriceFoldRows}}<tr><td class="name">{{.Model}}{{if .Tag}} <span class="badge badge-{{.Tag}}">{{tierLabel .Tag}}</span>{{end}}</td><td class="name">{{.ActualTxt}}</td><td class="r">{{.InTxt}}</td><td class="r">{{.CachedTxt}}</td><td class="r">{{.OutTxt}}</td></tr>{{end}}
      </tbody>
    </table></div>
  </details>{{end}}
  </details>
</div>
</div>
</div>
<script>
// 倒计时走时：每秒全量扫描 [data-reset-at]（SPA-lite 局部替换
// innerHTML 后重新扫描也覆盖），格式与服务端 fmtDur 一致；切回前台
// 时经 visibilitychange 立即补一次刷新。
(function() {
  function fmtDur(sec) {
    if (sec <= 0) return '已重置/即将重置';
    var h = Math.floor(sec / 3600);
    if (h > 24) return Math.floor(h / 24) + 'd ' + (h % 24) + 'h';
    var m = Math.floor(sec / 60) % 60, s = sec % 60;
    return h + 'h ' + m + 'm ' + s + 's';
  }
  function refresh() {
    var now = Math.floor(Date.now() / 1000);
    var els = document.querySelectorAll('[data-reset-at]');
    for (var i = 0; i < els.length; i++) {
      var at = parseInt(els[i].getAttribute('data-reset-at'), 10);
      if (!at) continue;
      els[i].textContent = fmtDur(at - now);
    }
  }
  setInterval(refresh, 1000);
  document.addEventListener('visibilitychange', refresh);
})();
// Auth lives in the HttpOnly gq_auth cookie set by the server's
// token-exchange redirect — the credential itself never appears in the
// page source. Logout clears the cookie (empty value + Max-Age=0, same
// request-directory default path as the set) and any legacy
// localStorage token from older deployments.
document.getElementById('forget').addEventListener('click', function(ev) {
  ev.preventDefault();
  document.cookie = 'gq_auth=; Max-Age=0';
  try { localStorage.removeItem('gq_token_' + location.host); } catch (e) {}
  location.replace(location.pathname);
});
// SPA-lite: range/detail/daily queries without a full page load. The
// handlers live on document (delegation), so they keep working after
// each section swap. Query-only hrefs ("?...") resolve against the
// current path, matching the server-side qhref discipline. On any
// failure (network / non-200) fall back to plain navigation so error
// pages (login, 400) still render as before.
(function() {
  var IDS = ['detail-card', 'daily-card'];
  function swap(url) {
    fetch(url)
      .then(function(r) { if (!r.ok) throw new Error('http ' + r.status); return r.text(); })
      .then(function(html) {
        var doc = new DOMParser().parseFromString(html, 'text/html');
        IDS.forEach(function(id) {
          var cur = document.getElementById(id), fresh = doc.getElementById(id);
          if (cur && fresh) cur.innerHTML = fresh.innerHTML;
        });
        history.replaceState(null, '', url);
      })
      .catch(function() { location.href = url; });
  }
  document.addEventListener('submit', function(ev) {
    var form = ev.target;
    if ((form.getAttribute('method') || 'get').toLowerCase() !== 'get') return;
    ev.preventDefault();
    swap(location.pathname + '?' + new URLSearchParams(new FormData(form)).toString());
  });
  document.addEventListener('click', function(ev) {
    var a = ev.target.closest ? ev.target.closest('a[href^="?"]') : null;
    if (!a) return;
    ev.preventDefault();
    swap(location.pathname + a.getAttribute('href'));
  });
})();
</script>
</body>
</html>
`))

var loginTmpl = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>gptquota - 输入凭证</title>
<style>
:root { color-scheme: dark; }
body { font-family: system-ui, sans-serif; background: #111318; color: #e6e6e6; margin: 4rem auto; max-width: 480px; padding: 0 1rem; }
.card { background: #1b1e27; border-radius: 10px; padding: 1rem 1.2rem; }
input[type=text] { width: 100%; box-sizing: border-box; padding: .4rem; margin: .4rem 0; background: #2a2e3a; border: 1px solid #4a4f60; color: #e6e6e6; border-radius: 6px; }
button { padding: .4rem 1.2rem; }
.muted { color: #8b90a0; font-size: .85rem; }
</style>
</head>
<body>
<div class="card">
  <h1>模型用量计量统计{{if .Name}} · {{.Name}}{{end}}</h1>
  {{if .BadToken}}<p class="muted">凭证无效，请重新输入（已自动清除本机记忆的凭证）。</p>{{end}}
  <form method="get" action="">
    <input type="text" name="token" placeholder="访问 token" autofocus autocomplete="off">
    <button type="submit">进入</button>
  </form>
  <p class="muted">输入 token 后将以 HttpOnly cookie 记忆 30 天（浏览器内有效，不写入页面）。也可收藏带 ?token= 的地址，进入时会自动换成 cookie 并清掉地址栏中的 token。</p>
</div>
<script>
// Legacy cleanup: older deployments stored the token in localStorage
// (gq_token_<host>). Remove it if present; the session cookie handles
// re-entry now.
(function() {
  try {
    localStorage.removeItem('gq_token_' + location.host);
  } catch (e) {}
})();
</script>
</body>
</html>
`))

func fmtDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	h := int(d.Hours())
	if h > 24 {
		return fmt.Sprintf("%dd %dh", h/24, h%24)
	}
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	return fmt.Sprintf("%dh %dm %ds", h, m, s)
}

// qhref builds a QUERY-ONLY relative URL ("?a=b") from the current query
// params, applying mut. A query-only reference resolves against the
// browser's current URL, so the page works identically at the root and
// behind any reverse proxy — prefix-stripping (upstream sees "/") or
// not ("/tenant/") — without the server ever needing to know its public
// path.
func qhref(q url.Values, mut func(url.Values)) string {
	q2 := make(url.Values, len(q))
	for k, v := range q {
		q2[k] = append([]string(nil), v...)
	}
	q2.Del("format") // legacy param no longer used; never carry it in links
	if mut != nil {
		mut(q2)
	}
	return "?" + q2.Encode()
}

// localMidnight returns midnight of now's calendar day in quotaTZ.
func localMidnight(now time.Time) time.Time {
	n := now.In(quotaTZ)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, quotaTZ)
}

// renderWindow formats one MeterWindow (API values) for the page.
func renderWindow(mw MeterWindow, now time.Time) pageWindow {
	pw := pageWindow{
		Kind:       mw.Kind,
		CostTxt:    fmtUSD(mw.MeteredCostMicro),
		EstPoolTxt: "N/A",
	}
	switch mw.Kind {
	case "primary":
		pw.Label = "5小时额度"
	case "secondary":
		pw.Label = "周额度"
	}
	if mw.UsedPercent != nil {
		pw.HasUsed = true
		pw.Used = *mw.UsedPercent
		pw.Exhausted = pw.Used >= 100
	}
	if mw.EstPoolCostMicro != nil {
		// micro stored as float upstream; the sub-micro remainder is
		// far below display precision.
		pw.EstPoolTxt = fmtUSD(int64(*mw.EstPoolCostMicro))
	}
	if !pw.Exhausted && mw.ResetAfterSecs != nil && mw.WindowSeconds != nil && *mw.ResetAfterSecs >= *mw.WindowSeconds {
		pw.Idle = true
	}
	if mw.ResetAt != nil {
		pw.ResetAtUnix = *mw.ResetAt
		resetAt := time.Unix(*mw.ResetAt, 0)
		pw.ResetTxt = resetAt.In(quotaTZ).Format("01-02 15:04")
		// 短窗口（<1天，如 5 小时额度）只写 HH:mm；跨天在结束时刻后加 (+1)。
		if mw.StartedAt != nil && mw.WindowSeconds != nil && *mw.WindowSeconds < 86400 {
			pw.SpanTxt = time.Unix(*mw.StartedAt, 0).In(quotaTZ).Format("15:04") +
				"~" + resetAt.In(quotaTZ).Format("15:04")
			if resetAt.In(quotaTZ).Day() != time.Unix(*mw.StartedAt, 0).In(quotaTZ).Day() {
				pw.SpanTxt += "(+1)"
			}
		}
		if resetAt.After(now) {
			// 倒计时是上游事实（reset_at），与本地是否已有计量无关。
			pw.ResetInTxt = fmtDur(resetAt.Sub(now))
			if pw.Exhausted {
				pw.RecoveryTxt = "预计恢复剩余 " + pw.ResetInTxt
				// 恢复倒计时未到点：模板挂 data-reset-at 让页面 JS 走时；
				// 已到点/未知保持纯文本。
				pw.RecoveryLive = true
			}
		} else {
			pw.ResetInTxt = "已重置/即将重置"
			if pw.Exhausted {
				pw.RecoveryTxt = "重置时间已到，刷新确认"
			}
		}
		if mw.StartedAt != nil {
			pw.StartTxt = time.Unix(*mw.StartedAt, 0).In(quotaTZ).Format("01-02 15:04")
		}
		// 已流逝比例：(now − started_at) / window_seconds，与已用百分比对照。
		if mw.StartedAt != nil && mw.WindowSeconds != nil && *mw.WindowSeconds > 0 {
			elapsed := now.Sub(time.Unix(*mw.StartedAt, 0)).Seconds()
			if elapsed < 0 {
				elapsed = 0
			}
			if elapsed > float64(*mw.WindowSeconds) {
				elapsed = float64(*mw.WindowSeconds)
			}
			pw.ElapsedPct = elapsed / float64(*mw.WindowSeconds) * 100
			pw.HasElapsed = true
			pw.ElapsedTxt = fmt.Sprintf("%.1f", pw.ElapsedPct) + "%"
			// 刻线深浅芯：按刻线落在填充内/外自适应（见 tickColors）。
			pw.TickCore, pw.TickOutline = tickColors(pw.HasUsed, pw.Used, pw.ElapsedPct)
		}
	} else if pw.Exhausted {
		pw.RecoveryTxt = "恢复时间未知"
	}
	for _, mu := range mw.Models {
		if mu.CurrentPriceMissing {
			pw.FallbackNote = true
			break
		}
	}
	return pw
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	// Serve the index on any path this handler receives (the mux mounts it
	// at "/"). Reverse proxies may forward an unstripped subpath
	// (e.g. /tenant/); 404ing those would strand users once links are made
	// path-relative. Non-GET methods and unknown subpaths still reach here
	// but render the same token-gated index.
	// ?token= entry: a valid token is exchanged for an HttpOnly session
	// cookie and the client is redirected to the same URL without the
	// token (clean address bar, credential never kept in page source or
	// history). An invalid token renders the login page with the
	// bad-token notice, exactly as before.
	q := r.URL.Query()
	if qt := q.Get("token"); qt != "" {
		if !s.validToken(qt) {
			s.renderLogin(w, true)
			return
		}
		if cookieSafe(qt) {
			http.SetCookie(w, &http.Cookie{
				Name:     authCookieName,
				Value:    qt,
				MaxAge:   int(authCookieMaxAge),
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				// No Path (browser defaults to the request-URL directory →
				// tenant-scoped behind a prefix proxy) and no Secure (the
				// dashboard may be reached over plain HTTP on a loopback
				// admin port; add Secure at the TLS reverse proxy).
			})
			q.Del("token")
			// Redirect Location must be a QUERY-ONLY relative reference
			// ("?days=3"): the browser resolves it against its current
			// URL, so the public prefix (/tenant/_status/cpa/) survives even
			// though a stripping reverse proxy leaves the server seeing
			// r.URL.Path == "/". An absolute path ("/" or r.URL.Path)
			// would land on the site root behind such a proxy (404).
			loc := (&url.URL{RawQuery: q.Encode()}).String()
			if loc == "" {
				loc = "?" // same URL with an empty query
			}
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusFound)
			return
		}
		// Cookie-unsafe token bytes: keep the legacy direct render
		// (auth still via ?token=); do not set a corrupted cookie.
	}
	if !s.CheckToken(r) {
		s.renderLogin(w, false)
		return
	}
	now := s.opt.Now()
	u, err := s.fetchLive(r.Context())
	if err != nil {
		// Same classification as /usage (was: every fetchLive failure
		// flattened into a bare 502, so auth loss, timeouts, upstream
		// status and decode errors were indistinguishable on the page
		// and in nginx access logs).
		writeFetchErr(w, err)
		return
	}
	m := s.BuildMeter(u)
	rateLimit := u.RateLimit // Parse requires rate_limit on every successful fetch.
	data := pageData{
		PlanType:    u.PlanType,
		Exhausted:   rateLimit.LimitReached != nil && *rateLimit.LimitReached,
		Unavailable: rateLimit.Allowed != nil && !*rateLimit.Allowed,
		FetchedAt:   now.In(quotaTZ).Format("2006-01-02 15:04:05"),
		GeneratedAt: now.In(quotaTZ).Format("2006-01-02 15:04:05"),
		Name:        s.opt.DisplayName,
	}
	// (a+b) window cards: thin rendering of the /usage meter values.
	for _, mw := range m.Windows {
		data.Windows = append(data.Windows, renderWindow(mw, now))
	}
	// Daily-summary range: ONLY the 4 fixed presets (今天/近3/近7/近14天),
	// carried by the "days" param. Each preset maps to a natural-day span
	// in quotaTZ: 今天 = [midnight, next midnight); 近N天 = N calendar days
	// including today.
	days := q.Get("days")
	daySince := func(n int) time.Time { // midnight −(n−1)d
		return localMidnight(now).AddDate(0, 0, -(n - 1))
	}
	dayPreset := map[string]struct {
		Label string
		Since time.Time
		Until time.Time // zero = now (unbounded)
	}{
		"":   {"今天", localMidnight(now), localMidnight(now).AddDate(0, 0, 1)},
		"3":  {"近3天", daySince(3), time.Time{}},
		"7":  {"近7天", daySince(7), time.Time{}},
		"14": {"近14天", daySince(14), time.Time{}},
	}
	cur, ok := dayPreset[days]
	if !ok {
		cur = dayPreset[""]
	}
	for _, key := range []string{"", "3", "7", "14"} {
		p := dayPreset[key]
		href := qhref(q, func(v url.Values) {
			v.Del("days")
			v.Del("page")
			v.Del("model")
			if key != "" {
				v.Set("days", key)
			}
		})
		data.DayLinks = append(data.DayLinks, pageDayLink{Label: p.Label, Href: href, Active: p.Label == cur.Label})
	}
	// (c) request detail: DECOUPLED from the daily range — always the
	// latest 20 requests, no model/time filter. Call the shared builder
	// with a bare query (token is irrelevant to it).
	reqs, err := s.buildUsageRequests(url.Values{})
	if err != nil {
		writeQueryErr(w, err)
		return
	}
	d := &data.Detail
	d.Total = reqs.Total
	for _, row := range reqs.Requests {
		tsTxt := row.TS
		if t, err := time.Parse("2006-01-02T15:04:05.000000000Z07:00", row.TS); err == nil {
			tsTxt = t.In(quotaTZ).Format("01-02 15:04:05")
		}
		d.Rows = append(d.Rows, requestRow{
			TS: tsTxt, Model: row.Model, Prompt: row.PromptTokens, Cached: row.CachedTokens,
			Completion: row.CompletionTokens, CostTxt: fmtUSD(row.CostMicro),
			Complete: row.UsageComplete, StatusTxt: statusTxt(row.Status, row.UsageComplete),
			TTFTxt: formatSecs(row.TTFTS), TokensPerSecTxt: formatRate(row.TokensPerSec),
		})
	}
	if d.Rows == nil {
		d.Rows = []requestRow{}
	}
	d.Models = reqs.Models
	d.HasPrev = reqs.Page > 1
	d.HasNext = reqs.Page < reqs.Pages
	page := reqs.Page
	d.PrevHref = qhref(q, func(v url.Values) { v.Set("page", fmt.Sprintf("%d", page-1)) })
	d.NextHref = qhref(q, func(v url.Values) { v.Set("page", fmt.Sprintf("%d", page+1)) })
	// (d) daily aggregation (quotaTZ day × model), driven by the fixed
	// preset span above (never raw from/to).
	dq := url.Values{}
	dq.Set("from", cur.Since.In(quotaTZ).Format(time.RFC3339))
	if !cur.Until.IsZero() {
		dq.Set("to", cur.Until.In(quotaTZ).Format(time.RFC3339))
	}
	daily, err := s.buildUsageDaily(dq)
	if err != nil {
		writeQueryErr(w, err)
		return
	}
	var totals pageDailyTotals
	for i, day := range daily.Days {
		class := "day-a"
		if i%2 == 1 {
			class = "day-b"
		}
		for j, mu := range day.Models {
			r := pageDayModelRow{
				Date: day.Date, RowClass: class, DailyModelUsage: mu,
				AvgTTFTxt: formatSecs(mu.AvgTTFTS), AvgTokensPerSecTxt: formatRate(mu.AvgTokensPerSec),
			}
			if j == 0 {
				r.DateSpan = len(day.Models)
			}
			data.DailyRows = append(data.DailyRows, r)
			totals.Requests += mu.Requests
			totals.NetIn += mu.Prompt - mu.Cached
			totals.Cached += mu.Cached
			totals.Out += mu.Completion
			totals.CostMicro += mu.CostMicro
		}
	}
	if len(data.DailyRows) > 0 {
		totals.Total = totals.NetIn + totals.Cached + totals.Out
		totals.Has = true
		data.DailyTotals = totals
	}
	// (e) price table, driven by the configured price snapshot and
	// alias set (v0.2.0: no hard-coded catalogue). Layout: configured
	// aliases first (base → fast → ultrafast, list order inside each
	// group, "实际模型" column showing the alias target), then every
	// remaining non-zero price entry sorted by input price (desc) then
	// name. Zero-priced entries stay hidden. A real-model key that is
	// the exact (target, tier, price) mirror of an enabled tiered alias
	// (i.e. the catalogue key target+"-"+tier at the alias's identical
	// price) is deduplicated via a full-tuple set — several aliases may
	// share a target+tier at different prices; the bare target row (and
	// any key that is itself some alias's target) is never deduplicated.
	// With no aliases configured there is nothing to map or dedupe.
	for _, tag := range []string{"", "fast", "ultrafast"} {
		for _, e := range s.opt.Aliases.All() {
			if e.Tier != tag {
				continue
			}
			p, ok := s.opt.Prices.Model(e.Alias)
			if !ok || (p.InMicro == 0 && p.CachedMicro == 0 && p.OutMicro == 0) {
				continue
			}
			data.PriceRows = append(data.PriceRows, pagePriceRow{
				Model: e.Alias, ActualTxt: e.Model, Tag: e.Tier,
				InTxt:     fmt.Sprintf("%.2f", float64(p.InMicro)/1e6),
				CachedTxt: fmt.Sprintf("%.2f", float64(p.CachedMicro)/1e6),
				OutTxt:    fmt.Sprintf("%.2f", float64(p.OutMicro)/1e6),
			})
		}
	}
	aliasNames := map[string]bool{}
	aliasTargets := map[string]bool{}
	// A real-model row is deduplicated ONLY when it is the exact
	// tiered mirror of an enabled alias: the catalogue key named
	// target+"-"+tier (e.g. the alias example-alias-beta-fast → example-model-6-beta hides
	// the real mirror key example-model-6-beta-fast) at the alias's identical
	// three-bucket price. The dedup key is therefore the FULL tuple
	// (target, tier, price) — never price alone, never target+price
	// without the tier, and never (target, tier) without the price:
	// two aliases may legitimately share a target+tier at DIFFERENT
	// prices (quick-a → m/fast @P1, quick-b → m/fast @P2), and then
	// the catalogue mirror m-fast@P1 must only hide behind quick-a,
	// not depend on map iteration order. A catalogue key that is
	// itself the TARGET of another enabled alias (bare or tiered) is
	// never deduplicated: the bare-target row is a standing promise
	// (the page lists every purchasable real model) and its price can
	// legitimately equal a tiered alias's mirror price.
	type tieredMirrorKey struct {
		target string
		tier   string
		price  prices.ModelPrice
	}
	tieredMirrors := map[tieredMirrorKey]bool{}
	for _, e := range s.opt.Aliases.All() {
		aliasNames[e.Alias] = true
		aliasTargets[e.Model] = true
		if e.Tier != "" {
			if p, ok := s.opt.Prices.Model(e.Alias); ok {
				tieredMirrors[tieredMirrorKey{target: e.Model, tier: e.Tier, price: p}] = true
			}
		}
	}
	isTieredMirror := func(n string, p prices.ModelPrice) bool {
		if aliasTargets[n] {
			return false // a target of another alias always keeps its row
		}
		for _, tier := range []string{"fast", "ultrafast"} {
			suffix := "-" + tier
			if !strings.HasSuffix(n, suffix) {
				continue
			}
			if tieredMirrors[tieredMirrorKey{target: strings.TrimSuffix(n, suffix), tier: tier, price: p}] {
				return true
			}
		}
		return false
	}
	snap := s.opt.Prices.Snapshot()
	// Bare-model split: 主区白名单制 —— 只保留白名单声明的常用裸模型
	// （顺序即展示顺序：最新一代在前带 New 徽章，其后按代际由新到旧、
	// 同代先旗舰后小模型）；其余裸模型（含 example-model-5-delta-ultrafast、
	// example-model-5-beta 等）一律进「不常用模型」折叠区，折叠区内维持输入价
	// 降序、同价按名字典序。白名单成员仍受零价过滤与 mirror dedupe
	// 约束（被过滤/去重时不展示）。
	// 共享白名单（internal/aliases.CommonBareModels）：价格页主区与
	// /v1/models 过滤共用同一份定义，避免两处硬编码漂移。
	inMain := map[string]bool{}
	for _, n := range aliases.CommonBareModels {
		inMain[n] = true
	}
	mainRest, foldRest := make([]string, 0, len(aliases.CommonBareModels)), make([]string, 0, len(snap))
	for n, p := range snap {
		if aliasNames[n] {
			continue
		}
		if p.InMicro == 0 && p.CachedMicro == 0 && p.OutMicro == 0 {
			continue // zero-priced models (operator decision) stay off the page
		}
		if isTieredMirror(n, p) {
			continue // exact (target, tier, price) mirror of an enabled tiered alias
		}
		if inMain[n] {
			mainRest = append(mainRest, n)
		} else {
			foldRest = append(foldRest, n)
		}
	}
	rank := map[string]int{}
	for i, n := range aliases.CommonBareModels {
		rank[n] = i
	}
	sort.SliceStable(mainRest, func(i, j int) bool {
		return rank[mainRest[i]] < rank[mainRest[j]]
	})
	sort.Slice(foldRest, func(i, j int) bool {
		pi, pj := snap[foldRest[i]], snap[foldRest[j]]
		if pi.InMicro != pj.InMicro {
			return pi.InMicro > pj.InMicro
		}
		return foldRest[i] < foldRest[j]
	})
	for _, n := range mainRest {
		p := snap[n]
		data.PriceRows = append(data.PriceRows, pagePriceRow{
			Model: n, ActualTxt: "—",
			InTxt:     fmt.Sprintf("%.2f", float64(p.InMicro)/1e6),
			CachedTxt: fmt.Sprintf("%.2f", float64(p.CachedMicro)/1e6),
			OutTxt:    fmt.Sprintf("%.2f", float64(p.OutMicro)/1e6),
			New:       strings.HasPrefix(n, "example-model-8-"),
		})
	}
	for _, n := range foldRest {
		p := snap[n]
		data.PriceFoldRows = append(data.PriceFoldRows, pagePriceRow{
			Model: n, ActualTxt: "—",
			InTxt:     fmt.Sprintf("%.2f", float64(p.InMicro)/1e6),
			CachedTxt: fmt.Sprintf("%.2f", float64(p.CachedMicro)/1e6),
			OutTxt:    fmt.Sprintf("%.2f", float64(p.OutMicro)/1e6),
		})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	pageTmpl.Execute(w, data) //nolint:errcheck
}

func (s *Server) renderLogin(w http.ResponseWriter, badToken bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if badToken {
		w.WriteHeader(http.StatusUnauthorized)
	}
	loginTmpl.Execute(w, map[string]bool{"BadToken": badToken}) //nolint:errcheck
}
