package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"mizar/internal/mcp"
)

// MCPCallFn 调用外部 MCP server 的工具：
// mcp_call(server, tool, argsJSON) -> 结果文本。
// server 为 MCP 配置中的服务器名（见 ~/.mizar/mcp.json 的 mcp_servers）。
// argsJSON 可为空字符串（无参数）。
type MCPCallFn func(server, tool, argsJSON string) (string, error)

// MCPServerConf 单个 MCP server 的配置。
// 二选一：
//   - Command/Args: stdio 传输（子进程），如 npx -y @modelcontextprotocol/server-sqlite
//   - URL: HTTP(streamable) 传输，如 http://127.0.0.1:9000/mcp
type MCPServerConf struct {
	Name    string   `json:"name"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	URL     string   `json:"url,omitempty"`
	// Headers HTTP 传输附加请求头（如 Authorization: Bearer ...）。
	Headers map[string]string `json:"headers,omitempty"`
	// Timeout 单次调用超时（秒），默认 30。
	Timeout int `json:"timeout,omitempty"`
	// Auth 鉴权方式，目前支持 "oauth"：自动发现 OAuth 配置、按需刷新 token。
	// 留空表示不鉴权或只用静态 Headers（二选一，Auth 优先）。
	Auth string `json:"auth,omitempty"`
	// OAuth 鉴权的可选参数（client_id 等），一般留空由自动注册/上次授权决定。
	OAuth *OAuthConf `json:"oauth,omitempty"`
}

// OAuthConf OAuth 鉴权的可选覆盖项。
// 绝大多数 MCP server 支持动态客户端注册，留空即可；只有在服务端不支持 DCR
// 或需要预分配凭据时才需要手工填 client_id。
type OAuthConf struct {
	ClientID     string   `json:"client_id,omitempty"`
	ClientSecret string   `json:"client_secret,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
}

// UseOAuth 判断该 server 是否走 OAuth 鉴权。
func (s MCPServerConf) UseOAuth() bool {
	return strings.EqualFold(strings.TrimSpace(s.Auth), "oauth")
}

