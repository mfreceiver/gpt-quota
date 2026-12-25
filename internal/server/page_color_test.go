package server

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// 锚点样本与 quotaScaleColors 的既有定值逐行核对。
func TestQuotaScaleColorsAnchors(t *testing.T) {
	want := map[int]string{
		0: "#008A23", 1: "#008A23", 50: "#309210", 75: "#F5C40D",
		76: "#F7BD00", 80: "#FBA100", 99: "#9C002F", 100: "#960330",
	}
	for i, c := range want {
		if quotaScaleColors[i] != c {
			t.Errorf("quotaScaleColors[%d] = %s, want %s", i, quotaScaleColors[i], c)
		}
	}
	if len(quotaScaleColors) != 101 {
		t.Fatalf("len(quotaScaleColors) = %d, want 101", len(quotaScaleColors))
	}
	for i, c := range quotaScaleColors {
		if !strings.HasPrefix(c, "#") || len(c) != 7 {
			t.Errorf("quotaScaleColors[%d] = %q: not a #RRGGBB literal", i, c)
		}
	}
}

func TestUsedFillColor(t *testing.T) {
	cases := []struct {
		used float64
		want string
	}{
		{0, "#008A23"},     // 下边界 → 色标 0
		{-5, "#008A23"},    // 负值夹紧 → 色标 0
		{0.9, "#008A23"},   // floor → 0
		{50.9, "#309210"},  // floor(50.9)=50
		{99.9, "#9C002F"},  // floor → 99，绝不能提前终态紫墨
		{100, "#30213F"},   // 原始 used>=100 → 终态紫墨
		{100.0, "#30213F"}, // 恰好 100
		{120, "#30213F"},   // 超 100 → 终态紫墨
	}
	for _, c := range cases {
		if got := usedFillColor(c.used); got != c.want {
			t.Errorf("usedFillColor(%v) = %s, want %s", c.used, got, c.want)
		}
	}
}

func TestClampPct(t *testing.T) {
	for v, want := range map[float64]float64{-3: 0, 0: 0, 42.5: 42.5, 100: 100, 250: 100} {
		if got := clampPct(v); got != want {
			t.Errorf("clampPct(%v) = %v, want %v", v, got, want)
		}
	}
}

// tick 深浅芯自适应：填充内按填充深浅反选，轨道侧/边界/未知用量固定浅芯+深描边。
func TestTickColors(t *testing.T) {
	cases := []struct {
		name                  string
		hasUsed               bool
		used, elapsed         float64
		wantCore, wantOutline string
	}{
		{"绿填充内(5/2)", true, 5, 2, tickDarkCore, tickLightCore},
		{"黄橙填充内(80/60)", true, 80, 60, tickDarkCore, tickLightCore},
		{"红填充内(95/60)", true, 95, 60, tickLightCore, tickDarkEdge},
		{"91.9填充内仍浅填充", true, 91.9, 50, tickDarkCore, tickLightCore},
		{"92填充内起浅芯", true, 92, 50, tickLightCore, tickDarkEdge},
		{"紫墨终态内(100/99)", true, 100, 99, tickLightCore, tickDarkEdge},
		{"轨道侧(5/29)", true, 5, 29, tickLightCore, tickDarkEdge},
		{"边界elapsed==used视作轨道", true, 50, 50, tickLightCore, tickDarkEdge},
		{"0填充", true, 0, 0, tickLightCore, tickDarkEdge},
		{"未知用量", false, 0, 40, tickLightCore, tickDarkEdge},
		{"负用量", true, -3, 1, tickLightCore, tickDarkEdge},
		{"超100夹紧内", true, 120, 99, tickLightCore, tickDarkEdge},
	}
	for _, c := range cases {
		core, outline := tickColors(c.hasUsed, c.used, c.elapsed)
		if core != c.wantCore || outline != c.wantOutline {
			t.Errorf("%s: tickColors(%v,%v,%v) = (%s,%s), want (%s,%s)",
				c.name, c.hasUsed, c.used, c.elapsed, core, outline, c.wantCore, c.wantOutline)
		}
	}
}

