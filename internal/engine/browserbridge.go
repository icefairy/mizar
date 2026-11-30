// BrowserBridge 给插件提供「真实浏览器」驱动能力（CDP 协议直连）。
//
// 设计目标：**零额外依赖**——不引入 chromedp/puppeteer，直接用仓库已有的
// gorilla/websocket 说 Chrome DevTools Protocol；浏览器用客户机已有的
// Chrome / Chromium / Edge / Brave / Firefox（PATH 或常见安装路径自动发现），
// 不存在时提示安装，绝不下载 100MB 内核。
//
// JS 侧 API（host 注入）：
//
//	browser_open(optsJSON) -> sessionID      // 启动浏览器并新建标签页
//	browser_goto(id, url, timeoutMs) -> JSON // 导航并等待文档就绪
//	browser_eval(id, expr) -> JSON/string    // 执行 JS（支持 await，按值返回）
//	browser_click(id, selector) -> JSON      // CSS 选择器点击（支持 "text=xxx"）
//	browser_type(id, selector, text, submit) -> JSON
//	browser_snapshot(id, selector) -> JSON   // url/title/text/links/fields 摘要
//	browser_html(id, selector) -> string
//	browser_screenshot(id, path, fullPage) -> JSON
//	browser_tabs(id) -> JSON                 // 标签页列表
//	browser_new_tab(id, url) -> JSON         // 新建并切换标签页
//	browser_wait(id, selector, timeoutMs) -> JSON
//	browser_close(id) -> void                // 关闭标签页与浏览器进程
//
// optsJSON: {"browser":"auto|chrome|chromium|edge|brave|firefox",
//
//	"headless":true,"executable":"","userDataDir":"",
//	"width":1280,"height":800,"args":"","attachPort":0}
package engine

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// BrowserBridge 管理浏览器会话生命周期。
type BrowserBridge struct {
	mu       sync.Mutex
	sessions map[string]*browserSession
	next     int
}

// browserSession 一个浏览器实例 + 一个活动标签页。
type browserSession struct {
	id        string
	cdp       *cdpConn
	targetID  string
	sessionID string // CDP flatten 模式的会话 ID（Target.attachToTarget 返回）
	cmd       *exec.Cmd
	profile   string
	width     int
	height    int
	mu        sync.Mutex
}

// NewBrowserBridge 创建桥。
func NewBrowserBridge() *BrowserBridge {
	return &BrowserBridge{sessions: make(map[string]*browserSession)}
}

// ---------------------------------------------------------------------------
// CDP 客户端（裸 WebSocket JSON-RPC）
// ---------------------------------------------------------------------------

type cdpMessage struct {
	ID        int             `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

type cdpConn struct {
	ws        *websocket.Conn
	writeMu   sync.Mutex
	pendMu    sync.Mutex
	pending   map[int]chan cdpMessage
	nextID    int
	closed    bool
	closeErr  error
	closeOnce sync.Once
}

func dialCDP(wsURL string) (*cdpConn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.Dial(wsURL, http.Header{})
	if err != nil {
		return nil, fmt.Errorf("连接 CDP %s 失败: %w", wsURL, err)
	}
	c := &cdpConn{ws: conn, pending: make(map[int]chan cdpMessage)}
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) readLoop() {
	for {
		var msg cdpMessage
		if err := c.ws.ReadJSON(&msg); err != nil {
			c.fail(err)
			return
		}
		if msg.ID != 0 {
			c.pendMu.Lock()
			ch, ok := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.pendMu.Unlock()
			if ok {
				ch <- msg
			}
		}
		// 事件（无 id）暂不订阅；导航等待用轮询 readyState 实现。
	}
}

func (c *cdpConn) fail(err error) {
	c.closeOnce.Do(func() {
		c.pendMu.Lock()
		c.closed = true
		c.closeErr = err
		pend := c.pending
		c.pending = make(map[int]chan cdpMessage)
		c.pendMu.Unlock()
		for id, ch := range pend {
			_ = id
			close(ch)
		}
		_ = c.ws.Close()
	})
}

// call 发送 CDP 命令并等待响应。
func (c *cdpConn) call(method string, params any, sessionID string, timeout time.Duration) (json.RawMessage, error) {
	c.pendMu.Lock()
	if c.closed {
		err := c.closeErr
		c.pendMu.Unlock()
		if err == nil {
			err = errors.New("CDP 连接已关闭")
		}
		return nil, err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpMessage, 1)
	c.pending[id] = ch
	c.pendMu.Unlock()

	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	msg := map[string]any{"id": id, "method": method}
	if raw != nil {
		msg["params"] = raw
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	b, _ := json.Marshal(msg)

	c.writeMu.Lock()
	err := c.ws.WriteMessage(websocket.TextMessage, b)
	c.writeMu.Unlock()
	if err != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, fmt.Errorf("CDP 写入 %s 失败: %w", method, err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("CDP %s 中断（连接关闭）", method)
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("CDP %s: %s", method, resp.Error.Message)
		}
		return resp.Result, nil
	case <-timer.C:
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, fmt.Errorf("CDP %s 超时（%s）", method, timeout)
	}
}

func (c *cdpConn) close() {
	c.fail(errors.New("closed by client"))
}

// ---------------------------------------------------------------------------
// 浏览器发现与启动
// ---------------------------------------------------------------------------

type browserOpts struct {
	Browser     string `json:"browser"`
	Headless    *bool  `json:"headless"`
	Executable  string `json:"executable"`
	UserDataDir string `json:"userDataDir"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Args        any    `json:"args"` // string 或 []string
	AttachPort  int    `json:"attachPort"`
	TimeoutMs   int    `json:"timeoutMs"`
}

