// Package config 提供 Mizar 初始化配置：首次运行向导 + 配置持久化 + 模型探测。
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mizar/internal/engine"
	"mizar/internal/userhooks"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

// DefaultContextWindow 未知模型时的回退窗口。
const DefaultContextWindow = 128000

// Config Mizar 运行配置。
type Config struct {
	BaseURL       string `json:"base_url"`                 // OpenAI 兼容端点，如 http://127.0.0.1:3002/v1
	APIKey        string `json:"api_key"`                  // Bearer token（可选）
	Model         string `json:"model"`                    // 模型名
	Thinking      bool   `json:"thinking,omitempty"`       // (deprecated) 旧版思考模式开关，由 ThinkingLevel 替代
	ThinkingLevel string `json:"thinking_level,omitempty"` // 思考等级：auto/off/low/medium/high（空=auto）
	// ThinkingStyle 思考参数下发方式（适配不同 OpenAI 兼容网关，空=effort）：
	//   effort（默认）— 只发标准 reasoning_effort，不发非标准 thinking 字段
	//                 （纯 OpenAI / 严格网关如 AMD token 平台，否则会 400）
	//   both        — 同时发 thinking 与 reasoning_effort（兼容旧行为）
	//   thinking    — 只发 thinking 字段
	//   none        — 两者都不发
	ThinkingStyle string `json:"thinking_style,omitempty"`
	ContextWindow int    `json:"context_window"`       // 上下文窗口（token）
	MaxOutput     int    `json:"max_output,omitempty"` // 模型单次输出上限（token，0=未知，用于摘要预算等）
	MaxSteps      int    `json:"max_steps,omitempty"`  // 最大循环步数（0=默认 60）
	// Retry 重试策略（nil = 使用默认值：maxRetries=2, baseDelayMs=1000）
	RetryMaxRetries   int    `json:"retry_max_retries,omitempty"`   // LLM 失败最大重试次数（0=不重试）
	RetryBaseDelayMs  int    `json:"retry_base_delay_ms,omitempty"` // LLM 重试初始退避毫秒（默认 1000）
	SkillEvolution    *bool  `json:"skill_evolution"`               // 技能自动沉淀（nil=默认开启）
	SkillStatsEnabled *bool  `json:"skill_stats_enabled"`           // 技能使用统计+周报（nil=默认开启）
	SkillStatsTopN    int    `json:"skill_stats_top_n"`             // 周报建议禁用数（0=默认10）
	SkillInjectMode   string `json:"skill_inject_mode"`             // 技能注入: index(默认,缓存友好)|full(全量正文)
	// SecurityRedact 敏感信息脱敏（默认开启）。关闭后会话落盘/导出/诊断日志
	// 不再掩码 API key、token、私钥等（不建议关闭）。
	SecurityRedact *bool `json:"security_redact,omitempty"`
	// ImageRead 图片读取（P-7，nil=默认关闭）：启用后 read 工具遇到图片文件
	// 会把图片作为视觉附件随下一条消息发送（需多模态网关支持）。
	ImageRead *bool `json:"image_read,omitempty"`
	// ToolInjectMode 工具注入模式（C-9）：full（默认，全量注入）|index（索引+按需 tool_search 加载）。
	ToolInjectMode string `json:"tool_inject_mode,omitempty"`
	// MemoryEnabled 结构化长期记忆自动注入（C-7，nil=默认开启）。
	// 关闭后 memory 工具仍可用，但 MEMORY.md 不再自动进系统提示。
	MemoryEnabled *bool  `json:"memory_enabled,omitempty"`
	UserColor     string `json:"user_color,omitempty"` // TUI 用户消息颜色（默认 white）
	AiColor       string `json:"ai_color,omitempty"`   // TUI AI 回复颜色（默认 green）
	// UserAgent 自定义 User-Agent（空=使用 Go 默认，用于网关/厂商侧识别客户端）
	UserAgent string `json:"user_agent,omitempty"`
	// CacheMissNotice 是否显示缓存命中率显著下跌提示（默认 false = 关闭）。
	CacheMissNotice *bool `json:"cache_miss_notice,omitempty"`
	// DiagLog 诊断日志开关（落盘到 ~/.mizar/logs/，默认 nil = 开启）。
	// 用于排查「任务莫名中止/卡死/退出」类无法复现的问题；设 0 可关闭。
	DiagLog *bool `json:"diag_log,omitempty"`
	// MCPServers (deprecated) 旧版 MCP 配置位置，仅作向后兼容读取。
	// 新配置请写 ~/.mizar/mcp.json（见 LoadMCPServers）；/mcp 写入时会迁移并清空本字段。
	MCPServers []engine.MCPServerConf `json:"mcp_servers,omitempty"`
	// Web Web UI 配置（-serve 模式下提供网页界面 + 登录鉴权）。
	Web *WebConfig `json:"web,omitempty"`
	// Providers 记住过的 LLM 供应商（可多条：家里直连 / 外部隧道代理 / 其它上游）。
	// BaseURL/APIKey/Model 始终是「当前生效」的值，本列表只是收藏夹 + 便捷切换。
	Providers []Provider `json:"providers,omitempty"`
	// ActiveProvider 当前生效的 provider 名字（空=未使用收藏机制）。
	ActiveProvider string `json:"active_provider,omitempty"`
	// Shell 命令执行器选择（/shell 命令写入；空=平台自动探测）。
	// 可填名字（powershell/pwsh/cmd/bash/sh）或可执行文件路径。
	Shell string `json:"shell,omitempty"`
	// Mouse 是否启用鼠标上报（TUI 滚轮/拖选/右键粘贴；nil=平台默认，现在各平台默认开）。
	// /mouse on|off 写入本字段，启动时恢复。
	Mouse *bool `json:"mouse,omitempty"`
	// PermissionMode 权限门禁模式（GAP-S2，/permission 命令写入）：
	// auto（默认，全放行）| default（只读放行，写类+bash 危险命令需确认）|
	// acceptEdits（写类放行，bash 危险命令需确认）| plan（只读放行，写类拒绝）。
	// 空 = auto，保持现行为。
	PermissionMode string `json:"permission_mode,omitempty"`
	// Hooks 用户级 hooks（C-6，internal/userhooks）：shell 命令响应工具事件，
	// pre_tool_use 可 deny/rewrite（exit 2 或 stdout JSON {"decision":...}）。
	Hooks *userhooks.Config `json:"hooks,omitempty"`
	// Warnings 本次加载中「个别字段解析失败」的记录（不落盘）。
	// 例如某字段类型写错：其余配置照常生效，这里记下被跳过的字段，
	// 由启动流程打印出来，避免「配置静默失效」。
	Warnings []string `json:"-"`
}

