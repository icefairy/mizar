package agent

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// 斜杠命令注册表（CommandRegistry）
//
// 支持在 Agent 中注册 "/xxx" 形式的交互命令：
//   - 内置命令（wizard：/provider /model /think /context /save 等）
//   - 插件命令（插件导出 command_<name> 函数，plugins.Manager 收集）
//   - 用户程序（Server 模式、嵌入场景）调用 RegisterCommand 动态注册
//
// 同一命令名可被覆盖（后注册者胜出），适合插件热重载。
// ============================================================================

// Command 一个斜杠命令。
type Command struct {
	Name        string // 如 provider（调用为 /provider）
	Description string // 帮助文本
	PluginFile  string // 来源插件文件（空=内置命令）
	Run         func(args string) (string, error)
	// Timeout 该命令的执行超时；0=沿用 DispatchAsync 调用方的默认值。
	// 走 LLM/网络的慢命令（如 compact）应设大值。
	Timeout time.Duration
	// Ack 命令开始执行前立即回给用户的提示（空=不提示）。
	// 只给「要等一会儿才有输出」的命令设（如 /compact、/handoff、网络检查）；
	// 立刻弹出选择器或秒回的命令不要设，否则只是噪音。
	Ack string
}

// CommandRegistry 斜杠命令注册表（线程安全）。
type CommandRegistry struct {
	mu       sync.RWMutex
	commands map[string]Command

	// kickoff 命令请求的「自动开跑」消息（见 RequestKickoff），
	// 供各入口（TUI / 经典 REPL / WebUI）在命令执行完后立刻发起一轮对话。
	kickoffMu sync.Mutex
	kickoff   string
}

// NewCommandRegistry 创建命令注册表。
func NewCommandRegistry() *CommandRegistry {
	return &CommandRegistry{commands: make(map[string]Command)}
}

// Register 注册命令（覆盖同名）。
func (r *CommandRegistry) Register(c Command) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands[c.Name] = c
}

// RegisterFromPlugins 把插件管理器收集的 command_* 全部注册进来。
func (r *CommandRegistry) RegisterFromPlugins(getCommands func() []Command) {
	for _, c := range getCommands() {
		r.Register(c)
	}
}

// Unregister 移除命令（插件热重载/卸载用）。
func (r *CommandRegistry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.commands, name)
}

// SyncFromPlugins 全量同步插件命令：先移除所有插件来源命令，再注册最新一批。
func (r *CommandRegistry) SyncFromPlugins(cmds []Command) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, c := range r.commands {
		if c.PluginFile != "" {
			delete(r.commands, name)
		}
	}
	for _, c := range cmds {
		if c.Name != "" {
			r.commands[c.Name] = c
		}
	}
}

// Get 取命令。
func (r *CommandRegistry) Get(name string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.commands[name]
	return c, ok
}

// List 列出所有命令（按名排序）。
func (r *CommandRegistry) List() []Command {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Command, 0, len(r.commands))
	for _, c := range r.commands {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Help 生成 /help 文本（兜底实现；若注册了 help 命令则优先用注册命令）。
// 注册了 help 命令时列表已含 /help 项，因此不再追加硬编码行，避免重复。
func (r *CommandRegistry) Help() string {
	var sb strings.Builder
	sb.WriteString("可用命令：\n")
	for _, c := range r.List() {
		fmt.Fprintf(&sb, "  /%-10s %s\n", c.Name, c.Description)
	}
	if _, ok := r.Get("help"); !ok {
		sb.WriteString("  /help      显示本帮助")
	}
	return sb.String()
}

// parseCommandLine 判断一行输入是不是内部命令，并拆出命令名与参数。
//
// 以 "/" 开头**不等于**命令：用户经常直接贴绝对路径，例如
// "/data/xxx/xxx 这个项目看看有没有远端 git 更新"。命令名只取首段，
// 因此首段含路径分隔符（"data/xxx/xxx"）、或本身就是磁盘上存在的路径时，
// 按普通消息处理，交给 Agent 而不是报「未知命令」。
func (r *CommandRegistry) parseCommandLine(line string) (name, args string, isCmd bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", "", false
	}
	name = strings.TrimPrefix(fields[0], "/")
	if len(fields) > 1 {
		args = strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
	}
	if name == "help" {
		return name, args, true
	}
	if _, ok := r.Get(name); ok {
		return name, args, true
	}
	// 未注册：先排除「看起来像路径」的输入。
	if strings.ContainsAny(name, "/\\") {
		return name, args, false
	}
	if st, err := os.Stat(fields[0]); err == nil && st != nil {
		return name, args, false
	}
	// 剩下的当命令处理：多半是拼写错误，给出「未知命令」比静默发给模型更有用。
	return name, args, true
}

