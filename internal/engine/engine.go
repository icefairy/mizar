// Package engine 封装 goja JS 引擎与 esbuild TS 编译管线。
package engine

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/evanw/esbuild/pkg/api"
)

// Engine 是 goja 运行时 + 宿主函数注册的封装。
type Engine struct {
	vm          *goja.Runtime
	host        *HostFuncs
	closed      bool
	callTimeout time.Duration
	runTimeout  time.Duration
	// hostBudget 宿主函数调用预算（P3）：防「一次回调里调一万次」这类放大攻击。
	// nil = 不限（默认，保持现行为）。
	hostBudget *hostBudget
}

const defaultTimeout = 30 * time.Second

// HostFuncs 是宿主注册给 JS 插件的函数集（Go 能力）。
type HostFuncs struct {
	HTTPGet  func(url string) (string, error)
	HTTPPost func(url, body string) (string, error)
	// HTTPRequest 统一 HTTP 请求：method 任意（GET/POST/PUT/DELETE/PATCH...），
	// headersJSON 形如 {"Authorization":"Bearer xxx","X-Custom":"v"}（可空）。
	HTTPRequest func(method, url, body, headersJSON string) (string, error)
	JSONDecode  func(s string) (map[string]any, error)
	JSONEncode  func(v any) (string, error)
	FSRead      func(path string) (string, error)
	// FSReadRange 有界读取（seek 语义）：从 offset 读最多 length 字节，
	// 返回 [content, totalSize, error]。插件读大文件时用循环分片，
	// 替代 fs_read 的全量读（10MB 上限）。
	FSReadRange func(path string, offset, length int64) (string, int64, error)
	FSWrite     func(path, content string) error
	FSList      func(dir string) ([]string, error)
	ShellExec   func(cmd string) (string, error)
	// LSPUnregisterDiagnostic 插件热重载时按名字移除诊断提供者
	LSPUnregisterDiagnostic func(name string)
	// LSPUnregisterCompletion 插件热重载时按名字移除补全提供者
	LSPUnregisterCompletion func(name string)
	// name: 提供者名称；fn: (uri string) => jsonString（诊断数组）
	LSPRegisterDiagnostic func(name string, fn func(uri string) string) error
	// LSPRegisterCompletion 注册 LSP 补全提供者（JS 插件用）。
	// name: 提供者名称；fn: (uri string, line, col int) => jsonString（补全数组）
	LSPRegisterCompletion func(name string, fn func(uri string, line, col int) string) error
	LLMChat               func(messagesJSON string) (string, error)
	// AIChat 插件直连 LLM 对话（非流式）：ai_chat(reqJSON) -> string。
	// reqJSON 为 llm.AIChatRequest JSON（model/system/messages/temperature/
	// max_tokens/thinking/images/video），返回 assistant 纯文本。
	// nil 时不注册该函数。
	AIChat func(reqJSON string) (string, error)
	// AIChatStream 插件直连 LLM 对话（流式）：ai_chat_stream(reqJSON, onDelta)。
	// onDelta 同步回调（阻塞式，同一 goroutine）收到分片 JSON：
	// {"thinking":"...","content":"..."}。阻塞直到流结束，返回完整文本。
	// nil 时不注册该函数。
	AIChatStream func(reqJSON string, onDelta func(deltaJSON string)) (string, error)
	Log          func(msg string)
	Sleep        func(ms int)
	// Env 读取环境变量：env(name) -> 值（不存在返回空串）。
	// 插件用 env("HOME") 定位用户目录，避免硬编码 /root。nil 时不注册。
	Env func(name string) string
	// WSEmit 向所有 WS 客户端广播自定义事件（event + JSON 数据）。
	WSEmit func(event, dataJSON string)
	// WSClient 插件 WS 客户端桥（连外部 WS 服务，如飞书长连接）。
	WSClient *WSClientBridge
	// DBQuery 内置数据库查询：db_query(driver, dsn, sql) -> JSON。
	// driver 白名单: sqlite3 / mysql / postgres。nil 时不注册该函数。
	DBQuery func(driver, dsn, sql string) (string, error)
	// DBExecBatch 事务批量执行：db_exec_batch(driver, dsn, sqlsJSON) -> JSON。
	// sqlsJSON 为 SQL 字符串数组，全部语句一个事务内执行，失败整体回滚。
	// nil 时不注册该函数。
	DBExecBatch func(driver, dsn, sqlsJSON string) (string, error)
	// DBClose 关闭连接：db_close(driver, dsn) -> JSON。丢弃会话残留（PRAGMA/SET/临时表），
	// 下次 db_query 调用会重建连接。nil 时不注册该函数。
	DBClose func(driver, dsn string) (string, error)
	// MCPCall 调用外部 MCP server 工具：mcp_call(server, tool, argsJSON) -> 文本。
	// 覆盖内置驱动之外的长尾能力（Redis/Kafka/MongoDB/ClickHouse 等）。
	// nil 时不注册该函数。
	MCPCall func(server, tool, argsJSON string) (string, error)
	// HostListen 在插件侧启动一个 HTTP 服务器。
	// addr: 监听地址（如 ":8080"），handler: JS 函数 (requestJSON string) => string。
	// requestJSON: {"method":"GET","path":"/","headers":{...},"body":""}
	// 返回: {"status":200,"headers":{...},"body":"..."}
	// nil 时不注册该函数。
	HostListen func(addr string, handler func(requestJSON string) string) (string, error)
	// NetBridge 插件 TCP 网络能力（listen/dial/send/recv/close/stop）。
	NetBridge *NetBridge
	// FTPBridge 插件 FTP 客户端能力（connect/list/upload/download/mkdir/rmdir/delete/rename/close）。
	FTPBridge *FTPBridge
	// BrowserBridge 插件真实浏览器驱动（CDP 直连客户机已有的 Chrome/Chromium/Edge/Brave/Firefox）。
	// 注册 browser_open/goto/eval/click/type/snapshot/html/screenshot/tabs/new_tab/wait/close。
	// nil 时不注册这些函数。
	BrowserBridge *BrowserBridge
	// PC-use（Windows 桌面自动化）宿主函数。参数与返回均为 JSON 字符串，
	// 由 internal/win32 实现；非 Windows 构建返回明确错误。
	// 字段始终非 nil 时 JS 全局函数才存在（main.go 负责接线）。
	PcListWindows    func(argsJSON string) (string, error)
	PcListControls   func(argsJSON string) (string, error)
	PcGetWindowInfo  func(argsJSON string) (string, error)
	PcActivateWindow func(argsJSON string) (string, error)
	PcClick          func(argsJSON string) (string, error)
	PcSendKey        func(argsJSON string) (string, error)
	PcTypeText       func(argsJSON string) (string, error)
	PcScreenshot     func(argsJSON string) (string, error)
	PcOcr            func(argsJSON string) (string, error)
	PcOcrVLM         func(argsJSON string) (string, error)
	PcFindText       func(argsJSON string) (string, error)
	// HookOn 注册挂载点回调：hook_on(eventName, jsCallback)。
	// eventName 归一化（大小写/连字符/下划线不敏感）; jsCallback 为 JS 函数 (ctxJSON)=>string。
	// nil 时不注册该函数。
	HookOn func(event string, cb func(ctxJSON string) (string, error)) error
}