var devtoolsRe = regexp.MustCompile(`DevTools listening on (ws://\S+)`)

// browserCandidates 返回某平台可能的浏览器可执行文件（按优先级）。
func browserCandidates(kind string) []string {
	switch runtime.GOOS {
	case "windows":
		pf := os.Getenv("PROGRAMFILES")
		pf86 := os.Getenv("PROGRAMFILES(X86)")
		local := os.Getenv("LOCALAPPDATA")
		all := map[string][]string{
			"chrome": {filepath.Join(pf, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(pf86, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(local, "Google", "Chrome", "Application", "chrome.exe")},
			"edge": {filepath.Join(pf86, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(pf, "Microsoft", "Edge", "Application", "msedge.exe")},
			"brave":    {filepath.Join(pf, "BraveSoftware", "Brave-Browser", "Application", "brave.exe")},
			"chromium": {"chromium.exe", "chromium"},
			"firefox": {filepath.Join(pf, "Mozilla Firefox", "firefox.exe"),
				filepath.Join(pf86, "Mozilla Firefox", "firefox.exe")},
		}
		return all[kind]
	case "darwin":
		app := "/Applications"
		all := map[string][]string{
			"chrome":   {filepath.Join(app, "Google Chrome.app", "Contents", "MacOS", "Google Chrome")},
			"edge":     {filepath.Join(app, "Microsoft Edge.app", "Contents", "MacOS", "Microsoft Edge")},
			"brave":    {filepath.Join(app, "Brave Browser.app", "Contents", "MacOS", "Brave Browser")},
			"chromium": {filepath.Join(app, "Chromium.app", "Contents", "MacOS", "Chromium")},
			"firefox":  {filepath.Join(app, "Firefox.app", "Contents", "MacOS", "firefox")},
		}
		return all[kind]
	default: // linux & 其它 unix
		all := map[string][]string{
			"chrome":   {"google-chrome", "google-chrome-stable"},
			"edge":     {"microsoft-edge", "microsoft-edge-stable"},
			"brave":    {"brave-browser", "brave"},
			"chromium": {"chromium", "chromium-browser", "chrome"},
			"firefox":  {"firefox", "firefox-esr"},
		}
		return all[kind]
	}
}

var browserOrder = []string{"chrome", "chromium", "edge", "brave", "firefox"}

// findBrowser 按偏好返回 (路径, 类型)。
func findBrowser(kind string) (string, string, error) {
	if kind == "" || kind == "auto" {
		for _, k := range browserOrder {
			if p, ok := lookupBrowser(k); ok {
				return p, k, nil
			}
		}
		return "", "", errors.New("未找到受支持的浏览器：请安装 Chrome / Chromium / Edge / Brave / Firefox，" +
			"或通过 executable 参数指定浏览器路径")
	}
	if p, ok := lookupBrowser(kind); ok {
		return p, kind, nil
	}
	return "", "", fmt.Errorf("未找到浏览器 %q（可尝试 browser=auto 或 executable=<路径>）", kind)
}

func lookupBrowser(kind string) (string, bool) {
	for _, cand := range browserCandidates(kind) {
		if p, err := exec.LookPath(cand); err == nil && p != "" {
			return p, true
		}
		if _, err := os.Stat(cand); err == nil {
			return cand, true
		}
	}
	return "", false
}

func argList(v any) []string {
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) == "" {
			return nil
		}
		return strings.Fields(t)
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return nil
}

// Open 启动（或附加）浏览器并新建标签页，返回 sessionID。
func (b *BrowserBridge) Open(optsJSON string) (string, error) {
	opts := browserOpts{}
	if strings.TrimSpace(optsJSON) != "" {
		if err := json.Unmarshal([]byte(optsJSON), &opts); err != nil {
			return "", fmt.Errorf("browser_open 参数解析失败: %w", err)
		}
	}
	headless := true
	if opts.Headless != nil {
		headless = *opts.Headless
	}
	if opts.Width <= 0 {
		opts.Width = 1280
	}
	if opts.Height <= 0 {
		opts.Height = 900
	}
	timeout := 30 * time.Second
	if opts.TimeoutMs > 0 {
		timeout = time.Duration(opts.TimeoutMs) * time.Millisecond
	}

	var wsURL string
	var cmd *exec.Cmd
	var profileDir string

	if opts.AttachPort > 0 {
		// 附加到已运行的浏览器（用户自己带调试端口启动的 chrome）
		var err error
		wsURL, err = wsFromPort(opts.AttachPort)
		if err != nil {
			return "", err
		}
	} else {
		exe := opts.Executable
		kind := opts.Browser
		if exe == "" {
			p, k, err := findBrowser(kind)
			if err != nil {
				return "", err
			}
			exe, kind = p, k
		} else {
			kind = "custom"
		}
		// Firefox 走的是 WebDriver BiDi（CDP 子集不完整），无法用本桥驱动；
		// 明确告知而不是让用户干等「启动超时」。
		if kind == "firefox" {
			return "", fmt.Errorf("暂不支持 Firefox（其远程调试走 WebDriver BiDi，与 CDP 不兼容）；" +
				"请安装/使用 Chrome、Chromium、Edge 或 Brave，或用 executable 参数指向 Chromium 内核浏览器")
		}
		profileDir = opts.UserDataDir
		if profileDir == "" {
			tmp, err := os.MkdirTemp("", "mizar-browser-")
			if err != nil {
				return "", err
			}
			profileDir = tmp
		}
		args := browserLaunchArgs(kind, headless, profileDir, opts.Width, opts.Height, argList(opts.Args))
		cmd = exec.Command(exe, args...)
		// 关键：remote-debugging-port=0 让内核自己挑空闲端口，从 stderr 读实际地址，
		// 避免多个会话抢端口 / 端口被占用。
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return "", err
		}
		cmd.Stdout = nil
		if err := cmd.Start(); err != nil {
			return "", fmt.Errorf("启动浏览器 %s 失败: %w", exe, err)
		}
		wsCh := make(chan string, 1)
		go func() {
			sc := bufio.NewScanner(stderr)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			for sc.Scan() {
				if m := devtoolsRe.FindStringSubmatch(sc.Text()); m != nil {
					select {
					case wsCh <- m[1]:
					default:
					}
				}
			}
		}()
		select {
		case u := <-wsCh:
			wsURL = u
		case <-time.After(timeout):
			_ = cmd.Process.Kill()
			return "", fmt.Errorf("浏览器启动超时（%s），未拿到 DevTools 地址", timeout)
		}
	}

	cdp, err := dialCDP(wsURL)
	if err != nil {
		if cmd != nil {
			_ = cmd.Process.Kill()
		}
		return "", err
	}
	s := &browserSession{cdp: cdp, cmd: cmd, profile: profileDir, width: opts.Width, height: opts.Height}
	if err := s.attachOrCreatePage("about:blank", timeout); err != nil {
		cdp.close()
		if cmd != nil {
			_ = cmd.Process.Kill()
		}
		return "", err
	}
	// 固定视口，避免 headless 默认 800x600 导致截图/点击坐标错乱
	_, _ = cdp.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": opts.Width, "height": opts.Height, "deviceScaleFactor": 1, "mobile": false,
	}, s.sessionID, 5*time.Second)

	b.mu.Lock()
	b.next++
	id := fmt.Sprintf("bw%d", b.next)
	s.id = id
	b.sessions[id] = s
	b.mu.Unlock()
	return id, nil
}

