// Package win32 提供 Windows 桌面自动化原语（窗口/控件枚举、输入、截图、OCR）。
//
// 本包刻意保持为叶子包：不依赖 engine/plugins/builtins，避免循环引用。
// 实现全部使用 syscall.NewLazyDLL，CGO_ENABLED=0 的纯静态二进制同样可用。
// 非 Windows 平台由 win32_other.go 提供返回 ErrUnsupportedPlatform 的桩。
package win32

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrUnsupportedPlatform 在非 Windows 构建上由所有导出函数返回。
var ErrUnsupportedPlatform = errors.New("pc_* 能力需要 Windows 构建；当前平台不支持")

// WindowInfo 顶层窗口信息。HWND 用十进制数值，便于 JS 侧直接传回。
type WindowInfo struct {
	HWND    uint64 `json:"hwnd"`
	Title   string `json:"title"`
	Class   string `json:"class"`
	PID     uint32 `json:"pid"`
	X       int32  `json:"x"`
	Y       int32  `json:"y"`
	W       int32  `json:"w"`
	H       int32  `json:"h"`
	Visible bool   `json:"visible"`
}

// ControlInfo 子控件信息。
type ControlInfo struct {
	HWND    uint64 `json:"hwnd"`
	Title   string `json:"title"`
	Class   string `json:"class"`
	ID      int32  `json:"id"`
	X       int32  `json:"x"`
	Y       int32  `json:"y"`
	W       int32  `json:"w"`
	H       int32  `json:"h"`
	Visible bool   `json:"visible"`
	Enabled bool   `json:"enabled"`
}

// OcrWord 是 OCR 识别出的一个词及其屏幕坐标。
type OcrWord struct {
	Text string `json:"text"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
}

// OcrResult 是 pc_ocr / pc_ocr_vlm 的统一返回结构。
type OcrResult struct {
	Backend  string    `json:"backend"`
	Language string    `json:"language"`
	Text     string    `json:"text"`
	Words    []OcrWord `json:"words"`
}

// Match 是 pc_find_text 的命中项，x/y/w/h 是合并后的外接矩形。
type Match struct {
	Text string `json:"text"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
}

// FindResult 是 pc_find_text 的统一返回结构。
type FindResult struct {
	Backend string  `json:"backend"`
	Matches []Match `json:"matches"`
}

// OKResult 是只做动作（点击/按键/激活/输入）的函数的统一返回。
type OKResult struct {
	OK bool `json:"ok"`
}

// ScreenshotResult 是 pc_screenshot 的返回。
type ScreenshotResult struct {
	Path  string `json:"path"`
	W     int    `json:"w"`
	H     int    `json:"h"`
	Bytes int64  `json:"bytes"`
}

// 参数结构：宿主函数收到的是 JSON 字符串，统一在这里解析。
type ListWindowsArgs struct {
	Title string `json:"title"`
	Class string `json:"class"`
	PID   uint32 `json:"pid"`
}

type ListControlsArgs struct {
	HWND  uint64 `json:"hwnd"`
	Title string `json:"title"`
	Class string `json:"class"`
	Max   int    `json:"max"`
}

type WindowInfoArgs struct {
	HWND uint64 `json:"hwnd"`
}

type ActivateArgs struct {
	HWND uint64 `json:"hwnd"`
}

type ClickArgs struct {
	X           int    `json:"x"`
	Y           int    `json:"y"`
	Button      string `json:"button"`
	DoubleClick bool   `json:"doubleClick"`
}

type SendKeyArgs struct {
	Key string `json:"key"`
}

type TypeTextArgs struct {
	Text string `json:"text"`
}

type ScreenshotArgs struct {
	Path string `json:"path"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
}

type OcrArgs struct {
	Path     string `json:"path"`
	X        int    `json:"x"`
	Y        int    `json:"y"`
	W        int    `json:"w"`
	H        int    `json:"h"`
	Language string `json:"language"`
	Backend  string `json:"backend"`
}

type FindTextArgs struct {
	Text    string `json:"text"`
	Path    string `json:"path"`
	Backend string `json:"backend"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	W       int    `json:"w"`
	H       int    `json:"h"`
}

func decodeArgs(s string, dst any) error {
	s = strings.TrimSpace(s)
	if s == "" || s == "{}" {
		return nil
	}
	if err := json.Unmarshal([]byte(s), dst); err != nil {
		return fmt.Errorf("参数必须是 JSON 对象: %w", err)
	}
	return nil
}

// FindTextInOcr 在 OCR 结果里查找文本（大小写/空白不敏感，支持短语跨词匹配）。
// 它是纯函数，放在无 build tag 的文件里，供 Windows OCR 与 VLM 兜底共用。
func FindTextInOcr(needle, ocrJSON string) (string, error) {
	var res OcrResult
	if err := json.Unmarshal([]byte(ocrJSON), &res); err != nil {
		return "", fmt.Errorf("OCR 结果不是合法 JSON: %w", err)
	}
	out := FindResult{Backend: res.Backend, Matches: []Match{}}
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(needle)))
	if len(tokens) == 0 {
		return jsonMarshal(out)
	}
	words := make([]string, len(res.Words))
	for i, w := range res.Words {
		words[i] = strings.ToLower(strings.TrimSpace(w.Text))
	}
	for i := 0; i+len(tokens) <= len(words); i++ {
		ok := true
		for j, tok := range tokens {
			if !strings.Contains(words[i+j], tok) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		first, last := res.Words[i], res.Words[i+len(tokens)-1]
		x1, y1 := minInt(first.X, last.X), minInt(first.Y, last.Y)
		x2, y2 := maxInt(first.X+first.W, last.X+last.W), maxInt(first.Y+first.H, last.Y+last.H)
		out.Matches = append(out.Matches, Match{
			Text: strings.Join(wordTexts(res.Words[i:i+len(tokens)]), " "),
			X:    x1, Y: y1, W: x2 - x1, H: y2 - y1,
		})
	}
	return jsonMarshal(out)
}

func wordTexts(words []OcrWord) []string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = w.Text
	}
	return out
}

func jsonMarshal(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