// cjsShim 让 esbuild 的 CommonJS 输出能在 goja 中运行。
const cjsShim = `var module = {exports:{}};
var exports = module.exports;
`

// New 创建引擎并注册宿主函数。
func New(host *HostFuncs) (*Engine, error) {
	if host == nil {
		host = &HostFuncs{}
	}
	e := &Engine{vm: goja.New(), host: host, callTimeout: defaultTimeout, runTimeout: defaultTimeout}
	if err := e.registerHostFuncs(); err != nil {
		return nil, fmt.Errorf("register host funcs: %w", err)
	}
	if _, err := e.vm.RunScript("__cjs_shim__", cjsShim); err != nil {
		return nil, fmt.Errorf("cjs shim: %w", err)
	}
	return e, nil
}

func (e *Engine) registerHostFuncs() error {
	h := e.host
	// guarded 包装需要预算的宿主函数（有 I/O 的：网络/文件/DB/MCP/子进程）。
	// 纯函数（分词/编解码/token 计数/wasm）不计量——它们没有放大风险，
	// 计量反而给正常的高频调用（如逐条 tokenize）加错误。
	guarded := func(name string, fn any) {
		e.vm.Set(name, wrapBudget(e, name, fn))
	}
	reg := func(name string, fn any) {
		_ = e.vm.Set(name, fn)
	}
	// 预算控制面（插件可用）：hook_budget(n) 收紧/放开当前引擎的调用预算。
	reg("hook_budget", func(n int) string {
		e.SetHostBudget(n)
		return fmt.Sprintf("宿主函数预算已设为 %d（<=0 表示不限）", n)
	})
	// 纯函数标准库（无 I/O、零副作用），引擎创建时无条件注册
	registerStdlib(reg)
	// 中文+英文分词宿主函数（seg_cut / seg_pos）
	registerSeg(reg)
	// 记忆检索批量打分宿主函数（mem_tokenize / mem_score）
	registerMem(reg)
	// Zig→wasm 计算内核（wasm_invoke / wasm_invoke_b64 / wasm_kernels）
	registerWasm(reg)
	// 敏感信息脱敏（redact_text / redact_text_phone）——P3，插件安全能力面
	registerRedact(reg)
	if h.HTTPGet != nil {
		guarded("http_get", h.HTTPGet)
	}
	if h.HTTPPost != nil {
		guarded("http_post", h.HTTPPost)
	}
	if h.HTTPRequest != nil {
		guarded("http_request", h.HTTPRequest)
	}
	if h.JSONDecode != nil {
		reg("json_decode", h.JSONDecode)
	}
	if h.JSONEncode != nil {
		reg("json_encode", h.JSONEncode)
	}
	if h.FSRead != nil {
		guarded("fs_read", h.FSRead)
	}
	if h.FSReadRange != nil {
		guarded("fs_read_range", h.FSReadRange)
	}
	if h.FSWrite != nil {
		guarded("fs_write", h.FSWrite)
	}
	if h.FSList != nil {
		guarded("fs_list", h.FSList)
	}
	if h.ShellExec != nil {
		guarded("shell_exec", h.ShellExec)
	}
	// PC-use：窗口/控件/输入/截图/OCR，全部有 I/O 或子进程，纳入预算与超时控制。
	if h.PcListWindows != nil {
		guarded("pc_list_windows", h.PcListWindows)
	}
	if h.PcListControls != nil {
		guarded("pc_list_controls", h.PcListControls)
	}
	if h.PcGetWindowInfo != nil {
		guarded("pc_window_info", h.PcGetWindowInfo)
	}
	if h.PcActivateWindow != nil {
		guarded("pc_activate_window", h.PcActivateWindow)
	}
	if h.PcClick != nil {
		guarded("pc_click", h.PcClick)
	}
	if h.PcSendKey != nil {
		guarded("pc_send_key", h.PcSendKey)
	}
	if h.PcTypeText != nil {
		guarded("pc_type_text", h.PcTypeText)
	}
	if h.PcScreenshot != nil {
		guarded("pc_screenshot", h.PcScreenshot)
	}
	if h.PcOcr != nil {
		guarded("pc_ocr", h.PcOcr)
	}
	if h.PcOcrVLM != nil {
		guarded("pc_ocr_vlm", h.PcOcrVLM)
	}
	if h.PcFindText != nil {
		guarded("pc_find_text", h.PcFindText)
	}
	if h.LSPRegisterDiagnostic != nil {
		reg("lsp_register_diagnostic", h.LSPRegisterDiagnostic)
	}
	if h.LSPRegisterCompletion != nil {
		reg("lsp_register_completion", h.LSPRegisterCompletion)
	}
	if h.LLMChat != nil {
		reg("llm_chat", h.LLMChat)
	}
	if h.AIChat != nil {
		reg("ai_chat", h.AIChat)
	}
	if h.AIChatStream != nil {
		reg("ai_chat_stream", func(reqJSON string, cb goja.Value) (string, error) {
			if cb == nil || goja.IsUndefined(cb) || goja.IsNull(cb) {
				return "", fmt.Errorf("ai_chat_stream: 第二个参数必须是函数")
			}
			fn, ok := goja.AssertFunction(cb)
			if !ok {
				return "", fmt.Errorf("ai_chat_stream: 第二个参数必须是函数")
			}
			return h.AIChatStream(reqJSON, func(deltaJSON string) {
				_, _ = fn(goja.Undefined(), e.vm.ToValue(deltaJSON))
			})
		})
	}
	if h.Log != nil {
		reg("log", h.Log)
	}
	if h.Sleep != nil {
		reg("sleep", h.Sleep)
	}
	if h.Env != nil {
		reg("env", h.Env)
	}
	if h.WSEmit != nil {
		reg("ws_emit", h.WSEmit)
	}
	if h.DBQuery != nil {
		guarded("db_query", h.DBQuery)
	}
	if h.DBExecBatch != nil {
		guarded("db_exec_batch", h.DBExecBatch)
	}
	if h.DBClose != nil {
		reg("db_close", h.DBClose)
	}
	if h.MCPCall != nil {
		guarded("mcp_call", h.MCPCall)
	}
	if h.HookOn != nil {
		// hook_on(eventName, jsCallback)：goja 对 (string,error) 多返回值
		// 自动适配不可靠，手动接收 goja.Value 并 AssertFunction 包装。
		reg("hook_on", func(event string, cb goja.Value) error {
			if cb == nil || goja.IsUndefined(cb) || goja.IsNull(cb) {
				return fmt.Errorf("hook_on: 回调不能为空")
			}
			fn, ok := goja.AssertFunction(cb)
			if !ok {
				return fmt.Errorf("hook_on: 第二个参数必须是函数")
			}
			return h.HookOn(event, func(ctxJSON string) (string, error) {
				res, err := fn(goja.Undefined(), e.vm.ToValue(ctxJSON))
				if err != nil {
					return "", err
				}
				if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
					return "", nil
				}
				return res.String(), nil
			})
		})
	}
	if h.HostListen != nil {
		// host_listen(addr, jsHandler) 启动 HTTP 服务器，收到请求后调用 JS handler。
		// JS handler 接收 requestJSON，返回 responseJSON。
		// 跨 goroutine 安全：用 sync.Mutex 保护 goja 调用。
		reg("host_listen", func(addr string, cb goja.Value) (string, error) {
			if cb == nil || goja.IsUndefined(cb) || goja.IsNull(cb) {
				return "", fmt.Errorf("host_listen: 回调不能为空")
			}
			fn, ok := goja.AssertFunction(cb)
			if !ok {
				return "", fmt.Errorf("host_listen: 第二个参数必须是函数")
			}
			var mu sync.Mutex
			return h.HostListen(addr, func(reqJSON string) string {
				mu.Lock()
				defer mu.Unlock()
				res, err := fn(goja.Undefined(), e.vm.ToValue(reqJSON))
				if err != nil {
					return fmt.Sprintf(`{"status":500,"body":"%s"}`, err.Error())
				}
				if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
					return `{"status":204,"body":""}`
				}
				return res.String()
			})
		})
	}

	// TCP 网络能力：tcp_listen/tcp_dial/tcp_send/tcp_onrecv/tcp_close/tcp_stop
	if h.NetBridge != nil {
		nb := h.NetBridge
		reg("tcp_listen", func(addr string, cb goja.Value) (string, error) {
			fn, ok := goja.AssertFunction(cb)
			if !ok {
				return "", fmt.Errorf("tcp_listen: 第二个参数必须是函数")
			}
			return nb.Listen(addr, func(connID, remoteAddr string) {
				_, _ = fn(goja.Undefined(), e.vm.ToValue(connID), e.vm.ToValue(remoteAddr))
			})
		})
		reg("tcp_dial", func(addr string) (string, error) { return nb.Dial(addr) })
		reg("tcp_send", func(connID, data string) error { return nb.Send(connID, data) })
		reg("tcp_onrecv", func(connID string, cb goja.Value) error {
			fn, ok := goja.AssertFunction(cb)
			if !ok {
				return fmt.Errorf("tcp_onrecv: 第二个参数必须是函数")
			}
			return nb.OnRecv(connID, func(data string) {
				_, _ = fn(goja.Undefined(), e.vm.ToValue(data))
			})
		})
		reg("tcp_close", func(connID string) error { return nb.Close(connID) })
		reg("tcp_stop", func(serverID string) error { return nb.Stop(serverID) })
	}

	// FTP 客户端：ftp_connect/list/upload/download/mkdir/rmdir/delete/rename/close
	if h.FTPBridge != nil {
		fb := h.FTPBridge
		reg("ftp_connect", func(host string, port int, user, pass string) (string, error) {
			return fb.Connect(host, port, user, pass)
		})
		reg("ftp_list", func(id, dir string) (string, error) { return fb.List(id, dir) })
		reg("ftp_upload", func(id, localPath, remotePath string) error { return fb.Upload(id, localPath, remotePath) })
		reg("ftp_download", func(id, remotePath, localPath string) error { return fb.Download(id, remotePath, localPath) })
		reg("ftp_mkdir", func(id, dir string) error { return fb.Mkdir(id, dir) })
		reg("ftp_rmdir", func(id, dir string) error { return fb.Rmdir(id, dir) })
		reg("ftp_delete", func(id, path string) error { return fb.Delete(id, path) })
		reg("ftp_rename", func(id, from, to string) error { return fb.Rename(id, from, to) })
		reg("ftp_close", func(id string) error { return fb.Close(id) })
	}

	// 浏览器驱动：browser_open/goto/eval/click/type/snapshot/html/screenshot/tabs/...
	if h.BrowserBridge != nil {
		bb := h.BrowserBridge
		reg("browser_open", func(optsJSON string) (string, error) { return bb.Open(optsJSON) })
		reg("browser_goto", func(id, url string, timeoutMs int) (string, error) { return bb.Goto(id, url, timeoutMs) })
		reg("browser_eval", func(id, expr string) (string, error) { return bb.Eval(id, expr) })
		reg("browser_click", func(id, selector string) (string, error) { return bb.Click(id, selector) })
		reg("browser_type", func(id, selector, text string, submit bool) (string, error) {
			return bb.Type(id, selector, text, submit)
		})
		reg("browser_snapshot", func(id, selector string) (string, error) { return bb.Snapshot(id, selector) })
		reg("browser_html", func(id, selector string) (string, error) { return bb.HTML(id, selector) })
		reg("browser_screenshot", func(id, path string, fullPage bool) (string, error) {
			return bb.Screenshot(id, path, fullPage)
		})
		reg("browser_tabs", func(id string) (string, error) { return bb.Tabs(id) })
		reg("browser_new_tab", func(id, url string) (string, error) { return bb.NewTab(id, url) })
		reg("browser_wait", func(id, selector string, timeoutMs int) (string, error) {
			return bb.Wait(id, selector, timeoutMs)
		})
		reg("browser_close", func(id string) error { return bb.Close(id) })
	}

	// WS 客户端桥（已实现，补接线注册）：ws_connect/send/onmessage/close
	if h.WSClient != nil {
		wc := h.WSClient
		reg("ws_connect", func(url, headersJSON string) (string, error) { return wc.Connect(url, headersJSON) })
		reg("ws_send", func(id, data string) error { return wc.Send(id, data) })
		reg("ws_onmessage", func(id string, cb goja.Value) error {
			fn, ok := goja.AssertFunction(cb)
			if !ok {
				return fmt.Errorf("ws_onmessage: 第二个参数必须是函数")
			}
			return wc.OnMessage(id, fn, e.vm)
		})
		reg("ws_close", func(id string) error { return wc.Close(id) })
	}

	return nil
}