// UnmarshalJSON 宽容解析单条 MCP 配置。手写配置时下面两种写法都很常见，
// 若按严格类型解析会抛出错误并连累整份配置文件：
//   - timeout 写成字符串（"30" / "30s" / "2m"）
//   - args 写成以空格分隔的字符串
func (s *MCPServerConf) UnmarshalJSON(data []byte) error {
	type alias struct {
		Name    string            `json:"name"`
		Command string            `json:"command"`
		Args    json.RawMessage   `json:"args"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Timeout json.RawMessage   `json:"timeout"`
		Auth    string            `json:"auth"`
		OAuth   *OAuthConf        `json:"oauth"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	s.Name, s.Command, s.URL, s.Headers = a.Name, a.Command, a.URL, a.Headers
	s.Auth, s.OAuth = a.Auth, a.OAuth
	s.Args, s.Timeout = nil, 0
	if len(a.Args) > 0 && string(a.Args) != "null" {
		var arr []string
		if err := json.Unmarshal(a.Args, &arr); err == nil {
			s.Args = arr
		} else {
			var str string
			if err := json.Unmarshal(a.Args, &str); err != nil {
				return fmt.Errorf("mcp server %q 的 args 需为字符串数组或空格分隔的字符串", a.Name)
			}
			s.Args = strings.Fields(str)
		}
	}
	if len(a.Timeout) > 0 && string(a.Timeout) != "null" {
		n, err := parseTimeoutSeconds(a.Timeout)
		if err != nil {
			return fmt.Errorf("mcp server %q: %w", a.Name, err)
		}
		s.Timeout = n
	}
	return nil
}

// parseTimeoutSeconds 解析 timeout：数字按秒；字符串支持 "30"、"30s"、"2m"、"1h"。
func parseTimeoutSeconds(raw json.RawMessage) (int, error) {
	var num float64
	if err := json.Unmarshal(raw, &num); err == nil {
		if num < 0 {
			return 0, fmt.Errorf("timeout 不能为负数: %v", num)
		}
		return int(num), nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return 0, fmt.Errorf("timeout 需为秒数或时长字符串（如 30 / \"30s\"）")
	}
	str = strings.TrimSpace(strings.ToLower(str))
	if str == "" {
		return 0, nil
	}
	mult := time.Second
	switch str[len(str)-1] {
	case 's':
		str = strings.TrimSpace(str[:len(str)-1])
	case 'm':
		str, mult = strings.TrimSpace(str[:len(str)-1]), time.Minute
	case 'h':
		str, mult = strings.TrimSpace(str[:len(str)-1]), time.Hour
	}
	f, err := strconv.ParseFloat(str, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("timeout 无法解析: %q", str)
	}
	return int(f * float64(mult) / float64(time.Second)), nil
}

// MCPRegistry 持有已初始化的 MCP server 连接（惰性创建）。
type MCPRegistry struct {
	mu        sync.Mutex
	conf      []MCPServerConf
	clients   map[string]*mcpClient
	timeout   time.Duration
	userAgent string
}

type mcpClient struct {
	client *mcp.Client
	tr     mcp.Transport
}

// stderrTail 取传输层的 stderr 尾部（stdio 才有；HTTP 返回空）。
func (c *mcpClient) stderrTail() string {
	if c == nil {
		return ""
	}
	if st, ok := c.tr.(*mcp.StdioTransport); ok {
		return st.StderrTail()
	}
	return ""
}

// withStderr 把 stdio server 的 stderr 尾部附加到错误里。
//
// 为什么需要：MCP server 报「需要授权 / 请访问某 URL」时，这些提示通常打在 stderr 上，
// 只回一个 "mcp rpc error" 会让模型完全瞎猜（于是出现「已知有 OAuth 却去开浏览器乱撞」）。
// 这里把最近 stderr 一并回填，模型就能直接把授权地址交给用户。
func withStderr(err error, c *mcpClient) error {
	if err == nil {
		return nil
	}
	tail := strings.TrimSpace(c.stderrTail())
	if tail == "" {
		return err
	}
	if len(tail) > 1200 {
		tail = "…" + tail[len(tail)-1200:]
	}
	return fmt.Errorf("%w\n  server stderr(尾部): %s", err, tail)
}

// NewMCPRegistry 用配置创建注册表。nil/空配置时 mcp_call 报"未配置"。
func NewMCPRegistry(conf []MCPServerConf) *MCPRegistry {
	return &MCPRegistry{conf: conf, clients: make(map[string]*mcpClient), timeout: 30 * time.Second}
}

// SetUserAgent 设置 HTTP 类 MCP server 的自定义 User-Agent（空=Go 默认）。
// 对之后新建/重建的连接生效；已建立的连接不主动断开。
func (r *MCPRegistry) SetUserAgent(ua string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.userAgent = strings.TrimSpace(ua)
	r.mu.Unlock()
}

// Close 关闭全部已建立的连接。
func (r *MCPRegistry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clients {
		c.tr.Close()
	}
	r.clients = nil
}

// Reload 用新配置替换 server 列表：关闭所有已建立的连接（杀掉 stdio 子进程），
// 下次 mcp_call 时按新配置重新握手。
//
// 这是「MCP server 热加载」的实现要点：Zig 编译出的二进制本身没法在进程内被替换，
// 但**杀掉旧子进程、按同一路径重新拉起**就能吃到新二进制——等价于热更新。
// 因此改完 Zig 源码后：zig build-exe 覆盖旧文件 → /mcp reload → 立即生效，无需重启 Mizar。
//
// 若某次 get() 正在建立连接（持锁），Reload 会等它完成；连接超时默认 30s，
// 最坏情况等到超时，不会死锁。
func (r *MCPRegistry) Reload(conf []MCPServerConf) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clients {
		c.tr.Close()
	}
	r.clients = make(map[string]*mcpClient)
	r.conf = conf
}

// Conf 返回当前生效的配置快照。
func (r *MCPRegistry) Conf() []MCPServerConf {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]MCPServerConf, len(r.conf))
	copy(out, r.conf)
	return out
}

// Stats 返回（配置数, 已建立连接数）。
// 连接是惰性的：只有真正被 mcp_call 用过（握手成功）的 server 才计入 connected，
// 状态栏据此展示「已连/配置」而不是「配了几个」。
func (r *MCPRegistry) Stats() (configured, connected int) {
	if r == nil {
		return 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conf), len(r.clients)
}

// Connected 判断某个 server 当前是否已建立连接（已握手）。
func (r *MCPRegistry) Connected(name string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.clients[name]
	return ok
}