// Provider 一个已记住的 LLM 供应商配置。
type Provider struct {
	Name          string `json:"name"`                     // 引用名（/provider use <name>）
	BaseURL       string `json:"base_url"`                 // OpenAI 兼容端点
	APIKey        string `json:"api_key,omitempty"`        // Bearer token
	Model         string `json:"model,omitempty"`          // 该 provider 偏好模型（空=沿用当前）
	ContextWindow int    `json:"context_window,omitempty"` // 该 provider 的上下文窗口（0=不改）
}

// FindProvider 按名字查找 provider（不区分大小写）。
func (c *Config) FindProvider(name string) *Provider {
	if c == nil || name == "" {
		return nil
	}
	for i := range c.Providers {
		if strings.EqualFold(c.Providers[i].Name, name) {
			return &c.Providers[i]
		}
	}
	return nil
}

// UpsertProvider 新增或覆盖同名 provider（返回归一化后的名字）。
func (c *Config) UpsertProvider(p Provider) string {
	if c == nil {
		return ""
	}
	if p.Name == "" {
		p.Name = deriveProviderName(p.BaseURL)
	}
	for i := range c.Providers {
		if strings.EqualFold(c.Providers[i].Name, p.Name) {
			c.Providers[i] = p
			return c.Providers[i].Name
		}
	}
	c.Providers = append(c.Providers, p)
	return p.Name
}