func renderPageTmpl(t *testing.T, w pageWindow) string {
	t.Helper()
	var buf bytes.Buffer
	data := pageData{PlanType: "p", Windows: []pageWindow{w}}
	if err := pageTmpl.Execute(&buf, data); err != nil {
		t.Fatalf("template execute: %v", err)
	}
	return buf.String()
}

func barMustContain(t *testing.T, html, sub string) {
	t.Helper()
	if !strings.Contains(html, sub) {
		t.Errorf("output missing %q\nhtml: %s", sub, html)
	}
}

func barMustNotContain(t *testing.T, html, sub string) {
	t.Helper()
	if strings.Contains(html, sub) {
		t.Errorf("output must not contain %q", sub)
	}
}

// barSnippet 截取 .bar 容器附近的 HTML，用于只在条形范围内断言。
func barSnippet(t *testing.T, html string) string {
	t.Helper()
	i := strings.Index(html, `class="bar"`)
	if i < 0 {
		t.Fatalf("no bar in html: %s", html)
	}
	end := i + 260
	if end > len(html) {
		end = len(html)
	}
	return html[i:end]
}

func TestBarRendering(t *testing.T) {
	// 常规：已知用量+已知流逝 → 填充按色标、tick 深芯自适应、无说明文字。
	html := renderPageTmpl(t, pageWindow{
		Used: 50.9, HasUsed: true, ElapsedPct: 43.2, HasElapsed: true, ElapsedTxt: "43.2%",
		TickCore: tickDarkCore, TickOutline: tickLightCore,
	})
	barMustContain(t, html, `class="bar"`)
	barMustContain(t, html, `width:50.9%;background:#309210`)
	barMustContain(t, html, `class="tick" style="left:43.2%;background:#050505;box-shadow:0 0 0 1px #F1F5F9"`)
	// 刻线在填充上层且不被容器裁切：bar 无 overflow:hidden，tick 有 z-index。
	barMustNotContain(t, html, "overflow: hidden; margin")
	barMustNotContain(t, html, "ZgotmplZ")
	// 用户裁定：用量条不做任何说明解释。
	for _, banned := range []string{"蓝条", "橙线", "用量快于时间", "用量慢于时间", "与时间同步"} {
		barMustNotContain(t, html, banned)
	}

	// 终态：原始 used >= 100 → 紫墨；宽度夹紧 100；细浅色内描边区分满条边界。
	html = renderPageTmpl(t, pageWindow{Used: 120, HasUsed: true})
	barMustContain(t, html, `width:100.0%;background:#30213F;box-shadow:inset 0 0 0 1px #8f7fb8`)

	// 99.9：不提前终态，也无终态内描边。
	html = renderPageTmpl(t, pageWindow{Used: 99.9, HasUsed: true})
	barMustContain(t, html, `background:#9C002F`)
	barMustNotContain(t, html, "#30213F")
	barMustNotContain(t, html, "inset 0 0 0 1px")

	// 负值：夹紧宽度 0，色标 0。
	html = renderPageTmpl(t, pageWindow{Used: -3, HasUsed: true})
	barMustContain(t, html, `width:0.0%;background:#008A23`)

	// 未知用量：不画有色填充，也不画填充 div（不伪造用量）——只检查 bar 片段，
	// 全页 CSS/viewport 也含 "width:" 字样。tick 走轨道侧浅芯。
	html = renderPageTmpl(t, pageWindow{ElapsedPct: 10, HasElapsed: true, TickCore: tickLightCore, TickOutline: tickDarkEdge})
	barMustContain(t, html, `class="bar"`)
	barMustContain(t, html, `class="tick" style="left:10.0%;background:#F1F5F9;box-shadow:0 0 0 1px #111318"`)
	bar := barSnippet(t, html)
	barMustNotContain(t, bar, `style="width:`) // 无填充 div（不伪造用量）
	barMustNotContain(t, bar, "width:")

	// 未知时间：不画 tick。
	html = renderPageTmpl(t, pageWindow{Used: 40, HasUsed: true})
	barMustNotContain(t, html, "class=\"tick\"")

	// elapsed 边界 0 / 100：tick 存在（不被裁切由 CSS 层保证）。
	for _, pct := range []float64{0, 100} {
		html = renderPageTmpl(t, pageWindow{Used: 10, HasUsed: true, ElapsedPct: pct, HasElapsed: true})
		barMustContain(t, html, "class=\"tick\"")
		barMustNotContain(t, html, "ZgotmplZ")
	}

	// Idle：黄字点分隔标题 + 空进度条（track 有、fill 无、无刻度）。
	html = renderPageTmpl(t, pageWindow{Idle: true, Label: "5小时额度"})
	barMustContain(t, html, `5小时额度 · <span class="idletag">未激活</span>`)
	barMustContain(t, html, `class="bar"`)
	barMustNotContain(t, html, `class="tick"`)
	idleBar := barSnippet(t, html)
	barMustNotContain(t, idleBar, "width:")
	barMustContain(t, html, ".idletag { color: #f0c94a; }")
}