// FSReadRangeFn 是 fs_read_range 宿主函数的默认实现（seek 语义，单次 4MB）。
// 返回 [content, totalSize, error]。插件读大文件时用循环分片。
func FSReadRangeFn(path string, offset, length int64) (string, int64, error) {
	const maxChunk = 4 << 20
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	size := fi.Size()
	if offset < 0 {
		offset = 0
	}
	if offset > size {
		offset = size
	}
	if length <= 0 || length > maxChunk {
		length = maxChunk
	}
	if offset+length > size {
		length = size - offset
	}
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return "", size, err
	}
	return string(buf[:n]), size, nil
}

// RunScript 执行一段 JS 源码，30s 超时防死循环。
func (e *Engine) RunScript(name, src string) (err error) {
	if e.closed {
		return fmt.Errorf("engine closed")
	}
	// panic 隔离
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in run script %s: %v", name, r)
		}
	}()
	// 30s 超时（goja 全局中断，脚本执行过久时抛出 *InterruptedError）
	timer := time.AfterFunc(e.runTimeout, func() { e.vm.Interrupt("script timed out") })
	defer timer.Stop()
	_, err = e.vm.RunScript(name, src)
	if err != nil {
		return fmt.Errorf("run script %s: %w", name, err)
	}
	return nil
}