// RemoveProvider 删除 provider，返回是否存在。
func (c *Config) RemoveProvider(name string) bool {
	if c == nil {
		return false
	}
	for i := range c.Providers {
		if strings.EqualFold(c.Providers[i].Name, name) {
			c.Providers = append(c.Providers[:i], c.Providers[i+1:]...)
			if strings.EqualFold(c.ActiveProvider, name) {
				c.ActiveProvider = ""
			}
			return true
		}
	}
	return false
}

// DeriveProviderName 从 baseURL 推导 provider 名（host 去掉常见前缀，失败用 custom）。
func DeriveProviderName(baseURL string) string { return deriveProviderName(baseURL) }

func deriveProviderName(baseURL string) string {
	s := strings.TrimSpace(baseURL)
	if s == "" {
		return "custom"
	}
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	// 去掉端口
	if i := strings.LastIndex(s, ":"); i > 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "custom"
	}
	return s
}

// WebConfig Web UI 配置。
type WebConfig struct {
	Enabled  bool   `json:"enabled"`            // 是否启用 Web UI（-serve 下默认启用）
	Username string `json:"username,omitempty"` // 登录用户名（空=admin）
	Password string `json:"password,omitempty"` // 登录密码（空=首次启动随机生成并写回配置）
	// FrontendDir 自定义前端目录（P0 前端外部化）。
	// 非空时优先服务该目录；目录缺 index.html 则回退 ~/.mizar/webui/，再回退内嵌 embed。
	FrontendDir string `json:"frontend_dir,omitempty"`
}

// SkillInjectIsIndex 技能注入是否索引模式（默认 index；full = 全量正文）。
func (c *Config) SkillInjectIsIndex() bool {
	return c.SkillInjectMode != "full"
}

// SkillStatsOn 统计周报默认开启（nil 或 true 均开启，显式 false 关闭）。
// SecurityRedactOn 是否启用敏感信息脱敏（默认开启）。
func (c *Config) SecurityRedactOn() bool {
	if c == nil || c.SecurityRedact == nil {
		return true
	}
	return *c.SecurityRedact
}

// ImageReadOn 是否启用图片读取（默认关闭，需多模态网关）。
func (c *Config) ImageReadOn() bool {
	if c == nil || c.ImageRead == nil {
		return false
	}
	return *c.ImageRead
}

// ToolInjectIsIndex 是否启用工具索引模式（默认 full）。
func (c *Config) ToolInjectIsIndex() bool {
	if c == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.ToolInjectMode), "index")
}

// MemoryOn 是否自动注入结构化长期记忆（默认开启）。
func (c *Config) MemoryOn() bool {
	if c == nil || c.MemoryEnabled == nil {
		return true
	}
	return *c.MemoryEnabled
}

func (c *Config) SkillStatsOn() bool {
	if c.SkillStatsEnabled == nil {
		return true
	}
	return *c.SkillStatsEnabled
}

// SkillStatsTop 返回建议禁用技能数（默认 10）。
func (c *Config) SkillStatsTop() int {
	if c.SkillStatsTopN <= 0 {
		return 10
	}
	return c.SkillStatsTopN
}

// SkillEvolutionEnabled 技能自动沉淀默认开启（nil 或 true 均开启，显式 false 关闭）。
func (c *Config) SkillEvolutionEnabled() bool {
	if c.SkillEvolution == nil {
		return true
	}
	return *c.SkillEvolution
}

// ThinkingStr 返回思考等级字符串（空串=auto）
func (c *Config) ThinkingStr() string {
	if c.ThinkingLevel == "" {
		return "auto"
	}
	return c.ThinkingLevel
}

// ThinkingOn 返回思考是否开启（兼容旧 bool 接口）
func (c *Config) ThinkingOn() bool {
	return c.ThinkingLevel == "low" || c.ThinkingLevel == "medium" || c.ThinkingLevel == "high"
}

// ConfigDir 返回配置目录（~/.mizar/），配置文件与全局 AGENTS.md 都放这里。
func ConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mizar"
	}
	return filepath.Join(home, ".mizar")
}

// DefaultPath 默认配置文件路径（~/.mizar/config.json）。
func DefaultPath() string {
	return filepath.Join(ConfigDir(), "config.json")
}

