package builtins

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestOpenURLPrintOnly print_only=true 时只打印地址、不真的开浏览器（测试环境安全）。
func TestOpenURLPrintOnly(t *testing.T) {
	tool := toolOpenURL()
	if tool.Name != "open_url" {
		t.Fatalf("name=%q", tool.Name)
	}
	args, _ := json.Marshal(map[string]any{
		"url":        "https://auth.example.com/device?code=ABC",
		"print_only": true,
	})
	out, err := tool.Run(string(args))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "https://auth.example.com/device?code=ABC") {
		t.Fatalf("输出应包含授权地址: %q", out)
	}
}

// TestOpenURLRejectsNonHTTP 只接受 http/https，避免 file:// 之类的意外打开。
func TestOpenURLRejectsNonHTTP(t *testing.T) {
	tool := toolOpenURL()
	for _, u := range []string{"file:///etc/passwd", "javascript:alert(1)", "not-a-url", ""} {
		args, _ := json.Marshal(map[string]any{"url": u})
		if _, err := tool.Run(string(args)); err == nil {
			t.Fatalf("应拒绝 %q", u)
		}
	}
}

// TestOpenURLRegistered open_url 必须出现在内置工具清单里（否则模型看不到）。
func TestOpenURLRegistered(t *testing.T) {
	for _, tl := range All("", nil) {
		if tl.Name == "open_url" {
			if !strings.Contains(tl.Description, "Args:") {
				t.Fatal("open_url 描述需声明 Args，否则参数 schema 推断不出来")
			}
			return
		}
	}
	t.Fatal("open_url 未注册到 builtins.All")
}