// LooksLikeCommand 报告一行输入是否会被当作内部命令。
// 供 TUI 等入口在走命令分支前区分「/data/xxx 看看…」这类普通消息。
func (r *CommandRegistry) LooksLikeCommand(line string) bool {
	_, _, ok := r.parseCommandLine(line)
	return ok
}

// Ack 返回命令的即时提示文本（未命中命令或命令未设置 Ack 时为空）。
// 调用方应在真正执行前先展示它，避免慢命令让用户以为没反应。
func (r *CommandRegistry) Ack(line string) string {
	name, _, ok := r.parseCommandLine(line)
	if !ok {
		return ""
	}
	if c, ok := r.Get(name); ok {
		return c.Ack
	}
	return ""
}

// RequestKickoff 请求命令执行完后自动发起一轮对话（text 作为用户消息）。
//
// 用于「进入某模式后本应立即开始」的命令（/grill、/plan）：只切换状态的话，
// 用户还得再打一句「开始」模型才动，白白多一步。各入口在 Dispatch 之后调用
// TakeKickoff 取走并送进 Agent 循环（命令闭包不持有 UI，无法自己发起轮次）。
func (r *CommandRegistry) RequestKickoff(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	r.kickoffMu.Lock()
	r.kickoff = text
	r.kickoffMu.Unlock()
}

// TakeKickoff 取出并清空待发起的自动开跑消息（空字符串=没有）。
func (r *CommandRegistry) TakeKickoff() string {
	r.kickoffMu.Lock()
	defer r.kickoffMu.Unlock()
	s := r.kickoff
	r.kickoff = ""
	return s
}

// Dispatch 解析并执行 "/name args" 行。非命令行返回 (false, "", nil)。
// 注意：Run 回调必须快速返回，不可阻塞主事件循环（网络请求请放 goroutine）。
func (r *CommandRegistry) Dispatch(line string) (handled bool, out string, err error) {
	name, args, isCmd := r.parseCommandLine(line)
	if !isCmd {
		return false, "", nil
	}
	if name == "help" {
		// 优先执行注册的 help 命令（描述更完整）；未注册时回退兜底文本。
		if c, ok := r.Get("help"); ok && c.Run != nil {
			out, err = c.Run(args)
			return true, out, err
		}
		return true, r.Help(), nil
	}
	c, ok := r.Get(name)
	if !ok {
		return true, "", fmt.Errorf("未知命令 /%s（输入 /help 查看可用命令）", name)
	}
	out, err = c.Run(args)
	return true, out, err
}

// cmdAsyncResult 异步命令执行的结果。
type cmdAsyncResult struct {
	Handled bool
	Out     string
	Err     error
}

// DispatchAsync 异步执行命令：立即返回，结果通过 done channel 传出。
// 用于网络 IO 型命令（如 /model、/reload），避免阻塞 TUI 主线程。
// timeout=0 表示无超时限制。
func (r *CommandRegistry) DispatchAsync(line string, timeout time.Duration) <-chan cmdAsyncResult {
	ch := make(chan cmdAsyncResult, 1)
	go func() {
		result := cmdAsyncResult{}
		defer func() {
			ch <- result
		}()
		name, args, isCmd := r.parseCommandLine(line)
		if !isCmd {
			result.Handled = false
			return
		}
		if name == "help" {
			if c, ok := r.Get("help"); ok && c.Run != nil {
				out, err := c.Run(args)
				result.Handled = true
				result.Out, result.Err = out, err
				return
			}
			result.Handled = true
			result.Out = r.Help()
			return
		}
		c, ok := r.Get(name)
		if !ok {
			result.Handled = true
			result.Err = fmt.Errorf("未知命令 /%s（输入 /help 查看可用命令）", name)
			return
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := c.Run(args)
			result.Handled = true
			result.Out, result.Err = out, err
		}()
		// 命令自带超时优先（慢命令如 compact 标大值）
		if c.Timeout > 0 {
			timeout = c.Timeout
		}
		if timeout > 0 {
			select {
			case <-time.After(timeout):
				result.Handled = true
				result.Err = fmt.Errorf("命令 /%s 执行超时（%s）", name, timeout)
			case <-resultChTimeout(nil, &wg):
				// 等待完成
			}
		} else {
			wg.Wait()
		}
	}()
	return ch
}

// resultChTimeout 辅助：等待 wg 完成或超时。
func resultChTimeout(done chan struct{}, wg *sync.WaitGroup) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		wg.Wait()
		close(ch)
	}()
	return ch
}
