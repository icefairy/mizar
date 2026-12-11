// Package mcp 实现 MCP (Model Context Protocol) 客户端，支持 stdio 和 HTTP (streamable) 传输。
// 协议参考: https://modelcontextprotocol.io/specification
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// 协议常量
const (
	JSONRPCVersion = "2.0"
	// ProtocolVersion 本实现支持的 MCP 协议版本（客户端/服务端共用）。
	ProtocolVersion = "2025-03-26"
	// 方法
	MethodInitialize               = "initialize"
	MethodToolsList                = "tools/list"
	MethodToolsCall                = "tools/call"
	MethodNotificationsInitialized = "notifications/initialized"
)

// MCPError 协议错误。
type MCPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *MCPError) Error() string { return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message) }

// AuthError MCP HTTP 传输收到 401/403 时的错误。
//
// 这类错误几乎总是「需要用户本人完成 OAuth 授权」，不是模型能靠试错解决的：
// 把授权相关的线索（WWW-Authenticate 里的 resource_metadata、Link 头、响应体）
// 原样带出来，调用方据此提示用户打开链接授权即可。
type AuthError struct {
	StatusCode int
	Challenge  string // WWW-Authenticate 头（通常含 resource_metadata="..."）
	Resource   string // Link 头（可能含 rel="...authorization..."）
	Body       string // 响应体片段
	// RefreshErr 已配置 OAuth 时自动刷新 token 的失败原因（空表示没尝试/刷新成功但仍 401）。
	RefreshErr string
}

func (e *AuthError) Error() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "mcp http %d: 需要授权（OAuth），这不是可以自动重试的错误", e.StatusCode)
	if e.Challenge != "" {
		fmt.Fprintf(&sb, "\n  WWW-Authenticate: %s", e.Challenge)
	}
	if e.Resource != "" {
		fmt.Fprintf(&sb, "\n  Link: %s", e.Resource)
	}
	if e.Body != "" {
		fmt.Fprintf(&sb, "\n  响应: %s", e.Body)
	}
	if e.RefreshErr != "" {
		fmt.Fprintf(&sb, "\n  自动刷新 token 失败: %s", e.RefreshErr)
	}
	sb.WriteString("\n  处理方式：把上面的授权地址交给用户，由用户在浏览器里完成授权（必要时用系统默认浏览器自动打开）；" +
		"不要用浏览器自动化去替用户登录，也不要反复重试。")
	return sb.String()
}

// AuthURL 从错误线索中尽力提取一个可交给用户的授权/元数据 URL。
// 返回空串表示没找到（此时应展示 Error() 全文让用户判断）。
func (e *AuthError) AuthURL() string {
	for _, s := range []string{e.Challenge, e.Resource} {
		if u := firstURL(s); u != "" {
			return u
		}
	}
	return ""
}

// firstURL 从一段文本里提取第一个 http(s) URL。
func firstURL(s string) string {
	for i := 0; i < len(s); i++ {
		if !strings.HasPrefix(s[i:], "http://") && !strings.HasPrefix(s[i:], "https://") {
			continue
		}
		j := i
		for j < len(s) && !strings.ContainsRune(" \t\r\n\"'<>),;", rune(s[j])) {
			j++
		}
		if u := strings.TrimRight(s[i:j], ".,;:"); u != "" {
			return u
		}
		i = j
	}
	return ""
}

// rpcRequest JSON-RPC 请求。
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcResponse JSON-RPC 响应。
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *MCPError       `json:"error,omitempty"`
}

// Tool MCP 工具描述。
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// ToolResult 工具调用结果。
type ToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError,omitempty"`
}

// Text 提取结果文本。
func (r *ToolResult) Text() string {
	var sb bytes.Buffer
	for _, c := range r.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return sb.String()
}

// Client MCP 客户端（传输无关）。
type Client struct {
	mu      sync.Mutex
	nextID  int64
	server  string
	name    string
	version string
}

// NewClient 创建客户端。
func NewClient(server, name, version string) *Client {
	if version == "" {
		version = "0.1.0"
	}
	return &Client{server: server, name: name, version: version}
}

// Transport 传输接口。
type Transport interface {
	// Call 发送请求并等待匹配 ID 的响应。
	Call(ctx context.Context, req rpcRequest) (json.RawMessage, error)
	// Close 关闭传输。
	Close() error
}

// Initialize 握手。
func (c *Client) Initialize(ctx context.Context, tr Transport) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"clientInfo": map[string]any{
			"name":    c.name,
			"version": c.version,
		},
	}
	_, err := tr.Call(ctx, rpcRequest{JSONRPC: JSONRPCVersion, ID: id, Method: MethodInitialize, Params: params})
	return err
}

// ListTools 列出工具。
func (c *Client) ListTools(ctx context.Context, tr Transport) ([]Tool, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	raw, err := tr.Call(ctx, rpcRequest{JSONRPC: JSONRPCVersion, ID: id, Method: MethodToolsList})
	if err != nil {
		return nil, err
	}
	var res struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode tools: %w", err)
	}
	return res.Tools, nil
}