// browserLaunchArgs 组装启动参数。
func browserLaunchArgs(kind string, headless bool, profileDir string, w, h int, extra []string) []string {
	args := []string{
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-breakpad",
		"--disable-features=Translate,OptimizationHints,MediaRouter",
		"--disable-dev-shm-usage",
		"--disable-extensions",
		"--disable-popup-blocking",
		"--hide-scrollbars",
		"--mute-audio",
		"--window-size=" + strconv.Itoa(w) + "," + strconv.Itoa(h),
	}
	if headless {
		args = append(args, "--headless=new", "--disable-gpu")
	}
	if kind == "firefox" {
		// Firefox 走 WebDriver BiDi / 兼容 CDP 子集，不支持 --headless=old 等 Chrome 参数
		args = []string{"--remote-debugging-port=0", "--no-first-run"}
		if headless {
			args = append(args, "-headless")
		}
		return append(args, extra...)
	}
	// root 下（容器/服务器）必须关沙箱，否则内核直接退出
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		args = append(args, "--no-sandbox", "--disable-setuid-sandbox")
	}
	return append(args, extra...)
}

// wsFromPort 查询已运行浏览器暴露的 DevTools 地址。
func wsFromPort(port int) (string, error) {
	url := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", fmt.Errorf("无法连接 %s（浏览器是否以 --remote-debugging-port=%d 启动？）: %w", url, port, err)
	}
	defer resp.Body.Close()
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.WS == "" {
		return "", fmt.Errorf("端口 %d 未返回 webSocketDebuggerUrl", port)
	}
	return v.WS, nil
}

