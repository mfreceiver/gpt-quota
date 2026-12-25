package server

import (
	"bytes"
	"strings"
	"testing"
)

// 登出按钮：位于首行标题行右端（flex：标题居左、按钮靠右、窄屏不换行
// 遮挡），页脚不再有按钮；登出清 cookie + 清遗留 localStorage，token
// 不写入页面。
func TestLogoutButton(t *testing.T) {
	var buf bytes.Buffer
	if err := pageTmpl.Execute(&buf, pageData{}); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	// 按钮在标题行内，且标题行位于 meta 元信息区之前。
	titlerow := `<div class="titlerow">
  <h1>模型用量计量统计</h1>
  <button type="button" id="forget" class="ghost">登出</button>
</div>
<div class="meta">`
	barMustContain(t, html, titlerow)
	// 全页唯一登出按钮（页脚那处已移除）。
	if n := strings.Count(html, `id="forget"`); n != 1 {
		t.Errorf("forget button appears %d times, want 1 (titlerow only)", n)
	}
	// 标题行 flex 布局：左标题右按钮，窄屏不换行不遮挡。
	barMustContain(t, html, ".titlerow { display: flex; align-items: center; justify-content: space-between; gap: .6rem; flex-wrap: nowrap;")
	barMustContain(t, html, ".titlerow h1 { min-width: 0; overflow-wrap: anywhere; }")
	barMustContain(t, html, ".titlerow button.ghost { flex: none; }")
	// 语义按钮 + 统一暗色圆角样式（标题行尺寸更紧凑）。
	barMustNotContain(t, html, `<a href="/" id="forget">`)
	barMustContain(t, html, "button.ghost { background: #2a2e3a; border: 1px solid #4a4f60; color: #e6e6e6; border-radius: 6px; padding: .25rem .9rem;")
	barMustContain(t, html, "cursor: pointer")
	// hover / focus-visible 明显但不刺眼。
	barMustContain(t, html, "button.ghost:hover")
	barMustContain(t, html, "button.ghost:focus-visible")
	// 登出逻辑：按 id 取元素、清 cookie（空值+Max-Age=0）、清遗留
	// localStorage、回当前路径。
	barMustContain(t, html, `document.getElementById('forget').addEventListener('click', function(ev) {`)
	barMustContain(t, html, `document.cookie = 'gq_auth=; Max-Age=0'`)
	barMustContain(t, html, `localStorage.removeItem('gq_token_' + location.host)`)
	barMustContain(t, html, "location.replace(location.pathname);")
	// token 不再写入页面源码（cookie 承担记忆）。
	barMustNotContain(t, html, "localStorage.setItem")
	barMustNotContain(t, html, "ZgotmplZ")
	// 不给全页链接上按钮样式（a 选择器不含 ghost/按钮底色）。
	if strings.Contains(html, "a.ghost") {
		t.Error("ghost style must not apply to page links")
	}
}
