//go:build windows

package win32

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// 全部能力基于 user32/kernel32 的纯 Go syscall 调用；CGO_ENABLED=0 同样可用。
var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procEnumWindows              = modUser32.NewProc("EnumWindows")
	procEnumChildWindows         = modUser32.NewProc("EnumChildWindows")
	procGetWindowText            = modUser32.NewProc("GetWindowTextW")
	procGetWindowTextLength      = modUser32.NewProc("GetWindowTextLengthW")
	procGetClassName             = modUser32.NewProc("GetClassNameW")
	procGetWindowRect            = modUser32.NewProc("GetWindowRect")
	procGetWindowThreadProcessID = modUser32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible          = modUser32.NewProc("IsWindowVisible")
	procIsWindowEnabled          = modUser32.NewProc("IsWindowEnabled")
	procGetDlgCtrlID             = modUser32.NewProc("GetDlgCtrlID")
	procGetForegroundWindow      = modUser32.NewProc("GetForegroundWindow")
	procSetForegroundWindow      = modUser32.NewProc("SetForegroundWindow")
	procShowWindow               = modUser32.NewProc("ShowWindow")
	procBringWindowToTop         = modUser32.NewProc("BringWindowToTop")
	procAttachThreadInput        = modUser32.NewProc("AttachThreadInput")
	procSetCursorPos             = modUser32.NewProc("SetCursorPos")
	procMouseEvent               = modUser32.NewProc("mouse_event")
	procKeybdEvent               = modUser32.NewProc("keybd_event")
	procVkKeyScan                = modUser32.NewProc("VkKeyScanW")
	procSendInput                = modUser32.NewProc("SendInput")
	procGetSystemMetrics         = modUser32.NewProc("GetSystemMetrics")
	procSetProcessDPIAware       = modUser32.NewProc("SetProcessDPIAware")
	procSetDpiAwarenessCtx       = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procGetCurrentThreadID       = modKernel32.NewProc("GetCurrentThreadId")
)

const (
	swRestore         = 9
	mouseLeftDown     = 0x0002
	mouseLeftUp       = 0x0004
	mouseRightDown    = 0x0008
	mouseRightUp      = 0x0010
	mouseMiddleDown   = 0x0020
	mouseMiddleUp     = 0x0040
	keyEventUp        = 0x0002
	keyEventUnicode   = 0x0004
	vkShift           = 0x10
	vkControl         = 0x11
	vkAlt             = 0x12
	inputTypeKeyboard = 1
	psTimeout         = 25 * time.Second
)

type rect struct {
	Left, Top, Right, Bottom int32
}

// keybdInput 在 amd64 上占 24 字节；winInput 的 union 固定 32 字节，整体 40 字节。
type keybdInput struct {
	WVk   uint16
	WScan uint16
	Flags uint32
	Time  uint32
	Extra uintptr
}

type winInput struct {
	Type uint32
	Pad  uint32
	U    [32]byte
}

var dpiOnce sync.Once

func init() {
	dpiOnce.Do(func() {
		// PER_MONITOR_AWARE_V2 = -4；老系统无此 API 时回退到 SetProcessDPIAware。
		procSetDpiAwarenessCtx.Call(^uintptr(3))
		procSetProcessDPIAware.Call()
	})
}

// ---------------------------------------------------------------------------
// Win32 小工具
// ---------------------------------------------------------------------------

func windowText(h uintptr) string {
	n, _, _ := procGetWindowTextLength.Call(h)
	if n > 8192 {
		n = 8192
	}
	buf := make([]uint16, int(n)+1)
	procGetWindowText.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf)
}

func className(h uintptr) string {
	buf := make([]uint16, 256)
	procGetClassName.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf)
}

func windowRect(h uintptr) rect {
	var r rect
	procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&r)))
	return r
}

func windowPID(h uintptr) uint32 {
	var pid uint32
	procGetWindowThreadProcessID.Call(h, uintptr(unsafe.Pointer(&pid)))
	return pid
}

func windowFromArg(h uintptr) uintptr {
	if h == 0 {
		h, _, _ = procGetForegroundWindow.Call()
	}
	return h
}