// Save 保存配置（自动建目录）。
func Save(path string, c *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// Load 读取配置；文件不存在返回空配置（不报错），损坏返回错误。
//
// 向后兼容 + 自动升级：旧版配置只有单个 BaseURL/APIKey/Model，新版引入
// providers 收藏夹。Load 时若发现「有 base_url 但没有 providers」，自动把当前
// 配置登记为一条 provider（名字由 host 推导）并设为 active，然后原地写回文件；
// 写回前先把原文件备份为 <path>.bak（仅当备份不存在时），保证旧版仍可回退使用。
// 新版读取旧文件完全兼容（缺字段按零值处理），旧版读取新版文件也只是忽略新增字段。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Config{}, nil
		}
		return nil, err
	}
	c, warns, err := decodeConfig(data)
	if err != nil {
		return nil, fmt.Errorf("解析配置 %s: %w", path, err)
	}
	c.Warnings = warns
	// 有字段解析失败时不自动写回：写回会把用户写错的那段直接抹掉。
	if len(warns) == 0 && c.upgradeLegacy() {
		// 备份一次原文件（不覆盖已有备份，避免把用户最早的格式丢掉）
		bak := path + ".bak"
		if _, err := os.Stat(bak); os.IsNotExist(err) {
			_ = os.WriteFile(bak, data, 0o600)
		}
		if err := Save(path, c); err != nil {
			// 升级写回失败不阻断使用：内存里的配置已经可用
			return c, nil
		}
	}
	return c, nil
}

// decodeConfig 逐字段解析配置：某个字段写错（类型不符）时只跳过该字段并记一条
// warning，其余字段照常生效 —— 不能因为 mcp_servers 之类写错就把 base_url/
// api_key/model 一起丢掉（那会让 LLM 渠道静默回退到默认值）。
func decodeConfig(data []byte) (*Config, []string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, nil, err
	}
	c := &Config{}
	var warns []string
	v := reflect.ValueOf(c).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		rawField, ok := raw[name]
		if !ok || len(rawField) == 0 || string(rawField) == "null" {
			continue
		}
		if err := json.Unmarshal(rawField, v.Field(i).Addr().Interface()); err != nil {
			warns = append(warns, fmt.Sprintf("%s: %v", name, err))
		}
	}
	return c, warns, nil
}

// LoadForWrite 读取配置用于「读-改-写」。
//
// 写回配置的调用方必须用它（而不是 Load 后忽略错误）：文件整体无法解析时返回
// 错误，避免拿一份空配置写回、把用户原有的 providers / mcp / hooks 等全部覆盖掉。
// 个别字段解析失败（Warnings 非空）同样拒绝写回——写回会丢掉那些字段的内容。
func LoadForWrite(path string) (*Config, error) {
	c, err := Load(path)
	if err != nil {
		return nil, err
	}
	if c == nil {
		c = &Config{}
	}
	if len(c.Warnings) > 0 {
		return nil, fmt.Errorf("配置文件 %s 有 %d 处无法解析（%s），为避免覆盖已中止写入；请先修好再试",
			path, len(c.Warnings), strings.Join(c.Warnings, "; "))
	}
	return c, nil
}

// upgradeLegacy 把「单供应商」旧配置迁移到 providers 收藏夹。
// 返回是否发生了迁移（true = 需要写回文件）。
//
// 规则：
//   - 有 providers → 不动（已升级过；active 为空时按 base_url 匹配补上）
//   - 无 providers 且有 base_url → 用 base_url 推导名字，登记为第一条 provider
//   - 无 providers 且无 base_url → 不动（尚未配置，等 wizard/用户填）
func (c *Config) upgradeLegacy() bool {
	if c == nil {
		return false
	}
	if len(c.Providers) > 0 {
		// 已有收藏夹：尽量把 active 补齐（老文件可能只有 providers 没有 active）
		if c.ActiveProvider == "" {
			for _, p := range c.Providers {
				if strings.EqualFold(p.BaseURL, c.BaseURL) {
					c.ActiveProvider = p.Name
					return true
				}
			}
			if c.BaseURL != "" {
				c.ActiveProvider = c.Providers[0].Name
				return true
			}
		}
		return false
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		return false
	}
	name := deriveProviderName(c.BaseURL)
	c.Providers = []Provider{{
		Name:          name,
		BaseURL:       c.BaseURL,
		APIKey:        c.APIKey,
		Model:         c.Model,
		ContextWindow: c.ContextWindow,
	}}
	c.ActiveProvider = name
	return true
}