// CallFn 返回可直接装配进 HostFuncs.MCPCall 的调用函数。
// 每次调用解析 argsJSON（对象）→ 按名查 server → 惰性初始化 → CallTool。
// Tools 连接（或复用已有连接）指定 server 并列出其可用工具。
// 供 agent 侧 mcp_tools 工具使用：调用前先看清工具名，避免瞎猜。
func (r *MCPRegistry) Tools(ctx context.Context, server string) ([]mcp.Tool, error) {
	if r == nil {
		return nil, fmt.Errorf("MCP 注册表未初始化")
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	c, err := r.get(server, ctx)
	if err != nil {
		return nil, err
	}
	return c.client.ListTools(ctx, c.tr)
}

func (r *MCPRegistry) CallFn() MCPCallFn {
	return func(server, tool, argsJSON string) (string, error) {
		if r == nil || len(r.conf) == 0 {
			return "", fmt.Errorf("mcp_call: 未配置任何 MCP server（~/.mizar/mcp.json 的 mcp_servers）")
		}
		var args map[string]any
		if strings.TrimSpace(argsJSON) != "" {
			if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
				return "", fmt.Errorf("mcp_call: argsJSON 非法: %w", err)
			}
		}
		if tool == "" {
			return "", fmt.Errorf("mcp_call: 工具名不能为空")
		}
		ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
		defer cancel()

		c, err := r.get(server, ctx)
		if err != nil {
			return "", err
		}
		res, err := c.client.CallTool(ctx, c.tr, tool, args)
		if err != nil {
			return "", withStderr(fmt.Errorf("mcp_call %s/%s: %w", server, tool, err), c)
		}
		if res.IsError {
			// server 返回 isError 时文本里常含「需要授权」提示；stderr 尾部同样可能有授权 URL。
			msg := fmt.Errorf("mcp_call %s/%s: server error: %s", server, tool, res.Text())
			if tail := strings.TrimSpace(c.stderrTail()); tail != "" {
				msg = fmt.Errorf("%w\n  server stderr(尾部): %s", msg, truncateTail(tail, 1200))
			}
			return "", msg
		}
		return res.Text(), nil
	}
}

// truncateTail 保留字符串尾部 n 字节（授权 URL 一般在最后几行）。
func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// get 惰性创建 server 连接（并发安全）。
func (r *MCPRegistry) get(name string, ctx context.Context) (*mcpClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.clients[name]; ok {
		return c, nil
	}
	var conf *MCPServerConf
	for i := range r.conf {
		if r.conf[i].Name == name {
			conf = &r.conf[i]
			break
		}
	}
	if conf == nil {
		return nil, fmt.Errorf("mcp_call: 未找到 server %q（可用: %s）", name, r.names())
	}
	client := mcp.NewClient(name, "mizar", "0.1.0")
	var tr mcp.Transport
	var err error
	if conf.URL != "" {
		tr = mcp.NewHTTPTransportWithHeaders(conf.URL, r.timeout, conf.Headers)
		if ht, ok := tr.(*mcp.HTTPTransport); ok {
			ht.SetUserAgent(r.userAgent)
			if conf.UseOAuth() {
				ts, oerr := mcp.NewOAuthTokenSource(conf.Name)
				if oerr != nil {
					tr.Close()
					if errors.Is(oerr, mcp.ErrOAuthNotAuthorized) {
						return nil, fmt.Errorf("mcp_call: server %q 配置了 auth=oauth，但尚未完成授权。\n"+
							"  请执行 /mcp auth %s（会在浏览器里完成授权一次，之后 token 自动续期）", conf.Name, conf.Name)
					}
					return nil, fmt.Errorf("mcp_call: server %q 读取 OAuth token 失败: %w", conf.Name, oerr)
				}
				ht.SetTokenSource(ts)
			}
		}
	} else if conf.Command != "" {
		cmdArgs := append([]string{}, conf.Args...)
		tr, err = mcp.NewStdioTransport(ctx, conf.Command, cmdArgs...)
		if err != nil {
			return nil, fmt.Errorf("mcp_call: 启动 %s: %w", name, err)
		}
	} else {
		return nil, fmt.Errorf("mcp_call: server %q 未配置 command 或 url", name)
	}
	if err := client.Initialize(ctx, tr); err != nil {
		tail := ""
		if st, ok := tr.(*mcp.StdioTransport); ok {
			tail = strings.TrimSpace(st.StderrTail())
		}
		tr.Close()
		if tail != "" {
			return nil, fmt.Errorf("mcp_call: 握手 %s: %w\n  server stderr(尾部): %s", name, err, truncateTail(tail, 1200))
		}
		return nil, fmt.Errorf("mcp_call: 握手 %s: %w", name, err)
	}
	c := &mcpClient{client: client, tr: tr}
	r.clients[name] = c
	return c, nil
}

func (r *MCPRegistry) names() string {
	var names []string
	for _, c := range r.conf {
		names = append(names, c.Name)
	}
	return strings.Join(names, ", ")
}
