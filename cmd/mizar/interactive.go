package main

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/glamour"
	"github.com/peterh/liner"

	"mizar/internal/agent"
	"mizar/internal/builtins"
	"mizar/internal/session"
)

// banner 启动标语。若设置了 startupHint（首次运行未配置供应商），追加热示。
func banner() string {
	b := fmt.Sprintf(`
  ███╗   ███╗██╗███████╗ █████╗ ██████╗
  ████╗ ████║██║╚══███╔╝██╔══██╗██╔══██╗
  ██╔████╔██║██║  ███╔╝ ███████║██████╔╝
  ██║╚██╔╝██║██║ ███╔╝  ██╔══██║██╔══██╗
  ██║ ╚═╝ ██║██║███████╗██║  ██║██║  ██║
  ╚═╝     ╚═╝╚═╝╚══════╝╚═╝  ╚═╝
              %s — 开阳 · 自举式 AI Agent

  ◆ 自举循环：goja 沙箱 → 工具调用 → 反思 → 决策
  ◆ 离线部署：单文件二进制，数据不出内网
  ◆ 插件系统：TS/JS 双写，热重载，LSP 诊断/补全
  ◆ 全链路审计：操作留痕，技能用量透明
  ◆ 内置 TUI：Tab 补全 / Ctrl+T 思考 / 实时 token 统计
  ◆ 会话压缩：自动超窗压缩，摘要保留上下文
  ◆ 模型兼容：OpenAI 兼容端点，思考等级 auto/off/low/medium/high
  ◆ TUI 模式：Enter 发送 / Alt+Enter 换行 / Esc 取消(Windows 下需连按两次) / Ctrl+T 思考等级
  ◆ 强制重绘：Ctrl+L（屏幕出现残留文字时一键清干净；也可输入 /redraw）
  ◆ 复制粘贴：鼠标直接拖选即复制 ｜ Alt+C 拷贝模式(↑↓ 选区→y 复制) ｜ Alt+L 复制最近回复 ｜ 输入框 Ctrl+Q 复制
  ◆ 本地命令：!开头直接执行（交给平台默认 shell：Unix=bash，Windows=PowerShell/cmd），命令与输出纳入对话历史
  ◆ 命令行模式：Enter 发送 ｜ 多行粘贴自动合并 ｜ /send 手动提交
%s`, version, scrollHint())
	if startupHint != "" {
		b += startupHint + "\n"
	}
	return b
}

// scrollHint 生成「怎么看已经滚上去的内容」提示行。
// 鼠标是否可用取决于运行期开关（/mouse、MIZAR_MOUSE、config.mouse，见 platform_input.go），
// 提示行必须跟着变，否则关掉鼠标的用户会以为滚轮只是刚好坏了。
func scrollHint() string {
	scroll := "  ◆ 翻页：PgUp/PgDn ｜ vim 风格 Ctrl+U/Ctrl+D、Alt+K/Alt+J 上/下 10 行，Alt+G/Alt+Shift+G 到顶/底\n"
	if MouseEnabled() {
		return scroll + "  ◆ 鼠标：直接拖选即复制（双击选整行，Esc 取消选区）｜ Shift+拖拽交给终端选择 ｜ 滚轮滚动\n"
	}
	return scroll + "  ◆ 鼠标：已关闭鼠标上报（/mouse on 开启）；复制改用终端原生拖选 + Ctrl+Shift+C/V，或 Alt+C 拷贝模式\n"
}