// CallTool 调用工具。
func (c *Client) CallTool(ctx context.Context, tr Transport, name string, args map[string]any) (*ToolResult, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	raw, err := tr.Call(ctx, rpcRequest{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Method:  MethodToolsCall,
		Params:  map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		return nil, err
	}
	var res ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode result: %w", err)
	}
	return &res, nil
}

// ---------------------------------------------------------------------------
// stdio 传输
// ---------------------------------------------------------------------------

// StdioTransport 通过子进程 stdin/stdout 通信（JSON-RPC 按行）。
type StdioTransport struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner
	mu      sync.Mutex
	pending map[int64]chan json.RawMessage
	// stderrTail 保留子进程 stderr 的尾部若干字节。
	// 很多 MCP server 把「需要授权」提示与 OAuth 授权 URL 打到 stderr，
	// 早先直接 io.Discard 会让调用方完全看不到，模型只能靠盲试/浏览器自动化乱撞。
	stderrMu   sync.Mutex
	stderrTail []byte
	// closed 标记子进程 stdout 已结束（进程退出），用于让等待中的调用立即失败。
	closed bool
}

// stderrTailMax stderr 尾部保留上限（够放一条授权 URL + 若干行提示）。
const stderrTailMax = 8 << 10

// StderrTail 返回子进程 stderr 的尾部文本（最近 stderrTailMax 字节）。
func (t *StdioTransport) StderrTail() string {
	t.stderrMu.Lock()
	defer t.stderrMu.Unlock()
	return string(t.stderrTail)
}

// appendStderr 追加 stderr 数据到尾部环形缓冲。
func (t *StdioTransport) appendStderr(p []byte) {
	t.stderrMu.Lock()
	defer t.stderrMu.Unlock()
	t.stderrTail = append(t.stderrTail, p...)
	if n := len(t.stderrTail); n > stderrTailMax {
		t.stderrTail = append([]byte(nil), t.stderrTail[n-stderrTailMax:]...)
	}
}

// NewStdioTransport 启动 MCP 服务器子进程。
func NewStdioTransport(ctx context.Context, command string, args ...string) (*StdioTransport, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, _ := cmd.StderrPipe()
	tr := &StdioTransport{
		cmd:     cmd,
		stdin:   stdin,
		scanner: bufio.NewScanner(stdout),
		pending: make(map[int64]chan json.RawMessage),
	}
	go func() {
		defer func() { _ = recover() }()
		// 读 stderr 并保留尾部（不能只是丢弃：授权 URL 常打在这里）。
		buf := make([]byte, 4096)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				tr.appendStderr(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command, err)
	}
	go tr.readLoop()
	return tr, nil
}

func (t *StdioTransport) readLoop() {
	// 后台读循环里的 panic 没人能 recover —— 一个畸形 MCP 响应就能带走整个进程。
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "mcp readLoop panicked: %v\n", rec)
		}
	}()
	t.scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for t.scanner.Scan() {
		line := t.scanner.Bytes()
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue // 忽略非响应消息
		}
		t.mu.Lock()
		ch, ok := t.pending[resp.ID]
		if ok {
			delete(t.pending, resp.ID)
		}
		t.mu.Unlock()
		if !ok {
			continue
		}
		if resp.Error != nil {
			ch <- nil // 错误通过特殊标记传回（result 为 nil）
			close(ch)
			continue
		}
		ch <- resp.Result
		close(ch)
	}
	// stdout 关闭（子进程退出）：立刻唤醒所有等待中的调用，
	// 否则每个调用都要干等到 ctx 超时（30s）才报错——授权失败类 server 常直接退出。
	t.mu.Lock()
	t.closed = true
	for id, ch := range t.pending {
		delete(t.pending, id)
		ch <- nil
		close(ch)
	}
	t.mu.Unlock()
}

// Call 实现 Transport。
func (t *StdioTransport) Call(ctx context.Context, req rpcRequest) (json.RawMessage, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, fmt.Errorf("mcp server 已退出（%s）: %s", t.cmd.Path, truncate(strings.TrimSpace(t.StderrTail()), 500))
	}
	ch := make(chan json.RawMessage, 1)
	t.pending[req.ID] = ch
	t.mu.Unlock()
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	_, err = t.stdin.Write(append(b, '\n'))
	t.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		if res == nil {
			return nil, fmt.Errorf("mcp rpc error on %s", req.Method)
		}
		return res, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close 关闭子进程。
func (t *StdioTransport) Close() error {
	_ = t.stdin.Close()
	if t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	return t.cmd.Wait()
}

// ---------------------------------------------------------------------------
// HTTP (streamable) 传输
// ---------------------------------------------------------------------------