// renderWindow → pageTmpl 串联：TickCore/TickOutline 必须由 renderWindow 实际
// 设置（防手工设字段测试仍绿、真实路径漏赋值）。
func TestRenderWindowSetsTickColors(t *testing.T) {
	used, start, span := 80.0, int64(1_000_000), int64(18000) // 50% elapsed
	reset := start + span
	core, outline := tickColors(true, used, 50)
	mw := MeterWindow{
		Kind: "primary", UsedPercent: &used,
		ResetAt: &reset, WindowSeconds: &span, StartedAt: &start,
	}
	pw := renderWindow(mw, time.Unix(start+span/2, 0))
	if !pw.HasElapsed || pw.ElapsedPct != 50 {
		t.Fatalf("ElapsedPct = %v (hasElapsed=%v), want 50", pw.ElapsedPct, pw.HasElapsed)
	}
	if pw.TickCore != core || pw.TickOutline != outline {
		t.Fatalf("renderWindow tick = (%s,%s), want (%s,%s)", pw.TickCore, pw.TickOutline, core, outline)
	}
	html := renderPageTmpl(t, pw)
	barMustContain(t, html, `class="tick" style="left:50.0%;background:`+core+`;box-shadow:0 0 0 1px `+outline)

	// 缺 StartedAt（未知时间）：无 tick，颜色字段为零值也不渲染。
	mw.StartedAt = nil
	pw = renderWindow(mw, time.Unix(start+span/2, 0))
	if pw.HasElapsed {
		t.Fatal("HasElapsed should be false without StartedAt")
	}
	barMustNotContain(t, renderPageTmpl(t, pw), "class=\"tick\"")
}

// 模板 CSS 回归：刻线置于填充上层（z-index），颜色全部内联自适应（基础规则
// 无固定色），bar 不裁切子元素，旧三档/蓝色/固定橙刻线已删。
func TestBarCSS(t *testing.T) {
	var buf bytes.Buffer
	if err := pageTmpl.Execute(&buf, pageData{}); err != nil {
		t.Fatal(err)
	}
	css := buf.String()
	barMustContain(t, css, ".bar { background: #2a2e3a; border-radius: 6px; height: 10px; margin: .4rem 0; position: relative; }")
	i := strings.Index(css, ".tick {")
	if i < 0 {
		t.Fatal("no .tick rule")
	}
	tickRule := css[i : strings.Index(css[i:], "}")+i]
	barMustContain(t, tickRule, "z-index: 1")
	barMustNotContain(t, tickRule, "background") // 刻线颜色内联自适应
	barMustNotContain(t, tickRule, "box-shadow") // 描边内联自适应
	barMustNotContain(t, tickRule, "#e0a030")    // 固定橙刻线已删（.note/.tag 的橙不受影响）
	barMustNotContain(t, css, ".bar > div.warn")
	barMustNotContain(t, css, ".bar > div.full")
	barMustNotContain(t, css, "#4c8dff\") }") // 旧蓝色默认填充已删
}