// attachOrCreatePage 复用已有标签页（若有）或新建，建立 flatten 会话。
func (s *browserSession) attachOrCreatePage(url string, timeout time.Duration) error {
	// 优先复用现成 page 目标（附加已有浏览器时有）
	if res, err := s.cdp.call("Target.getTargets", nil, "", 10*time.Second); err == nil {
		var out struct {
			TargetInfos []struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
				URL      string `json:"url"`
			} `json:"targetInfos"`
		}
		if json.Unmarshal(res, &out) == nil {
			for _, t := range out.TargetInfos {
				if t.Type == "page" && !strings.HasPrefix(t.URL, "devtools://") {
					if err := s.attach(t.TargetID, timeout); err == nil {
						return nil
					}
				}
			}
		}
	}
	res, err := s.cdp.call("Target.createTarget", map[string]any{"url": url}, "", timeout)
	if err != nil {
		return fmt.Errorf("新建标签页失败: %w", err)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(res, &created); err != nil || created.TargetID == "" {
		return fmt.Errorf("新建标签页返回异常: %s", string(res))
	}
	return s.attach(created.TargetID, timeout)
}

func (s *browserSession) attach(targetID string, timeout time.Duration) error {
	res, err := s.cdp.call("Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, "", timeout)
	if err != nil {
		return fmt.Errorf("attach 标签页失败: %w", err)
	}
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.SessionID == "" {
		return fmt.Errorf("attach 返回异常: %s", string(res))
	}
	s.mu.Lock()
	s.targetID = targetID
	s.sessionID = out.SessionID
	s.mu.Unlock()
	// 打开 Page/Runtime 域（失败不致命）
	_, _ = s.cdp.call("Page.enable", nil, out.SessionID, timeout)
	_, _ = s.cdp.call("Runtime.enable", nil, out.SessionID, timeout)
	return nil
}

// ---------------------------------------------------------------------------
// 会话查询
// ---------------------------------------------------------------------------

func (b *BrowserBridge) get(id string) (*browserSession, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.sessions[id]
	if !ok {
		// 空 id 且仅有一个会话时自动选中（插件侧少一次交互）
		if id == "" && len(b.sessions) == 1 {
			for _, only := range b.sessions {
				return only, nil
			}
		}
		return nil, fmt.Errorf("浏览器会话 %q 不存在（先调用 browser_open 创建）", id)
	}
	return s, nil
}

func (s *browserSession) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	s.mu.Lock()
	sid := s.sessionID
	s.mu.Unlock()
	return s.cdp.call(method, params, sid, timeout)
}

