package server

import "math"

// 用量填充色标：0–100 每整数一个 sRGB 定值（101 点查表，无插值）。
// 取值方式：在 OKLCH 色彩空间做分段映射（色相/明度随用量推进），
// 饱和度用 chroma bisection 收敛到 sRGB 色域内，再固化为 sRGB 定值。
// 样本锚点：0=#008A23，50=#309210，75=#F5C40D，80=#FBA100，99=#9C002F，
// 100=#960330（但用量 100% 用下方终态紫墨）。
var quotaScaleColors = [101]string{
	"#008A23", "#008A23", "#008A22", "#008A21", "#008A21", "#008B20",
	"#008B1F", "#008B1F", "#008B1E", "#008B1D", "#008B1C", "#008C1C",
	"#008C1B", "#018C1A", "#028C1A", "#048C1A", "#068C1A", "#078C19",
	"#098C19", "#0B8C19", "#0C8C19", "#0E8D19", "#0F8D18", "#108D18",
	"#128D18", "#138D18", "#158D17", "#168D17", "#188E17", "#198E17",
	"#1B8E16", "#1C8E16", "#1D8E16", "#1F8F15", "#208F15", "#218F15",
	"#228F15", "#238F14", "#259014", "#269014", "#279013", "#289013",
	"#299013", "#2A9113", "#2B9112", "#2C9112", "#2D9112", "#2E9111",
	"#2F9211", "#2F9211", "#309210", "#3E950B", "#4A9705", "#549A00",
	"#5E9D00", "#689F00", "#71A200", "#7AA400", "#82A700", "#8AAA00",
	"#92AC00", "#99AE00", "#A0B000", "#A6B200", "#ADB400", "#B3B600",
	"#BAB800", "#C0BA00", "#C7BC00", "#CDBE00", "#D4C000", "#DBC100",
	"#E1C200", "#E8C300", "#EFC302", "#F5C40D", "#F7BD00", "#F8B600",
	"#F9AF00", "#FAA800", "#FBA100", "#FA9800", "#F98F00", "#F98500",
	"#F97B00", "#F97000", "#F86600", "#F75A00", "#F74B00", "#F43E10",
	"#F12E1D", "#E92822", "#E12126", "#D91B2A", "#D1132C", "#C9092E",
	"#BE042F", "#B3002F", "#A70030", "#9C002F", "#960330",
}

// quotaTerminalFill 是用量耗尽（原始 used ≥ 100）的终态紫墨
// （与色标 100% 处同色，#30213F）。
const quotaTerminalFill = "#30213F"

// usedFillColor 返回用量填充色：原始 used ≥ 100 → 终态紫墨（避免 99.9 提前
// 判耗尽）；否则色标查表，下标 = floor(clamp(used, 0, 100))。
func usedFillColor(used float64) string {
	if used >= 100 {
		return quotaTerminalFill
	}
	i := int(math.Floor(math.Max(0, math.Min(100, used))))
	if i > 100 {
		i = 100
	}
	return quotaScaleColors[i]
}

// clampPct 夹紧到 [0,100]，用于条形宽度百分比。
func clampPct(v float64) float64 {
	return math.Max(0, math.Min(100, v))
}

// 时间刻线芯色/描边色：中性深浅对，与当前用量颜色区分（不固定橙色）。
// 前景定值沿用同一色标的前景思路（浅填充配深墨 #050505，
// 深填充配浅 #F1F5F9；描边恒取反向色保证跨色界清晰）。
const (
	tickDarkCore  = "#050505"
	tickLightCore = "#F1F5F9"
	tickDarkEdge  = "#111318"
)

// tickColors 返回时间刻线的（芯色, 描边色）：
//   - 刻线位于已用填充内部（HasUsed、clampUsed>0、elapsed < clampUsed；
//     边界相等视作轨道侧）：clampUsed<92（绿→黄橙浅填充）→ 深芯+浅描边；
//     clampUsed>=92（红→含 100 终态紫墨的深填充）→ 浅芯+深描边；
//   - 其余（未用轨道/未知用量/0 填充/边界）→ 浅芯+深描边。
func tickColors(hasUsed bool, used, elapsedPct float64) (core, outline string) {
	clampUsed := clampPct(used)
	if hasUsed && clampUsed > 0 && elapsedPct < clampUsed && clampUsed < 92 {
		return tickDarkCore, tickLightCore
	}
	return tickLightCore, tickDarkEdge
}
