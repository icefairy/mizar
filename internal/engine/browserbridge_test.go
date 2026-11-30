package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestBrowserBridgeEndToEnd 真启动本机浏览器（无则跳过）走一遍完整流程。
func TestBrowserBridgeEndToEnd(t *testing.T) {
	if _, kind, err := findBrowser("auto"); err != nil {
		t.Skipf("本机无受支持浏览器: %v", err)
	} else if kind == "firefox" {
		t.Skip("仅 chromium 系走完整 CDP 测试")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<html><head><title>测试页</title></head><body>
<h1 id="h">Hello Mizar</h1>
<a href="/next" id="lnk">前往下一页</a>
<input id="q" name="q" placeholder="搜索">
<button id="btn" onclick="document.getElementById('h').textContent='已被点击'">点我</button>
</body></html>`))
	}))
	defer srv.Close()

	bb := NewBrowserBridge()
	defer bb.CloseAll()

	id, err := bb.Open(`{"headless":true,"timeoutMs":60000,"width":1024,"height":768}`)
	if err != nil {
		t.Fatalf("browser_open: %v", err)
	}
	info, err := bb.Goto(id, srv.URL, 30000)
	if err != nil {
		t.Fatalf("goto: %v", err)
	}
	var gi struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(info), &gi); err != nil || gi.Title != "测试页" {
		t.Errorf("goto 未拿到标题: %s", info)
	}

	title, err := bb.Eval(id, "document.title")
	if err != nil || title != "测试页" {
		t.Fatalf("eval 标题 = %s, err=%v", title, err)
	}

	snap, err := bb.Snapshot(id, "")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var sm struct {
		Text   string           `json:"text"`
		Links  []map[string]any `json:"links"`
		Fields []map[string]any `json:"fields"`
	}
	if err := json.Unmarshal([]byte(snap), &sm); err != nil {
		t.Fatalf("snapshot json: %v (%s)", err, snap[:200])
	}
	if !strings.Contains(sm.Text, "Hello Mizar") || len(sm.Links) == 0 || len(sm.Fields) < 2 {
		t.Errorf("snapshot 内容不全: text=%q links=%d fields=%d", sm.Text, len(sm.Links), len(sm.Fields))
	}

	// 点击按钮 -> 文本变化
	if _, err := bb.Click(id, "#btn"); err != nil {
		t.Fatalf("click: %v", err)
	}
	if got, err := bb.Eval(id, "document.getElementById('h').textContent"); err != nil || !strings.Contains(unesc(got), "已被点击") {
		t.Fatalf("click 未生效: %s err=%v", got, err)
	}
	// 文本匹配点击
	if _, err := bb.Click(id, "text=点我"); err != nil {
		t.Fatalf("text click: %v", err)
	}
	// 输入框
	if _, err := bb.Type(id, "#q", "开阳", false); err != nil {
		t.Fatalf("type: %v", err)
	}
	if got, _ := bb.Eval(id, "document.getElementById('q').value"); !strings.Contains(unesc(got), "开阳") {
		t.Fatalf("type 未生效: %s", got)
	}
	// 截图
	dir := t.TempDir()
	pngPath := dir + "/shot.png"
	shot, err := bb.Screenshot(id, pngPath, false)
	if err != nil {
		t.Fatalf("screenshot: %v", err)
	}
	if fi, err := os.Stat(pngPath); err != nil || fi.Size() < 1000 {
		t.Fatalf("截图文件异常: %s %v", shot, err)
	}
	// 标签页
	if tabs, err := bb.Tabs(id); err != nil || !strings.Contains(tabs, `"tabs"`) {
		t.Fatalf("tabs: %v %s", err, tabs)
	}
	if _, err := bb.NewTab(id, srv.URL+"/next"); err != nil {
		t.Fatalf("new_tab: %v", err)
	}
	if _, err := bb.Wait(id, "body", 5000); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if err := bb.Close(id); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// unesc 把 JSON 字符串字面量里的 \uXXXX 还原成实际字符，便于断言中文。
func unesc(s string) string {
	var out string
	if json.Unmarshal([]byte(s), &out) == nil {
		return out
	}
	return s
}