// eval 在页面里执行 JS，返回按值 JSON 化的结果。
func (s *browserSession) eval(expr string, timeout time.Duration) (string, error) {
	res, err := s.call("Runtime.evaluate", map[string]any{
		"expression":                  expr,
		"returnByValue":               true,
		"awaitPromise":                true,
		"userGesture":                 true,
		"allowUnsafeEvalBlockedByCSP": true,
	}, timeout)
	if err != nil {
		return "", err
	}
	var out struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
			Desc  string          `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
				Value       any    `json:"value"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", fmt.Errorf("解析 eval 结果失败: %w", err)
	}
	if out.ExceptionDetails != nil {
		msg := out.ExceptionDetails.Text
		if out.ExceptionDetails.Exception != nil {
			if d := out.ExceptionDetails.Exception.Description; d != "" {
				msg = d
			} else if v := out.ExceptionDetails.Exception.Value; v != nil {
				msg = fmt.Sprint(v)
			}
		}
		return "", fmt.Errorf("页面 JS 异常: %s", strings.TrimSpace(msg))
	}
	if len(out.Result.Value) > 0 && string(out.Result.Value) != "null" {
		// 字符串结果直接给原文（模型读 \uXXXX 转义很痛苦），对象/数组/数字给 JSON
		if out.Result.Type == "string" {
			var plain string
			if json.Unmarshal(out.Result.Value, &plain) == nil {
				return plain, nil
			}
		}
		return string(out.Result.Value), nil
	}
	if out.Result.Desc != "" {
		b, _ := json.Marshal(out.Result.Desc)
		return string(b), nil
	}
	if out.Result.Type == "undefined" {
		return "null", nil
	}
	return "null", nil
}

// ---------------------------------------------------------------------------
// 对外命令（均为 JSON 返回或直接文本）
// ---------------------------------------------------------------------------

// Goto 导航到 url 并等待文档就绪。
func (b *BrowserBridge) Goto(id, url string, timeoutMs int) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if timeoutMs <= 0 {
		timeoutMs = 20000
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond
	if _, err := s.call("Page.navigate", map[string]any{"url": url}, timeout); err != nil {
		return "", err
	}
	deadline := time.Now().Add(timeout)
	for {
		state, err := s.eval("document.readyState", 5*time.Second)
		state = strings.Trim(state, `"`)
		if err == nil && (state == "complete" || state == "interactive") {
			// 再等一拍，让同步渲染完成
			time.Sleep(150 * time.Millisecond)
			return s.pageInfo()
		}
		if time.Now().After(deadline) {
			info, _ := s.pageInfo()
			return info, fmt.Errorf("导航超时（%s），页面可能仍在加载", timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s *browserSession) pageInfo() (string, error) {
	out, err := s.eval(`(function(){return {url:location.href,title:document.title,readyState:document.readyState}})()`, 10*time.Second)
	if err != nil {
		return "", err
	}
	return out, nil
}

// Eval 执行 JS 表达式：字符串结果返回原文，其它返回 JSON。
func (b *BrowserBridge) Eval(id, expr string) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(expr) == "" {
		return "", errors.New("expr 不能为空")
	}
	return s.eval(expr, 30*time.Second)
}

// Click 点击元素。selector 支持 CSS 或 "text=按钮文字"。
func (b *BrowserBridge) Click(id, selector string) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(selector) == "" {
		return "", errors.New("selector 不能为空")
	}
	js := clickJS(selector)
	out, err := s.eval(js, 20*time.Second)
	if err != nil {
		return "", err
	}
	return out, nil
}

// clickJS 生成点击表达式：selector 为空/文本匹配时用 textContent 模糊匹配。
func clickJS(selector string) string {
	if txt, ok := strings.CutPrefix(selector, "text="); ok {
		q, _ := json.Marshal(strings.TrimSpace(txt))
		return `(function(){var q=` + string(q) + `;
var all=[].slice.call(document.querySelectorAll('a,button,[role=button],input[type=submit],input[type=button],summary,li,span,div,label'));
function vis(e){var r=e.getBoundingClientRect();var st=getComputedStyle(e);return r.width>0&&r.height>0&&st.visibility!=='hidden'&&st.display!=='none';}
var cand=all.filter(function(e){return vis(e)&&(e.innerText||'').trim().indexOf(q)>=0;});
if(!cand.length){throw new Error('未找到文本包含「'+q+'」的可点击元素');}
cand.sort(function(a,b){return (a.innerText||'').length-(b.innerText||'').length;});
var el=cand[0];el.scrollIntoView({block:'center'});el.click();
return {ok:true,clicked:(el.innerText||'').trim().slice(0,60),tag:el.tagName.toLowerCase()};})()`
	}
	q, _ := json.Marshal(selector)
	return `(function(){var el=document.querySelector(` + string(q) + `);
if(!el){throw new Error('未找到元素: '+` + string(q) + `);}
el.scrollIntoView({block:'center'});
if(typeof el.focus==='function'){try{el.focus()}catch(e){}}
el.click();
return {ok:true,tag:el.tagName.toLowerCase(),text:(el.innerText||'').trim().slice(0,60)};})()`
}

// Type 向输入框填值（触发 input/change 事件），submit 为 true 时回车/提交表单。
func (b *BrowserBridge) Type(id, selector, text string, submit bool) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(selector) == "" {
		return "", errors.New("selector 不能为空")
	}
	q, _ := json.Marshal(selector)
	t, _ := json.Marshal(text)
	sub := "false"
	if submit {
		sub = "true"
	}
	js := `(function(){var el=document.querySelector(` + string(q) + `);
if(!el){throw new Error('未找到输入框: '+` + string(q) + `);}
el.scrollIntoView({block:'center'});
if(typeof el.focus==='function'){el.focus();}
var val=` + string(t) + `;
if(el.isContentEditable){el.textContent=val;}else{el.value=val;}
el.dispatchEvent(new Event('input',{bubbles:true}));
el.dispatchEvent(new Event('change',{bubbles:true}));
if(` + sub + `){ if(el.form && typeof el.form.requestSubmit==='function'){ el.form.requestSubmit(); }
 else { el.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',code:'Enter',keyCode:13,bubbles:true})); } }
return {ok:true,value:(el.value!==undefined?String(el.value):val).slice(0,120)};})()`
	return s.eval(js, 20*time.Second)
}