// ============================================================================
// 模型探测（wizard 用）
// ============================================================================

// applyUserAgent 写入自定义 User-Agent（空串保持 Go 默认，不覆盖）。
func applyUserAgent(req *http.Request, userAgent string) {
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
}

// ListModels 从 /v1/models 拉取模型列表。
// userAgent 为空时使用 Go 默认 UA；非空时与 LLM 请求保持一致，便于网关侧识别客户端。
func ListModels(baseURL, apiKey, userAgent string) ([]string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	// 模型清单 URL：优先 OpenAI 规范路径 /v1/models。
	// 用户习惯把 baseURL 配成 http://host/v1（含 /v1）或 http://host（不带）。
	b := strings.TrimSuffix(baseURL, "/")
	candidates := []string{b + "/models"}
	if !strings.HasSuffix(b, "/v1") {
		candidates = append([]string{b + "/v1/models"}, candidates...) // /v1/models 优先
	}
	var lastErr error
	for _, u := range candidates {
		models, err := fetchModels(client, u, apiKey, userAgent)
		if err == nil {
			return models, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// fetchModels 请求单个模型清单 URL。
func fetchModels(client *http.Client, url, apiKey, userAgent string) ([]string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	applyUserAgent(req, userAgent)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接供应商失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, fmt.Errorf("供应商返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析模型列表失败: %w", err)
	}
	models := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, nil
}

// knownWindows 常见模型上下文窗口（token），未知模型回退 DefaultContextWindow。
var knownWindows = map[string]int{
	"deepseek-v4-flash": 1000000,
	"deepseek-v3":       128000,
	"deepseek-r1":       128000,
	"qwen3-35b":         131072,
	"qwen3-235b-a22b":   262144,
	"glm-4":             131072,
	"glm-z1-9b":         131072,
	"gpt-4o":            128000,
	"gpt-4o-mini":       128000,
	"claude-3-5-sonnet": 200000,
	"llama-3.1-70b":     131072,
}

// ProbeContextWindow 自动探测上下文窗口：
// 1. 优先读 /v1/models 元数据（部分网关返回 context_window / max_context）
// 2. 查预置表
// 3. 回退默认
func ProbeContextWindow(baseURL, model, userAgent string) int {
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest("GET", strings.TrimSuffix(baseURL, "/")+"/models", nil)
	if err == nil {
		applyUserAgent(req, userAgent)
		if resp, err := client.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == 200 {
				var out struct {
					Data []struct {
						ID            string `json:"id"`
						ContextWindow *int   `json:"context_window"`
						MaxContext    *int   `json:"max_context"`
						ContextLength *int   `json:"context_length"`
					} `json:"data"`
				}
				if json.NewDecoder(resp.Body).Decode(&out) == nil {
					for _, m := range out.Data {
						if m.ID == model {
							for _, p := range []*int{m.ContextWindow, m.MaxContext, m.ContextLength} {
								if p != nil && *p > 0 {
									return *p
								}
							}
						}
					}
				}
			}
		}
	}
	if w, ok := knownWindows[model]; ok {
		return w
	}
	return DefaultContextWindow
}

// ProbeThinking 探测模型是否支持思考模式：
// 发一个带 thinking 参数的极小请求，200 = 支持，400/404 = 不支持。
func ProbeThinking(baseURL, apiKey, model, userAgent string) (bool, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	body, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
		"max_tokens": 1,
		"thinking":   map[string]string{"type": "enabled"},
	})
	req, err := http.NewRequest("POST", strings.TrimSuffix(baseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	applyUserAgent(req, userAgent)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("探测失败: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == 200 {
		return true, nil
	}
	return false, nil
}