var keyMap = map[string]uint8{
	"ENTER": 0x0D, "ESC": 0x1B, "ESCAPE": 0x1B, "TAB": 0x09,
	"BACKSPACE": 0x08, "DELETE": 0x2E, "DEL": 0x2E, "INSERT": 0x2D,
	"HOME": 0x24, "END": 0x23, "PAGEUP": 0x21, "PAGEDOWN": 0x22,
	"SPACE": 0x20, "UP": 0x26, "DOWN": 0x28, "LEFT": 0x25, "RIGHT": 0x27,
	"F1": 0x70, "F2": 0x71, "F3": 0x72, "F4": 0x73,
	"F5": 0x74, "F6": 0x75, "F7": 0x76, "F8": 0x77,
	"F9": 0x78, "F10": 0x79, "F11": 0x7A, "F12": 0x7B,
	"CTRL": vkControl, "CONTROL": vkControl, "ALT": vkAlt, "SHIFT": vkShift,
	"WIN": 0x5B,
}

// resolveKey 解析 "CTRL+A" / "ENTER" / "a" 形式的按键，返回主键 VK 与修饰键列表。
func resolveKey(tok string) (uint8, []uint8, error) {
	up := strings.ToUpper(strings.TrimSpace(tok))
	if vk, ok := keyMap[up]; ok {
		return vk, nil, nil
	}
	rs := []rune(tok)
	if len(rs) != 1 {
		return 0, nil, fmt.Errorf("不支持的键名 %q", tok)
	}
	ret, _, _ := procVkKeyScan.Call(uintptr(rs[0]))
	if ret == ^uintptr(0) {
		return 0, nil, fmt.Errorf("无法映射字符 %q 到虚拟键", tok)
	}
	vk := uint8(ret & 0xff)
	shift := uint8((ret >> 8) & 0xff)
	var mods []uint8
	if shift&1 != 0 {
		mods = append(mods, vkShift)
	}
	if shift&2 != 0 {
		mods = append(mods, vkControl)
	}
	if shift&4 != 0 {
		mods = append(mods, vkAlt)
	}
	return vk, mods, nil
}

func keyDown(vk uint8) { procKeybdEvent.Call(uintptr(vk), 0, 0, 0) }
func keyUp(vk uint8)   { procKeybdEvent.Call(uintptr(vk), 0, keyEventUp, 0) }

func sendKey(key string) error {
	parts := strings.Split(strings.TrimSpace(key), "+")
	if len(parts) == 0 || strings.TrimSpace(parts[len(parts)-1]) == "" {
		return fmt.Errorf("send_key: 缺少键名")
	}
	var mods []uint8
	for _, p := range parts[:len(parts)-1] {
		vk, extra, err := resolveKey(p)
		if err != nil {
			return err
		}
		if len(extra) > 0 {
			return fmt.Errorf("修饰键 %q 不能带额外修饰", p)
		}
		mods = append(mods, vk)
	}
	vk, extra, err := resolveKey(parts[len(parts)-1])
	if err != nil {
		return err
	}
	mods = append(mods, extra...)
	for _, m := range mods {
		keyDown(m)
	}
	time.Sleep(10 * time.Millisecond)
	keyDown(vk)
	time.Sleep(10 * time.Millisecond)
	keyUp(vk)
	for i := len(mods) - 1; i >= 0; i-- {
		keyUp(mods[i])
	}
	return nil
}