// Snapshot 返回页面结构摘要（url/title/text/links/fields）。
func (b *BrowserBridge) Snapshot(id, selector string) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	sel := "null"
	if strings.TrimSpace(selector) != "" {
		q, _ := json.Marshal(selector)
		sel = string(q)
	}
	js := `(function(){var q=` + sel + `;
var root=q?document.querySelector(q):document.body;
if(!root){throw new Error('未找到元素: '+q);}
var text=(root.innerText||'').replace(/\n{3,}/g,'\n\n').trim().slice(0,8000);
var links=[].slice.call(root.querySelectorAll('a[href]')).slice(0,80).map(function(a){return {text:(a.innerText||'').trim().slice(0,80),href:a.href};});
var fields=[].slice.call(root.querySelectorAll('input,textarea,select,button')).slice(0,80).map(function(e){return {tag:e.tagName.toLowerCase(),type:e.type||'',name:e.name||'',id:e.id||'',placeholder:e.placeholder||'',label:(e.innerText||e.value||'').trim().slice(0,60),value:(e.type==='password'?'***':String(e.value===undefined?'':e.value)).slice(0,80)};});
return {url:location.href,title:document.title,text:text,links:links,fields:fields,scrollHeight:document.body?document.body.scrollHeight:0};})()`
	return s.eval(js, 20*time.Second)
}

// HTML 返回元素 outerHTML。
func (b *BrowserBridge) HTML(id, selector string) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	var raw string
	if strings.TrimSpace(selector) == "" {
		raw, err = s.eval("document.documentElement.outerHTML", 20*time.Second)
	} else {
		q, _ := json.Marshal(selector)
		raw, err = s.eval("(function(){var el=document.querySelector("+string(q)+");if(!el)throw new Error('未找到元素: "+selector+"');return el.outerHTML;})()", 20*time.Second)
	}
	if err != nil {
		return "", err
	}
	// eval 返回的是 JSON 编码值（字符串带引号/转义），HTML 直接给出原文更好用
	var plain string
	if json.Unmarshal([]byte(raw), &plain) == nil {
		return plain, nil
	}
	return raw, nil
}

