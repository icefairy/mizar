package plugins

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mizar/internal/engine"
)

// TestBrowserUsePlugin 用内置 browser_use.ts + 真浏览器跑一遍插件层（无浏览器则跳过）。
func TestBrowserUsePlugin(t *testing.T) {
	bb := engine.NewBrowserBridge()
	defer bb.CloseAll()
	if _, err := bb.Open(`{"headless":true}`); err != nil {
		t.Skipf("本机无法启动浏览器: %v", err)
	}
	bb.CloseAll()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<html><head><title>插件测试</title></head><body>
<h2 id="t">页面标题</h2><input id="kw" name="kw" placeholder="关键词">
<button onclick="document.getElementById('t').textContent='已操作'">确认</button></body></html>`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "browser_use.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "browser_use.ts"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	h := &engine.HostFuncs{
		BrowserBridge: engine.NewBrowserBridge(),
		Log:           func(string) {},
	}
	defer h.BrowserBridge.CloseAll()
	m := NewManager(dir, h)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("插件加载失败: %v", failed)
	}
	call := func(args string) string {
		out, err := m.Call("browser_use", args)
		if err != nil {
			t.Fatalf("call %s: %v", args, err)
		}
		return out
	}
	if out := call(`{"action":"open","headless":true}`); !strings.Contains(out, "就绪") {
		t.Fatalf("open: %s", out)
	}
	if out := call(`{"action":"goto","url":"` + srv.URL + `"}`); !strings.Contains(out, `"readyState"`) {
		t.Fatalf("goto: %s", out)
	}
	if out := call(`{"action":"text"}`); !strings.Contains(out, "页面标题") {
		t.Fatalf("text: %s", out)
	}
	if out := call(`{"action":"type","selector":"#kw","text":"开阳"}`); !strings.Contains(out, "ok") {
		t.Fatalf("type: %s", out)
	}
	if out := call(`{"action":"click","selector":"text=确认"}`); !strings.Contains(out, "ok") {
		t.Fatalf("click: %s", out)
	}
	if out := call(`{"action":"eval","expr":"document.getElementById('t').textContent"}`); !strings.Contains(out, "已操作") {
		t.Fatalf("eval: %s", out)
	}
	png := filepath.Join(t.TempDir(), "s.png")
	if out := call(`{"action":"screenshot","path":"` + png + `"}`); !strings.Contains(out, png) {
		t.Fatalf("screenshot: %s", out)
	}
	if fi, err := os.Stat(png); err != nil || fi.Size() < 1000 {
		t.Fatalf("截图异常: %v", err)
	}
	if out := call(`{"action":"close"}`); !strings.Contains(out, "已关闭") {
		t.Fatalf("close: %s", out)
	}
}