// Call 调用 JS 中的函数，args 为参数，返回 Go 值。30s 超时 + panic 隔离。
func (e *Engine) Call(fn string, args ...any) (res any, err error) {
	if e.closed {
		return nil, fmt.Errorf("engine closed")
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in call %s: %v", fn, r)
		}
	}()
	timer := time.AfterFunc(e.callTimeout, func() { e.vm.Interrupt("call timed out") })
	defer timer.Stop()
	f, ok := goja.AssertFunction(e.vm.Get(fn))
	if !ok {
		return nil, fmt.Errorf("function %q not found", fn)
	}
	var params []goja.Value
	for _, a := range args {
		params = append(params, e.vm.ToValue(a))
	}
	rv, err := f(goja.Undefined(), params...)
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", fn, err)
	}
	res = rv.Export()
	return res, nil
}

// Has 检查 JS 中是否存在某函数。
func (e *Engine) Has(fn string) bool {
	if e.closed {
		return false
	}
	_, ok := goja.AssertFunction(e.vm.Get(fn))
	return ok
}

// GlobalNames 返回全局对象上的所有属性名（含函数）。
func (e *Engine) GlobalNames() ([]string, error) {
	if e.closed {
		return nil, fmt.Errorf("engine closed")
	}
	val, err := e.vm.RunString("Object.getOwnPropertyNames(globalThis)")
	if err != nil {
		return nil, err
	}
	exp, ok := val.Export().([]any)
	if !ok {
		return nil, fmt.Errorf("global names: unexpected type %T", val.Export())
	}
	out := make([]string, 0, len(exp))
	for _, v := range exp {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// Close 释放引擎。
func (e *Engine) Close() {
	e.closed = true
}

// CompileTS 用 esbuild 把 TS 源码编译为 ES2018 JS（goja 兼容目标）。
func CompileTS(name, src string) (string, error) {
	result := api.Transform(src, api.TransformOptions{
		Loader:           api.LoaderTS,
		Target:           api.ES2018,
		Format:           api.FormatCommonJS,
		Sourcefile:       name,
		MinifyWhitespace: false,
		LegalComments:    api.LegalCommentsNone,
		LogLevel:         api.LogLevelSilent,
	})
	if len(result.Errors) > 0 {
		msgs := make([]string, 0, len(result.Errors))
		for _, e := range result.Errors {
			msgs = append(msgs, e.Text)
		}
		return "", fmt.Errorf("esbuild transform %s: %v", name, msgs)
	}
	return string(result.Code), nil
}

// Timeout 包：给插件执行加超时（用 channel + timer 在外部实现，见 plugins.Loader）。
var _ = time.Second
