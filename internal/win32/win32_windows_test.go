//go:build windows

package win32

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListWindows(t *testing.T) {
	got, err := ListWindows(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	var wins []WindowInfo
	if err := json.Unmarshal([]byte(got), &wins); err != nil {
		t.Fatalf("ListWindows 返回非 JSON 数组: %v: %s", err, got)
	}
	if len(wins) == 0 {
		t.Fatal("期望至少列出一个可见窗口")
	}
	for _, w := range wins {
		if w.HWND == 0 {
			t.Fatal("窗口 hwnd 不应为 0")
		}
	}
}

func TestGetWindowInfoForeground(t *testing.T) {
	got, err := GetWindowInfo(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		WindowInfo
		Foreground bool `json:"foreground"`
	}
	if err := json.Unmarshal([]byte(got), &info); err != nil {
		t.Fatalf("GetWindowInfo 返回非 JSON: %v: %s", err, got)
	}
	if info.HWND == 0 {
		t.Fatal("前台窗口 hwnd 不应为 0")
	}
	if !info.Foreground {
		t.Fatal("默认查询应返回前台窗口")
	}
}

func TestScreenshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shot.png")
	got, err := Screenshot(`{"path":"` + strings.ReplaceAll(path, `\`, `\\`) + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	var res ScreenshotResult
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatal(err)
	}
	if res.Bytes <= 0 || res.W <= 0 || res.H <= 0 {
		t.Fatalf("截图结果异常: %s", got)
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 {
		t.Fatalf("截图文件不存在或为空: %v", err)
	}
}

// OCR 依赖 Windows 内置 OCR 组件；默认跳过，显式设置 MIZAR_TEST_OCR=1 时验证。
func TestOcrOptional(t *testing.T) {
	if os.Getenv("MIZAR_TEST_OCR") != "1" {
		t.Skip("设置 MIZAR_TEST_OCR=1 后验证 Windows OCR")
	}
	path := filepath.Join(t.TempDir(), "ocr.png")
	args, _ := jsonMarshal(ScreenshotArgs{Path: path})
	if _, err := Screenshot(args); err != nil {
		t.Fatal(err)
	}
	ocrArgs, _ := jsonMarshal(OcrArgs{Path: path})
	got, err := Ocr(ocrArgs)
	if err != nil {
		t.Fatal(err)
	}
	var res OcrResult
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("OCR 返回非 JSON: %v: %s", err, got)
	}
	if res.Backend != "windows" {
		t.Fatalf("backend = %q, want windows", res.Backend)
	}
	if res.Words == nil {
		t.Fatal("words 应为数组")
	}
}