// Screenshot 截图到本地文件，返回 JSON（路径/大小）。
func (b *BrowserBridge) Screenshot(id, path string, fullPage bool) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(path) == "" {
		return "", errors.New("path 不能为空")
	}
	beyond := "false"
	if fullPage {
		beyond = "true"
	}
	res, err := s.call("Page.captureScreenshot", map[string]any{
		"format": "png", "captureBeyondViewport": fullPage,
	}, 30*time.Second)
	_ = beyond
	if err != nil {
		return "", err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.Data == "" {
		return "", fmt.Errorf("截图返回异常: %s", truncate(string(res), 200))
	}
	data, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	abs, _ := filepath.Abs(path)
	return fmt.Sprintf(`{"ok":true,"path":%q,"bytes":%d}`, abs, len(data)), nil
}

// Tabs 列出标签页。
func (b *BrowserBridge) Tabs(id string) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	res, err := s.cdp.call("Target.getTargets", nil, "", 10*time.Second)
	if err != nil {
		return "", err
	}
	var out struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	_ = json.Unmarshal(res, &out)
	s.mu.Lock()
	active := s.targetID
	s.mu.Unlock()
	type tab struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		URL    string `json:"url"`
		Active bool   `json:"active"`
	}
	tabs := make([]tab, 0, len(out.TargetInfos))
	for _, t := range out.TargetInfos {
		if t.Type != "page" {
			continue
		}
		tabs = append(tabs, tab{ID: t.TargetID, Title: t.Title, URL: t.URL, Active: t.TargetID == active})
	}
	bs, _ := json.Marshal(map[string]any{"active": active, "tabs": tabs})
	return string(bs), nil
}

// NewTab 新建标签页并切换过去。
func (b *BrowserBridge) NewTab(id, url string) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(url) == "" {
		url = "about:blank"
	}
	res, err := s.cdp.call("Target.createTarget", map[string]any{"url": url}, "", 20*time.Second)
	if err != nil {
		return "", err
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(res, &created); err != nil || created.TargetID == "" {
		return "", fmt.Errorf("新建标签页返回异常: %s", truncate(string(res), 200))
	}
	if err := s.attach(created.TargetID, 20*time.Second); err != nil {
		return "", err
	}
	_, _ = s.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": s.width, "height": s.height, "deviceScaleFactor": 1, "mobile": false,
	}, 5*time.Second)
	info, _ := s.pageInfo()
	return fmt.Sprintf(`{"ok":true,"targetId":%q,"page":%s}`, created.TargetID, info), nil
}

// Wait 等待元素出现。
func (b *BrowserBridge) Wait(id, selector string, timeoutMs int) (string, error) {
	s, err := b.get(id)
	if err != nil {
		return "", err
	}
	if timeoutMs <= 0 {
		timeoutMs = 15000
	}
	q, _ := json.Marshal(selector)
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		out, err := s.eval("!!document.querySelector("+string(q)+")", 10*time.Second)
		if err == nil && out == "true" {
			return fmt.Sprintf(`{"ok":true,"selector":%q,"found":true}`, selector), nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("等待元素超时（%dms）: %s", timeoutMs, selector)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// Close 关闭会话（标签页 + 浏览器进程）。
func (b *BrowserBridge) Close(id string) error {
	b.mu.Lock()
	s, ok := b.sessions[id]
	if ok {
		delete(b.sessions, id)
	}
	b.mu.Unlock()
	if !ok {
		return nil
	}
	// 尽量优雅关闭浏览器（附着的浏览器只关标签页，不杀进程）
	if s.cmd != nil {
		_, _ = s.cdp.call("Browser.close", nil, "", 3*time.Second)
	}
	s.mu.Lock()
	tid := s.targetID
	s.mu.Unlock()
	if s.cmd == nil && tid != "" {
		_, _ = s.cdp.call("Target.closeTarget", map[string]any{"targetId": tid}, "", 3*time.Second)
	}
	s.cdp.close()
	if s.cmd != nil && s.cmd.Process != nil {
		done := make(chan struct{})
		go func() { _, _ = s.cmd.Process.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = s.cmd.Process.Kill()
		}
	}
	if s.profile != "" && strings.Contains(s.profile, "mizar-browser-") {
		_ = os.RemoveAll(s.profile)
	}
	return nil
}

// CloseAll 关闭所有会话（进程退出/插件卸载时调用）。
func (b *BrowserBridge) CloseAll() {
	b.mu.Lock()
	ids := make([]string, 0, len(b.sessions))
	for id := range b.sessions {
		ids = append(ids, id)
	}
	b.mu.Unlock()
	for _, id := range ids {
		_ = b.Close(id)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