// sendUnicode 用 SendInput 的 KEYEVENTF_UNICODE 发送字符（支持中文等非 ASCII）。
func sendUnicode(r rune) error {
	var units []uint16
	if r > 0xFFFF {
		c := r - 0x10000
		units = []uint16{0xD800 + uint16(c>>10), 0xDC00 + uint16(c&0x3FF)}
	} else {
		units = []uint16{uint16(r)}
	}
	for _, u := range units {
		for _, flags := range []uint32{keyEventUnicode, keyEventUnicode | keyEventUp} {
			var inp winInput
			inp.Type = inputTypeKeyboard
			ki := keybdInput{WScan: u, Flags: flags}
			copy(inp.U[:], unsafe.Slice((*byte)(unsafe.Pointer(&ki)), unsafe.Sizeof(ki)))
			procSendInput.Call(1, uintptr(unsafe.Pointer(&inp)), uintptr(unsafe.Sizeof(inp)))
			time.Sleep(2 * time.Millisecond)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 导出能力
// ---------------------------------------------------------------------------

func ListWindows(argsJSON string) (string, error) {
	var a ListWindowsArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	out := []WindowInfo{}
	cb := syscall.NewCallback(func(h uintptr, _ uintptr) uintptr {
		if v, _, _ := procIsWindowVisible.Call(h); v == 0 {
			return 1
		}
		title, cls := windowText(h), className(h)
		if a.Title != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(a.Title)) {
			return 1
		}
		if a.Class != "" && !strings.EqualFold(cls, a.Class) {
			return 1
		}
		pid := windowPID(h)
		if a.PID != 0 && pid != a.PID {
			return 1
		}
		r := windowRect(h)
		out = append(out, WindowInfo{
			HWND: uint64(h), Title: title, Class: cls, PID: pid,
			X: r.Left, Y: r.Top, W: r.Right - r.Left, H: r.Bottom - r.Top, Visible: true,
		})
		return 1
	})
	procEnumWindows.Call(cb, 0)
	return jsonMarshal(out)
}

func ListControls(argsJSON string) (string, error) {
	var a ListControlsArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.HWND == 0 {
		return "", fmt.Errorf("pc_list_controls: 需要 hwnd")
	}
	max := a.Max
	if max <= 0 {
		max = 500
	}
	out := []ControlInfo{}
	cb := syscall.NewCallback(func(h uintptr, _ uintptr) uintptr {
		if len(out) >= max {
			return 0
		}
		title, cls := windowText(h), className(h)
		if a.Title != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(a.Title)) {
			return 1
		}
		if a.Class != "" && !strings.EqualFold(cls, a.Class) {
			return 1
		}
		r := windowRect(h)
		id, _, _ := procGetDlgCtrlID.Call(h)
		vis, _, _ := procIsWindowVisible.Call(h)
		en, _, _ := procIsWindowEnabled.Call(h)
		out = append(out, ControlInfo{
			HWND: uint64(h), Title: title, Class: cls, ID: int32(id),
			X: r.Left, Y: r.Top, W: r.Right - r.Left, H: r.Bottom - r.Top,
			Visible: vis != 0, Enabled: en != 0,
		})
		return 1
	})
	procEnumChildWindows.Call(uintptr(a.HWND), cb, 0)
	return jsonMarshal(out)
}

func GetWindowInfo(argsJSON string) (string, error) {
	var a WindowInfoArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	h := windowFromArg(uintptr(a.HWND))
	if h == 0 {
		return "", fmt.Errorf("pc_window_info: 没有前台窗口")
	}
	r := windowRect(h)
	fg, _, _ := procGetForegroundWindow.Call()
	type info struct {
		WindowInfo
		Foreground bool `json:"foreground"`
	}
	return jsonMarshal(info{
		WindowInfo: WindowInfo{
			HWND: uint64(h), Title: windowText(h), Class: className(h), PID: windowPID(h),
			X: r.Left, Y: r.Top, W: r.Right - r.Left, H: r.Bottom - r.Top, Visible: true,
		},
		Foreground: fg == h,
	})
}

func ActivateWindow(argsJSON string) (string, error) {
	var a ActivateArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.HWND == 0 {
		return "", fmt.Errorf("pc_activate_window: 需要 hwnd")
	}
	h := uintptr(a.HWND)
	procShowWindow.Call(h, swRestore)
	fg, _, _ := procGetForegroundWindow.Call()
	if fg != h {
		cur, _, _ := procGetCurrentThreadID.Call()
		fgTid, _, _ := procGetWindowThreadProcessID.Call(fg, 0)
		hTid, _, _ := procGetWindowThreadProcessID.Call(h, 0)
		attached := false
		if cur != 0 && fgTid != 0 && hTid != 0 {
			procAttachThreadInput.Call(cur, fgTid, 1)
			procAttachThreadInput.Call(cur, hTid, 1)
			attached = true
		}
		procBringWindowToTop.Call(h)
		procSetForegroundWindow.Call(h)
		if attached {
			procAttachThreadInput.Call(cur, fgTid, 0)
			procAttachThreadInput.Call(cur, hTid, 0)
		}
	}
	return jsonMarshal(OKResult{OK: true})
}

func Click(argsJSON string) (string, error) {
	var a ClickArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.X != 0 || a.Y != 0 {
		procSetCursorPos.Call(uintptr(a.X), uintptr(a.Y))
		time.Sleep(20 * time.Millisecond)
	}
	var down, up uintptr
	switch strings.ToLower(a.Button) {
	case "right":
		down, up = mouseRightDown, mouseRightUp
	case "middle":
		down, up = mouseMiddleDown, mouseMiddleUp
	default:
		down, up = mouseLeftDown, mouseLeftUp
	}
	count := 1
	if a.DoubleClick {
		count = 2
	}
	for i := 0; i < count; i++ {
		procMouseEvent.Call(down, 0, 0, 0, 0)
		time.Sleep(40 * time.Millisecond)
		procMouseEvent.Call(up, 0, 0, 0, 0)
		time.Sleep(40 * time.Millisecond)
	}
	return jsonMarshal(OKResult{OK: true})
}

func SendKey(argsJSON string) (string, error) {
	var a SendKeyArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.Key == "" {
		return "", fmt.Errorf("pc_send_key: 需要 key")
	}
	if err := sendKey(a.Key); err != nil {
		return "", err
	}
	return jsonMarshal(OKResult{OK: true})
}

func TypeText(argsJSON string) (string, error) {
	var a TypeTextArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.Text == "" {
		return "", fmt.Errorf("pc_type_text: 需要 text")
	}
	for _, r := range a.Text {
		switch r {
		case '\n':
			if err := sendKey("ENTER"); err != nil {
				return "", err
			}
		case '\t':
			if err := sendKey("TAB"); err != nil {
				return "", err
			}
		case '\r':
			continue
		default:
			if r < 0x80 {
				if err := sendKey(string(r)); err != nil {
					return "", err
				}
			} else if err := sendUnicode(r); err != nil {
				return "", err
			}
		}
	}
	return jsonMarshal(OKResult{OK: true})
}

func screenSize() (int, int) {
	w, _, _ := procGetSystemMetrics.Call(0)
	h, _, _ := procGetSystemMetrics.Call(1)
	return int(w), int(h)
}

const screenshotTemplate = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$p = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))
$bmp = New-Object System.Drawing.Bitmap(%d, %d)
$g = [System.Drawing.Graphics]::FromImage($bmp)
$g.CopyFromScreen((New-Object System.Drawing.Point(%d, %d)), [System.Drawing.Point]::Empty, (New-Object System.Drawing.Size(%d, %d)))
$g.Dispose()
$bmp.Save($p, [System.Drawing.Imaging.ImageFormat]::Png)
$bmp.Dispose()
'OK'
`

// runPowerShell 直接把脚本作为 -Command 参数传入（脚本本身不含任何外部输入，
// 动态路径/语言均在脚本内由 base64 解码），避免 -EncodedCommand 这类
// 常被安全软件当作恶意样本特征的调用形式。
func runPowerShell(script string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
}

func Screenshot(argsJSON string) (string, error) {
	var a ScreenshotArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.Path == "" {
		return "", fmt.Errorf("pc_screenshot: 需要 path")
	}
	w, h := a.W, a.H
	if w <= 0 || h <= 0 {
		w, h = screenSize()
	}
	abs, err := filepath.Abs(a.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	script := fmt.Sprintf(screenshotTemplate,
		base64.StdEncoding.EncodeToString([]byte(abs)), w, h, a.X, a.Y, w, h)
	if out, err := runPowerShell(script); err != nil {
		return "", fmt.Errorf("pc_screenshot: PowerShell 失败: %v: %s", err, out)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	return jsonMarshal(ScreenshotResult{Path: abs, W: w, H: h, Bytes: st.Size()})
}

// ocrTemplate 中 __BT__ 会在运行时替换为 PowerShell 的反引号字符（IAsyncOperation`1）。
const ocrTemplate = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
  $_.Name -eq 'AsTask' -and $_.IsGenericMethodDefinition -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation__BT__1'
}) | Select-Object -First 1
if (-not $asTaskGeneric) { throw 'AsTask not found' }
function Await($op, $resultType) {
  $task = $asTaskGeneric.MakeGenericMethod($resultType).Invoke($null, @($op))
  try {
    return $task.GetAwaiter().GetResult()
  } catch {
    throw ('WinRT async failed: ' + $_.Exception.GetBaseException().Message)
  }
}
$path = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))
$lang = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))
[Windows.Storage.StorageFile,Windows.Storage,ContentType=WindowsRuntime] | Out-Null
[Windows.Graphics.Imaging.BitmapDecoder,Windows.Foundation,ContentType=WindowsRuntime] | Out-Null
[Windows.Graphics.Imaging.SoftwareBitmap,Windows.Foundation,ContentType=WindowsRuntime] | Out-Null
[Windows.Media.Ocr.OcrEngine,Windows.Foundation,ContentType=WindowsRuntime] | Out-Null
$file = Await ([Windows.Storage.StorageFile]::GetFileFromPathAsync($path)) ([Windows.Storage.StorageFile])
$stream = Await ($file.OpenAsync([Windows.Storage.FileAccessMode]::Read)) ([Windows.Storage.Streams.IRandomAccessStream])
$decoder = Await ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($stream)) ([Windows.Graphics.Imaging.BitmapDecoder])
$bitmap = Await ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
$engine = $null
if ($lang) {
  [Windows.Globalization.Language,Windows.Foundation,ContentType=WindowsRuntime] | Out-Null
  $language = New-Object Windows.Globalization.Language -ArgumentList $lang
  $engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromLanguage($language)
} else {
  $engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages()
}
if (-not $engine) { throw 'OCR engine unavailable' }
$ocr = Await ($engine.RecognizeAsync($bitmap)) ([Windows.Media.Ocr.OcrResult])
$words = @()
foreach ($line in $ocr.Lines) {
  foreach ($word in $line.Words) {
    $r = $word.BoundingRect
    $words += [pscustomobject]@{ text=[string]$word.Text; x=[int]$r.X; y=[int]$r.Y; w=[int]$r.Width; h=[int]$r.Height }
  }
}
[pscustomobject]@{
  backend = 'windows'
  language = [string]$engine.RecognizerLanguage.LanguageTag
  text = [string]$ocr.Text
  words = @($words)
} | ConvertTo-Json -Compress -Depth 6
`

func Ocr(argsJSON string) (string, error) {
	var a OcrArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	path := a.Path
	tmp := false
	if path == "" {
		path = filepath.Join(os.TempDir(), fmt.Sprintf("mizar-ocr-%d.png", time.Now().UnixNano()))
		tmp = true
		shotArgs, _ := jsonMarshal(ScreenshotArgs{Path: path, X: a.X, Y: a.Y, W: a.W, H: a.H})
		if _, err := Screenshot(shotArgs); err != nil {
			return "", err
		}
	}
	if tmp {
		defer os.Remove(path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	script := strings.ReplaceAll(fmt.Sprintf(ocrTemplate,
		base64.StdEncoding.EncodeToString([]byte(abs)),
		base64.StdEncoding.EncodeToString([]byte(a.Language))), "__BT__", "`")
	out, err := runPowerShell(script)
	if err != nil {
		return "", fmt.Errorf("windows OCR 失败: %v: %s", err, out)
	}
	text := strings.TrimSpace(string(out))
	var res OcrResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		return "", fmt.Errorf("windows OCR 输出解析失败: %w: %s", err, text)
	}
	if res.Words == nil {
		res.Words = []OcrWord{}
	}
	return jsonMarshal(res)
}

func FindText(argsJSON string) (string, error) {
	var a FindTextArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if a.Text == "" {
		return "", fmt.Errorf("pc_find_text: 需要 text")
	}
	ocrArgs, _ := jsonMarshal(OcrArgs{
		Path: a.Path, X: a.X, Y: a.Y, W: a.W, H: a.H, Backend: a.Backend,
	})
	ocrJSON, err := Ocr(ocrArgs)
	if err != nil {
		return "", err
	}
	return FindTextInOcr(a.Text, ocrJSON)
}