// TokenSource 动态 token 提供者（OAuth）。
//
// 让传输层自己负责「取 token / 过期刷新」，业务层（engine）只管装配，
// 不必在每个调用点判断 token 是否还有效。
type TokenSource interface {
	// Token 返回当前可用的 access token（实现可自行在过期前刷新）。
	Token(ctx context.Context) (string, error)
	// Refresh 强制刷新（传输层收到 401 后调用，给一次重试机会）。
	Refresh(ctx context.Context) error
}

// HTTPTransport 通过 HTTP POST JSON-RPC 通信。
type HTTPTransport struct {
	url       string
	headers   map[string]string
	client    *http.Client
	userAgent string
	// tokenSrc 非空时每次请求动态取 Bearer token，401 后自动刷新重试一次。
	tokenSrc TokenSource
}

// SetTokenSource 装配 OAuth token 源（须在首次 Call 前调用）。
func (t *HTTPTransport) SetTokenSource(ts TokenSource) { t.tokenSrc = ts }

// SetUserAgent 设置自定义 User-Agent（空串 = Go 默认）。
// 显式配置的 headers 若含 User-Agent，优先级更高。
func (t *HTTPTransport) SetUserAgent(ua string) {
	t.userAgent = strings.TrimSpace(ua)
}

// NewHTTPTransport 创建 HTTP 传输。
func NewHTTPTransport(url string, timeout time.Duration) *HTTPTransport {
	return NewHTTPTransportWithHeaders(url, timeout, nil)
}

// NewHTTPTransportWithHeaders 创建带附加请求头的 HTTP 传输
// （用于 Authorization 等鉴权头）。
func NewHTTPTransportWithHeaders(url string, timeout time.Duration, headers map[string]string) *HTTPTransport {
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	return &HTTPTransport{url: url, headers: headers, client: &http.Client{Timeout: timeout}}
}

// Call 实现 Transport。
//
// 配置了 TokenSource 时：请求前注入 Authorization，收到 401/403 再刷新一次 token
// 重试一遍（服务端可能只是 tokend 过期）。仍失败才返回 AuthError 交给人处理。
func (t *HTTPTransport) Call(ctx context.Context, req rpcRequest) (json.RawMessage, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	out, authErr, err := t.send(ctx, b)
	if err != nil {
		return nil, err
	}
	if authErr == nil {
		return out, nil
	}
	if t.tokenSrc != nil {
		if rerr := t.tokenSrc.Refresh(ctx); rerr != nil {
			authErr.RefreshErr = rerr.Error()
			return nil, authErr
		}
		out2, authErr2, err2 := t.send(ctx, b)
		if err2 != nil {
			return nil, err2
		}
		if authErr2 == nil {
			return out2, nil
		}
		return nil, authErr2
	}
	return nil, authErr
}

// send 发一次 JSON-RPC 请求。返回 (结果, 401/403 错误, 其它错误)。
func (t *HTTPTransport) send(ctx context.Context, body []byte) (json.RawMessage, *AuthError, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "POST", t.url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if t.userAgent != "" {
		httpReq.Header.Set("User-Agent", t.userAgent)
	}
	for k, v := range t.headers {
		httpReq.Header.Set(k, v)
	}
	if t.tokenSrc != nil {
		tok, terr := t.tokenSrc.Token(ctx)
		if terr != nil {
			return nil, nil, fmt.Errorf("取 OAuth token 失败: %w", terr)
		}
		if tok != "" {
			httpReq.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		// 401/403 往往是「需要 OAuth 授权」：把 WWW-Authenticate 与资源元数据地址带出来，
		// 让调用方能直接把授权 URL 交给用户，而不是盲试/开浏览器乱撞。
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &AuthError{
				StatusCode: resp.StatusCode,
				Challenge:  resp.Header.Get("WWW-Authenticate"),
				Resource:   resp.Header.Get("Link"),
				Body:       truncate(string(rb), 500),
			}, nil
		}
		return nil, nil, fmt.Errorf("mcp http %d: %s", resp.StatusCode, truncate(string(rb), 300))
	}
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, nil, err
	}
	// 支持 SSE 响应（event: message\ndata: {...}）
	if bytes.HasPrefix(bytes.TrimSpace(rb), []byte("event:")) || bytes.HasPrefix(bytes.TrimSpace(rb), []byte("data:")) {
		rb = extractSSEData(rb)
	}
	var out rpcResponse
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, nil, fmt.Errorf("decode response: %w (body: %s)", err, truncate(string(rb), 200))
	}
	if out.Error != nil {
		return nil, nil, out.Error
	}
	return out.Result, nil, nil
}

// Close 无资源需要释放。
func (t *HTTPTransport) Close() error { return nil }

// extractSSEData 从 SSE 文本中提取最后一个 data: 的 JSON。
func extractSSEData(b []byte) []byte {
	lines := bytes.Split(b, []byte("\n"))
	var last []byte
	for _, line := range lines {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			last = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		}
	}
	return last
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