// interactive 运行交互式对话（readline 支持：退格删除 / 历史上下键 / Tab 补全）。
// 退出时会打印会话 ID，告知用户如何续接。
// 多行粘贴：快速连续输入（<300ms）自动合并为多行文本；输入 /send 手动提交当前 buffer。
func interactive(a *agent.Agent, st *session.Store, sessionID *string) {
	rl := liner.NewLiner()
	defer rl.Close()
	rl.SetCtrlCAborts(true)

	// ask_user_question / 计划审批：模型提问时渲染文本选项，用户直接回编号（无需 TUI）
	askUser := func(questionsJSON string) (string, error) {
		return askUserText(questionsJSON, os.Stdout, func(prompt string) (string, error) {
			return rl.Prompt(prompt)
		})
	}
	builtins.SetAskUser(askUser)
	// 权限门禁确认（GAP-S2）：与 ask_user_question 同一 readline 通路
	if a.Permission != nil {
		a.Permission.SetAskUser(askUser)
	}
	agent.SetPlanAskUser(askUser)

	// 退出提示
	if *sessionID != "" {
		short := *sessionID
		if len(short) > 8 {
			short = short[:8]
		}
		fmt.Printf("\n会话 %s: 用 mizar -session %s 续接（或 mizar -c 续接最后一次退出的会话）\n", short, *sessionID)
	}

	// 渲染已加载的历史消息
	for _, msg := range a.Initial {
		switch msg.Kind {
		case agent.KindToolCall:
			fmt.Printf("\033[36m🔧 %s(%s)\033[0m\n\n", msg.ToolName, truncateArgs(msg.ToolArgs))
			continue
		case agent.KindToolResult:
			result := strings.TrimSpace(strings.TrimPrefix(msg.Content, "工具结果: "))
			if len(result) > 300 {
				result = result[:297] + "..."
			}
			fmt.Printf("\033[36m🔧 → %s\033[0m\n\n", result)
			continue
		}
		if msg.Role == agent.RoleUser {
			fmt.Printf("\033[37m▶ %s\033[0m\n\n", msg.Content)
		} else {
			fmt.Printf("\033[32m▲ \033[0m%s\n\n", msg.Content)
		}
	}

	// 预取命令和工具列表（补全用）
	cmds := a.Commands.List()
	cmdNames := make([]string, 0, len(cmds))
	for _, c := range cmds {
		cmdNames = append(cmdNames, "/"+c.Name)
	}

	// 工具列表（从插件管理器取）
	tools := a.Plugins.Tools()
	toolNames := make([]string, 0, len(tools))
	for _, t := range tools {
		toolNames = append(toolNames, t.Name)
	}

	// 补全器：支持 @cmd: / @tool: / @file: / @路径 四种模式
	// 仅在 @ 处于 token 边界时触发（否则粘贴 p@ssw0rd 这类文本也会弹候选）
	rl.SetCompleter(func(line string) (res []string) {
		if idx := lastAtMentionIndex(line); idx >= 0 {
			after := atAfterToken(line, idx)
			res = completeAtRaw(after, cmdNames, toolNames)
			return
		}
		for _, n := range cmdNames {
			if strings.HasPrefix(n, line) {
				res = append(res, n)
			}
		}
		return
	})

	// 初始化 glamour 渲染器
	renderer, _ := glamour.NewTermRenderer(
		glamour.WithAutoStyle(),
	)

	fmt.Print(banner())

	// 多行 buffer：快速连续输入时累积多行文本
	var mlBuf strings.Builder
	var lastPromptTime time.Time

	for {
		line, err := rl.Prompt(">")
		if err != nil {
			fmt.Println()
			// 退出时显示续接提示
			if *sessionID != "" {
				short := *sessionID
				if len(short) > 8 {
					short = short[:8]
				}
				fmt.Printf("会话 %s: 用 mizar -session %s 续接（或 mizar -c）\n", short, *sessionID)
			}
			return // EOF / Ctrl-C
		}
		now := time.Now()
		trimmed := strings.TrimSpace(line)

		// 多行合并：300ms 内的连续非空输入合并为多行
		if mlBuf.Len() > 0 && now.Sub(lastPromptTime) < 300*time.Millisecond && trimmed != "" && trimmed != "/send" {
			mlBuf.WriteString("\n")
			mlBuf.WriteString(trimmed)
			lastPromptTime = now
			continue
		}

		// 提交多行 buffer
		if mlBuf.Len() > 0 {
			trimmed = mlBuf.String()
			mlBuf.Reset()
		}
		lastPromptTime = now

		if trimmed == "" {
			continue
		}
		if trimmed == "/send" {
			continue // /send 只是多行模式的终止符
		}
		rl.AppendHistory(trimmed)

		// "!" 前缀：作为本地命令经平台默认 shell 直接执行（不经模型）。
		// 命令与输出都纳入对话历史（user 消息 + assistant 回显），让模型在后续轮次
		// 看到这次操作的上下文，可以基于结果继续推理或解释。
		if strings.HasPrefix(trimmed, "!") {
			cmd := strings.TrimSpace(strings.TrimPrefix(trimmed, "!"))
			fmt.Printf("$ %s\n", cmd)
			if cmd == "" {
				fmt.Println("(! 前面为空，用法: !ls -la)")
				continue
			}
			out, err := runUserBash(cmd)
			out = strings.TrimRight(out, "\n")
			if out != "" {
				fmt.Println(out)
			}
			if err != nil {
				fmt.Printf("(! 退出非零: %v)\n", err)
			}
			// 落盘 + 内存历史：user=bash 命令，assistant=命令输出（带非零退出标记）
			st.Append(*sessionID, agent.Message{Role: agent.RoleUser, Content: "!" + cmd})
			st.Append(*sessionID, agent.Message{Role: agent.RoleAssistant, Content: buildBashEchoContent(cmd, out, err)})
			a.Initial = append(a.Initial, agent.Message{Role: agent.RoleUser, Content: "!" + cmd})
			a.Initial = append(a.Initial, agent.Message{Role: agent.RoleAssistant, Content: buildBashEchoContent(cmd, out, err)})
			continue
		}

		// /quit 与 /exit 在命令分发之前拦截（注册表 quit 不再 os.Exit，
		// 由本层打印续接提示后正常返回，不依赖退出后的 stdout/stderr 时序）
		if trimmed == "/quit" || trimmed == "/exit" {
			if *sessionID != "" {
				short := *sessionID
				if len(short) > 8 {
					short = short[:8]
				}
				fmt.Printf("会话 %s: 用 mizar -session %s 续接（或 mizar -c）\n", short, *sessionID)
			}
			return
		}

		// 斜杠命令分发。慢命令先给一句即时反馈，避免用户以为没反应。
		if ack := a.Commands.Ack(trimmed); ack != "" {
			fmt.Println(ack)
		}
		if handled, out, err := a.Commands.Dispatch(trimmed); handled {
			if err != nil {
				fmt.Printf("命令错误: %v\n", err)
			}
			if out != "" {
				fmt.Println(out)
			}
			// /grill、/plan 这类命令要求自动开跑（见 RequestKickoff）：把 kickoff
			// 当作本轮用户输入继续往下走，用户不必再补一句「开始」。
			kick := a.Commands.TakeKickoff()
			if kick == "" {
				continue
			}
			fmt.Printf("> %s\n", kick)
			trimmed = kick
		}

		// 处理 @file: / @cmd: / @tool: 引用
		input := resolveAtRef(trimmed, cmdNames, toolNames)

		// 工具交换收集：任务结束时持久化到会话文件，并追加进 a.Initial
		// （供后续轮次继承上下文 + /compact 读取历史）
		var exchanges []agent.Message
		a.OnToolExchange = func(tool, args, callID, reply, reason, out string, err error) {
			exchanges = append(exchanges, agent.ToolExchangeMessagesWith(callID, reply, tool, args, reason, out, err)...)
		}
		// 压缩记录落盘：否则退出续接时 Load 读回压缩前的全量历史，
		// 上下文又超窗、每轮重复摘要（压缩成果只活在内存里）。
		if *sessionID != "" {
			a.OnCompact = func(summary string, dropped, tokensBefore int) {
				if err := st.AppendCompaction(*sessionID, summary, dropped, tokensBefore); err != nil {
					fmt.Printf("压缩记录落盘失败: %v\n", err)
					return
				}
				fmt.Printf("✂ 上下文已压缩：摘要掉 %d 条历史消息（压缩前约 %d tokens）\n", dropped, tokensBefore)
			}
		}

		// LLM 调用（流式）
		var extr agent.StreamTextExtractor
		var streamed atomic.Bool
		spinnerStop := make(chan struct{})
		go classicSpinner(spinnerStop, &streamed)
		a.OnLLMStream = func(step int, d agent.StreamDelta) {
			if d.Content == "" {
				return
			}
			inc := extr.Feed(d.Content)
			if inc == "" {
				return
			}
			if !streamed.Swap(true) {
				fmt.Print("\r\x1b[K")
			}
			fmt.Print(inc)
		}
		reply, err := a.Run(input)
		a.OnLLMStream = nil
		a.OnToolExchange = nil
		close(spinnerStop)
		if err != nil {
			fmt.Printf("\r\x1b[K错误: %v\n", err)
			continue
		}
		if !streamed.Load() {
			fmt.Print("\r\x1b[K")
			rendered, renderErr := renderer.Render(reply)
			if renderErr != nil {
				fmt.Println(reply)
			} else {
				fmt.Print(rendered)
				if !strings.HasSuffix(rendered, "\n") {
					fmt.Println()
				}
			}
		} else {
			fmt.Println()
		}

		// 持久化基准必须是 input（@ 引用展开后的文本）而不是 trimmed：
		// 发出去的是 input，历史里存 trimmed 会让「含 @ 引用的那一轮」在下一轮
		// 以不同字节重新发出，前缀在该 turn 正文处断裂（它之后全部作废）。
		// 注意 resolveAtRef 只把 @file:x 改写成「读取文件 x」一句指令，并不读入文件内容，
		// 所以这里的一致性修复只影响该 turn 的文本本身，不涉及文件体积。
		if *sessionID != "" {
			// 落盘顺序与循环内消息顺序一致：user → (tool_call, tool_result)* → assistant reply
			st.Append(*sessionID, agent.Message{Role: agent.RoleUser, Content: input})
			for _, msg := range exchanges {
				st.Append(*sessionID, msg)
			}
			st.Append(*sessionID, agent.Message{Role: agent.RoleAssistant, Content: reply})
		}
		// 维护内存历史：否则 /compact 永远读不到历史（"消息不足"），
		// 且后续轮次上下文丢失（每轮 Run 都从空 Initial 开始）。
		// 与落盘同理，存 input（实际发出的字节）以保证前缀可复用。
		a.Initial = append(a.Initial, agent.Message{Role: agent.RoleUser, Content: input})
		a.Initial = append(a.Initial, exchanges...)
		a.Initial = append(a.Initial, agent.Message{Role: agent.RoleAssistant, Content: reply})
	}
}
