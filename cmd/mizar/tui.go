package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/x/ansi"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"mizar/internal/agent"
	"mizar/internal/builtins"
	"mizar/internal/config"
	"mizar/internal/diag"
	"mizar/internal/session"
)

// =============================================================================
// 消息
// =============================================================================

type chatLine struct {
	role    string // "system" / "user" / "bot" / "err" / "tool" / "cmd"
	content string
	ts      time.Time

	// mdCache 是 content 经 glamour 渲染 + ansi.Strip 后的结果（仅 bot 角色用）。
	// 为什么缓存：renderAllDirect 会被高频触发（流式 60ms、bash 实时输出 80ms、
	// spinner 100ms），每次都对最近 30 条消息重跑 glamour 会把事件循环占满，
	// 键击排在更新队列后面，表现就是「执行后台脚本时输入框卡住」。
	// content 一变即失效：mdForContent 记录生成缓存时的 content 指针值。
	mdCache        string
	mdCacheContent string
	mdCacheOK      bool
}

// mdRendered 返回该消息经 glamour 渲染并剥离 ANSI 后的纯文本（带缓存）。
// ok=false 表示渲染不可用（renderer 为 nil 或渲染出错），调用方应退回原文。
//
// 只在事件循环内调用（renderAllDirect），因此无需加锁。
func (l *chatLine) mdRendered(r *glamour.TermRenderer) (string, bool) {
	if r == nil {
		return "", false
	}
	if l.mdCacheOK && l.mdCacheContent == l.content {
		return l.mdCache, true
	}
	rendered, err := r.Render(l.content)
	if err != nil || rendered == "" {
		return "", false
	}
	plain := ansi.Strip(rendered)
	l.mdCache, l.mdCacheContent, l.mdCacheOK = plain, l.content, true
	return plain, true
}

type toolCallInfo struct {
	Tool string
	Args string
}

// =============================================================================
// TUI 模型
// =============================================================================

type tuiStats struct {
	CumulativePromptTokens     int
	CumulativeCompletionTokens int
	CumulativeTotalTokens      int
	CumulativeCachedTokens     int
	LastPromptTokens           int
	LastCompletionTokens       int
	LastResponseDuration       float64
	LastSpeedTokensPerSec      float64
	RequestStartTime           time.Time
	ThinkingLevel              string
	ModelName                  string
	// 会话级累计输出 tokens 与耗时（当前模型维度），用于计算平滑平均速度。
	ModelCumCompletionTokens int
	ModelCumDurationSec      float64
	ModelAvgTokPerSec        float64
}

func (s *tuiStats) AddUsage(u *agent.Usage, dur time.Duration) {
	if u == nil {
		return
	}
	s.CumulativePromptTokens += u.PromptTokens
	s.CumulativeCompletionTokens += u.CompletionTokens
	s.CumulativeTotalTokens += u.TotalTokens
	s.CumulativeCachedTokens += u.CachedTokens
	s.LastPromptTokens = u.PromptTokens
	s.LastCompletionTokens = u.CompletionTokens
	s.LastResponseDuration = dur.Seconds()
	if u.CompletionTokens > 0 && dur.Seconds() > 0 {
		s.LastSpeedTokensPerSec = float64(u.CompletionTokens) / dur.Seconds()
	}
	// 累计当前模型的速度统计
	s.ModelCumCompletionTokens += u.CompletionTokens
	s.ModelCumDurationSec += dur.Seconds()
	if s.ModelCumDurationSec > 0 {
		s.ModelAvgTokPerSec = float64(s.ModelCumCompletionTokens) / s.ModelCumDurationSec
	}
}

// ResetModelStats 重置模型级累计（切换模型时调用）。
func (s *tuiStats) ResetModelStats() {
	s.ModelCumCompletionTokens = 0
	s.ModelCumDurationSec = 0
	s.ModelAvgTokPerSec = 0
}

// formatTokens 将 tokens 数字格式化为可读形式（k/M）。
func formatTokens(v int) string {
	if v < 1000 {
		return fmt.Sprintf("%d", v)
	}
	if v < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(v)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(v)/1_000_000)
}

// recordUsage 入账一次用量，并在缓存命中率显著下跌时返回提示文本。
// 两个调用点（流内 usage / 任务结束补记）共用，保证检测器每请求只观测一次。
func (m *tuiModel) recordUsage(u *agent.Usage, dur time.Duration) string {
	m.stats.AddUsage(u, dur)
	if !m.cacheMissEnabled.Load() {
		return ""
	}
	if m.cacheMiss == nil {
		m.cacheMiss = agent.NewCacheMissDetector()
	}
	return m.cacheMiss.Observe(u)
}

// curSessionID 返回当前会话 ID：优先走动态函数（/session //fork 切换后跟随），
// 未接线时回退启动时的静态值（测试直接构造 newTuiModel 的场景）。
func (m *tuiModel) curSessionID() string {
	if m.sessionIDFn != nil {
		return m.sessionIDFn()
	}
	return m.sessionID
}

type tuiModel struct {
	agent     *agent.Agent
	store     *session.Store
	sessionID string // 启动时的会话 ID（sessionIDFn 为 nil 时的兜底）
	// sessionIDFn 动态取当前会话 ID：/session 切换、/fork 分叉在 TUI 内执行后
	// 落盘目标立即跟随（读 main 持有的 *sessionID）。nil = 用启动时的静态值。
	sessionIDFn      func() string
	lines            []chatLine
	stats            tuiStats
	userColor        string                // 用户消息颜色（默认 white）
	aiColor          string                // AI 回复颜色（默认 green）
	renderer         *glamour.TermRenderer // Markdown 渲染器
	loading          bool
	queue            []string                 // 排队的待发送消息（LIFO）
	queueVisible     bool                     // queueView 当前是否在 flex 中可见
	histIdx          int                      // 历史消息浏览索引（-1=不浏览，0=最新，1=上一条…）
	histSnapshot     string                   // 浏览历史时保存的输入框快照
	inputHistory     []string                 // 本会话提交过的输入（含 / 斜杠命令、! 本地命令，最旧在前）
	numpadState      int                      // 小键盘状态机：0=等待\x1b, 1=看到\x1bO, 2=收到\x1bOx
	cacheMiss        *agent.CacheMissDetector // 显著缓存未命中提示（懒初始化）
	cacheMissEnabled atomic.Bool              // 缓存命中率下跌提示开关（默认关闭，可在设置中开启）
	numpadWait       rune                     // 小键盘状态机：存储第一个字符
	app              *tview.Application
	textView         *tview.TextView
	queueView        *tview.TextView // 排队消息列表（显示在输入框上方）
	todoView         *tview.TextView // 待办清单（显示在输入框上方，有未办才出现）
	todoVisible      bool            // todoView 当前是否在 flex 中可见
	inputField       *tview.TextArea
	autoComplete     *tview.TextView // 自动提示条（输入 / 或 @ 时显示匹配命令/文件）
	autoCompleteList []string        // 当前补全候选列表（用于 Tab 填入）
	statusBar        *tview.TextView
	projBar          *tview.TextView // 状态栏第一行：项目路径 / 分支 / 会话 / 运行时长
	subProgress      string          // 运行中子任务的最近一步（delegate_task 派发；无运行中子任务时不显示）
	projScrollOn     atomic.Bool     // 路径超宽时的滞动循环是否运行中
	projScrollTick   atomic.Int64    // 滞动帧序号（由滞动循环推进）
	project          projectInfo     // 项目信息快照（启动与任务结束时采集，渲染只读）
	// mcpStats 返回（已配置数, 已连接数）的 MCP server 统计（可为 nil）。
	// 由 main 注入 mcpReg.Stats：状态栏第一行要显示「MCP 已连/配置」，
	// 但不该让 tui 包直接依赖 MCPRegistry；连接是惰性的（首次 mcp_call 才握手），
	// 所以不能把统计固化进 projectInfo 快照——那样连上一个也不会更新。
	mcpStats       func() (configured, connected int)
	startedAt      time.Time // 进程启动时刻（项目行「已运行」用）
	flex           *tview.Flex
	userScrolledUp bool // 用户是否手动向上滚动过（用于防止新消息强制拉回底部）

	// 钩子通信：每次任务用新 channel
	liveMu  sync.Mutex
	evtCh   chan toolCallInfo
	toolLog []agent.Message // 本次任务的工具交换历史（OnToolExchange 收集，任务结束落盘）

	// 剪贴板桥接 + 拷贝模式（任意区域选择复制）
	clip       *clipboard
	copyMode   bool         // 是否处于拷贝模式（暂停流式自动滚动，供选择复制）
	copyCursor int          // 拷贝模式当前光标（m.lines 下标）
	copyEnd    int          // 范围模式选区终点（闭区间；与 copyActive 配合）
	copyBase   int          // 范围模式选区锚点（copyActive 时有效）
	copyActive bool         // 范围模式：是否已标记选择起点
	copyMarked map[int]bool // 逐行标记模式：被用户标记的行下标集合（独立于范围选区）

	// 流式显示状态（streamMu 保护）：LLM 回复逐 token 回调 → 增量提取 → TUI 实时渲染
	streamMu        sync.Mutex
	streamStep      int                       // 当前流式步骤（agent 循环 step）
	streamActive    bool                      // 当前步骤是否正在流式输出
	extr            agent.StreamTextExtractor // 增量提取器（提取 reply 的 text 字段）
	streamLastFlush time.Time                 // 上次刷新时间戳（节流）
	streamFlushBusy bool                      // 一次刷新进行中（防止重入）

	// 流式实时统计（streamMu 保护；spinnerLoop 每 100ms 刷状态栏时由 statusBarDirect 读取）：
	//   streamOutCJK/streamOutNonCJK — 本步已输出原始内容（Thinking+Content，含控制 JSON）
	//   的 CJK / 非 CJK 字符计数，按 EstimateTokens 同口径换算实时输出 token 估算；
	//   streamPromptEst — 本步输入 token 估算（来自 loop 首次 emit 附带）；
	//   streamOutStart — 本步开始输出时间（实时 tok/s 计时起点）；streamStepStart — 请求发送时间；
	//   streamPendingUsage — 流末尾到达的精确用量，待逐一事件循环中入账（避免耗时阻塞流回调）；
	//   streamCountedUsage — 已随流内 usage 入账的用量（任务结束时防重复累计）。
	streamStepStart    time.Time
	streamPromptEst    int
	streamOutCJK       int
	streamOutNonCJK    int
	streamOutStart     time.Time
	streamPendingUsage *agent.Usage
	streamCountedUsage *agent.Usage

	// bash 增量输出（bashMu 保护）：长命令运行时在聊天区尾部实时显示末尾若干行
	bashMu     sync.Mutex
	bashLive   string // 当前运行中命令的累计输出（仅保留尾部）
	bashLiveOn bool   // 是否有命令正在运行（决定是否渲染实时块）

	// 等待进度指示（spinner 动画 + 宣传语轮换，状态栏显示）
	spinnerOn   atomic.Bool  // spinner 循环是否运行中
	spinnerIdx  atomic.Int32 // 当前动画帧下标
	spinnerLine atomic.Int32 // 当前宣传语下标
	spinnerSet  atomic.Int64 // 开始时间戳（UnixNano，用于显示已等待秒数）

	// ask_user_question 支持：pending ask 队列（工具侧阻塞等待用户回答）
	askMu      sync.Mutex
	askPending *askPending // nil = 无待处理问题

	// modelPickerActive：/model 弹出的 ↑↓ 模型选择器是否激活（nil = 未激活）。
	// 激活期间 ↑/↓/Enter/Esc 被选择器接管，聊天区暂切换为清单视图（同拷贝模式套路）。
	modelPickerActive *modelPicker

	// canceling：ESC 已请求取消、旧任务 goroutine 尚未完全退出。
	// 期间新输入一律排队，防止新任务的 Run→resetAbort() 清掉旧任务的
	// abort 标志（否则旧任务“复活”继续跑）及两个 Run 并发争用 Agent 状态。
	canceling atomic.Bool

	// 粘贴换行防护（见 platform_input.go）：Windows 无 bracketed paste，
	// 粘贴多行文本时换行会变成裸 Enter。记录最近一次按键时间，毫秒级
	// 连发的 Enter 判定为粘贴换行（插入换行而非提交）。
	pasteGuard    bool
	lastKeyAt     time.Time
	lastNewlineAt time.Time

	// 原始 VT 序列解码（见 esc_seq.go）：Windows 上方向键/Home/End 等可能以
	// ESC[D 这类原始序列逐字符到达，此处拼回真正的按键（否则输入框会显示 "[D"）。
	escSeqDecode bool
	escSeqBuf    []rune
	escSeqAt     time.Time
	escSeqStart  time.Time
	escSeqGen    int // 半截序列超时落盘的代次（让过期定时器失效）

	// 伪 ESC 防护（见 esc_guard.go）：ESC 可能是 ConPTY 泄漏鼠标序列（ESC[<35;66;61M）
	// 的开头，先挂起 escJunkWindow，确认不是坐标序列后再真正取消任务。
	// escPending — 有已挂起、等待确认的 ESC；escSeq — 挂起序号（让旧定时器失效）；
	// escJunk — 正在吞一段已确认的泄漏序列。
	escPending bool
	escSeq     int
	escJunk    bool
	escJunkAt  time.Time
	// escLastJunkAt — 最近一次观察到 ConPTY 泄漏鼠标序列的时间。滚轮连滚时
	// ConPTY 分批 flush，序列间隔可达几百毫秒；有此记录就把 Esc 确认窗口放宽
	// 到 escJunkWindowWide，避免下一批泄漏到达前就误取消任务。
	escLastJunkAt time.Time
	// escConfirm — Windows 下 Esc 取消改为两段式（第一次提示、第二次才取消），
	// escArmedAt — 上一次「待确认」的 Esc 时间（超出 escArmWindow 即失效）。
	escConfirm bool
	escArmedAt time.Time

	// 屏幕对象（initScreen 装配后赋值）；resyncScreen 用它做整屏强制重画。
	scr *pasteSkipScreen
	// watchStop — 屏幕看门狗退出信号（见 screen_watchdog.go）
	watchStop chan struct{}
	// resyncScreenFn / queueUpdateFn — 重绘与排队入口的可替换实现（测试注入用）。
	// nil 时分别退回 m.resyncScreen / m.app.QueueUpdate。
	resyncScreenFn func()
	queueUpdateFn  func(func())

	// 粘贴突发合并（见 paste_burst.go）：Windows 无 bracketed paste，粘贴的每个
	// 字符都是独立 KeyRune，若逐个写进输入框就会「一个字一个字地蹦」（每次改文本
	// 都触发 changedFunc 全文扫描 + 全屏重绘）。攒批 + 空闲后一次性落盘。
	//   pastePending — 正在攒批（攒批期间跳过重绘）
	//   pasteBuf     — 已攒下的文本；pasteLastAt — 最近一次并入时间；
	//   pasteTimer   — 空闲落盘定时器（复用同一个，每次并入 Reset）
	pasteBurst   bool // 是否启用粘贴攒批（见 paste_burst.go；Windows 默认开）
	pastePending atomic.Bool
	pasteBuf     strings.Builder
	pasteLastAt  time.Time
	pasteStartAt time.Time
	pasteTimer   *time.Timer

	// 上下文占用估算缓存（见 statusBarDirect）：lines 长度不变则估算值不变
	ctxEst      int
	ctxEstLines int
	ctxEstMsgs  int // a.Initial 消息数（缓存键之一；Initial 在 Run 结束后追加）

	// 状态栏行数缓存（见 syncStatusBarHeight）：按宽度算出的显示行数，
	// 只有变化时才 ResizeItem——每次重绘都调会触发整屏重排。
	// statusRaw 保存未剥色的原始文本：终端缩放时用它重算行数
	//（不用 GetText，那会把 [tag] 剥掉且 [[ 转义也一并还原，二次处理会错）。
	statusRows  int
	statusWidth int
	statusRaw   string
	// 项目行同样按宽度自适应（窄终端下 📁/分支/模式/会话/时长 一行放不下）
	projRows  int
	projWidth int
	projRaw   string
	// 鼠标拖选复制（见 selection.go）：按屏幕坐标记录选区，松开即复制。
	sel      chatSelection
	selMoved bool

	// widthOverride / heightOverride 仅供测试强制指定终端尺寸（0 = 走真实取值）。
	widthOverride  int
	heightOverride int

	// running：事件循环是否在跑（app.Run 期间为 true）。用于判断
	// QueueUpdateDraw 是否会阻塞（未 Run 时它投递后永久等待）。
	running atomic.Bool
	// projRefreshPending：已有一次后台 git 采集在跑（合并重复请求）。
	projRefreshPending atomic.Bool

	// 轻提示（toast）：后台自学习等异步结果在状态栏尾部短暂显示，noticeUntil 到期自动消失。
	// 由 showNotice 从任意 goroutine 写入（noticeMu 保护），statusBarText 读取。
	noticeMu    sync.Mutex
	noticeText  string
	noticeUntil time.Time

	// renderPending：已有一个全量重绘排在事件队列里（合并高频重绘请求，
	// 避免任务运行期间重绘堆积把按键挤到队尾 —— 各平台共性，见 queueRenderAsync）
	renderPending atomic.Bool
}

// askPending 一次待回答的提问（可能含多个问题，逐问收集）。
// 由 agent goroutine 创建、事件循环（submitInput）推进，字段访问统一走 askMu。
type askPending struct {
	questions string              // 原始 questions JSON（渲染用）
	qs        []builtins.Question // 解析后的问题列表
	answers   []builtins.Answer   // 已收集的答案
	idx       int                 // 当前等待第几问（0-based）
	answerCh  chan string         // 全部答完后单发 answers JSON
}

// applyAnswer 把用户输入作为当前问题的答案推进一问（调用方需持 askMu）。
// 返回全部答完时应发给 answerCh 的 payload（空串 = 还没答完）；done 表示是否已答完。
// 抽成纯函数便于单测：本函数不碰 UI，因为调用方运行在事件循环线程。
func applyAnswer(p *askPending, input string) (payload string, done bool) {
	if p == nil || p.idx >= len(p.qs) {
		return "", false
	}
	p.answers = append(p.answers, answerFor(p.qs[p.idx], input))
	p.idx++
	if p.idx < len(p.qs) {
		return "", false
	}
	b, _ := json.Marshal(p.answers)
	return string(b), true
}

// sgrColor 生成 tview 动态颜色标记：[color]text[::-]
func sgrColor(name, text string) string {
	return "[" + name + "]" + text + "[::-]"
}

// truncateInput 截断输入用于日志（避免把整段粘贴内容写进诊断日志）。
func truncateInput(s string, n int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", "\\n"), "\r", "")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// =============================================================================
// 直接渲染（仅在事件循环中调用，不用 QueueUpdateDraw 避免死锁）
// =============================================================================

// renderAllDirect 直接渲染聊天区 + 状态栏（事件循环内用）
func (m *tuiModel) renderAllDirect() {
	// 拷贝模式：切换到拷贝视图渲染（不在这里重建普通视图，避免覆盖选区/滚动位置）
	if m.copyMode {
		m.renderCopyMode()
		return
	}
	// 模型选择器：同样接管聊天区（渲染清单 + 光标）
	if m.modelPickerActive != nil {
		m.renderModelPicker()
		return
	}
	var sb strings.Builder
	start := 0
	if len(m.lines) > 30 {
		start = len(m.lines) - 30
	}
	for i := start; i < len(m.lines); i++ {
		l := &m.lines[i]
		t := l.ts.Format("15:04")
		// 正文统一 Escape：用户输入/命令输出/模型回复里可能含 [...]，
		// 不转义会被 tview 当颜色标签吞掉，并把后续内容打回默认色。
		// 只转义「来自外部的内容」，自己拼的 sgrColor 标签不受影响。
		switch l.role {
		case "system":
			sb.WriteString(l.content + "\n")
		case "cmd":
			// 命令输出（/help /config /provider …）：纯文本清单，不是 markdown。
			// 不走 glamour——它会把多行当段落重排（合并换行）、把 <name> 当 HTML
			// 标签吃掉、把 _/# 当 markdown 语法，这正是 /help 丢换行的根因。
			sb.WriteString(sgrColor(m.aiColor, tview.Escape(l.content)) + "\n\n")
		case "user":
			sb.WriteString(sgrColor(m.userColor, fmt.Sprintf("▶ [%s] %s", t, tview.Escape(l.content))) + "\n\n")
		case "bot":
			sb.WriteString(sgrColor(m.aiColor, fmt.Sprintf("▲ [%s]", t)) + "\n")
			// 使用 glamour 渲染 Markdown（处理 \n 换行、列表、代码块等）
			// glamour 输出含 ANSI 颜色码（[38;5;xxx]），tview 不认这些格式，
			// 用 ansi.Strip 去掉 ANSI 后保留纯 markdown 结构，再由 sgrColor 统一上色。
			// 结果按 content 缓存（见 chatLine.mdCache 注释）：高频重绘时不再重跑 glamour。
			plain, ok := l.mdRendered(m.renderer)
			if ok {
				sb.WriteString(sgrColor(m.aiColor, tview.Escape(plain)) + "\n\n")
			} else {
				sb.WriteString(sgrColor(m.aiColor, tview.Escape(l.content)) + "\n\n")
			}
		case "err":
			sb.WriteString(sgrColor("red", fmt.Sprintf("✗ [%s] %s", t, tview.Escape(l.content))) + "\n")
		case "tool":
			sb.WriteString(sgrColor("teal", fmt.Sprintf("🔧 [%s] %s", t, tview.Escape(l.content))) + "\n")
		}
	}

	// 流式尾行：当前步骤正在输出的回复（增量渲染，不进 lines 历史）
	m.streamMu.Lock()
	active := m.streamActive && m.extr.Replying()
	text := m.extr.Text()
	m.streamMu.Unlock()
	if active && text != "" {
		sb.WriteString(sgrColor(m.aiColor, "▲ 回复中"+"\n"))
		sb.WriteString(text)
		sb.WriteString(sgrColor(m.aiColor, "▍\n\n"))
	}

	// bash 增量输出：命令运行中在尾部显示最近几行（对齐 pi 0.73.0）
	m.bashMu.Lock()
	bashLive, bashOn := m.bashLive, m.bashLiveOn
	m.bashMu.Unlock()
	if bashOn && bashLive != "" {
		sb.WriteString(sgrColor("teal", "⌛ 命令执行中（实时输出）：\n"))
		sb.WriteString(sgrColor("teal", tailLines(bashLive, bashLiveTailLines)))
		sb.WriteString("\n")
	}

	// 待回答的提问：把问题与编号选项渲染进聊天区（用户直接在输入框回编号）。
	// ⚠ 必须在 SetText 之前拼进 sb：早先实现放在 SetText 之后追加，
	// 导致提示永远不显示——用户看不到题目/选项，只能干等到 5 分钟超时。
	m.askMu.Lock()
	pending := m.askPending
	m.askMu.Unlock()
	if pending != nil {
		sb.WriteString(renderAskPrompt(pending))
	}

	m.textView.SetText(sb.String()).SetDynamicColors(true)
	// 仅在首次渲染或新 bot 回复时自动滚动到底部。
	// 拖选中不滚：否则流式输出会把刚选中的那段文字顶走（选区按屏幕坐标记录，
	// 内容一移动就选错东西）。
	if !m.userScrolledUp && !m.hasSelection() {
		m.textView.ScrollToEnd()
	}

	m.statusBarDirect()
}

// renderAskPrompt 把待回答的提问渲染成聊天区文本块（黄色提示 + 题目 + 编号选项）。
// 多问题时只渲染当前这一问（已答过的不再重复列出）。
//
// 抽成纯函数便于单测：“提问必须出现在渲染正文里”这个不变式曾被破坏
// （旧实现把这段拼在 SetText 之后，用户永远看不到题目）。
func renderAskPrompt(p *askPending) string {
	var sb strings.Builder
	sb.WriteString(sgrColor("yellow", "❓ 需要你的选择（回复编号，如 1；多选 1,3；直接回车 = 第 1 项）\n"))
	if len(p.qs) > 1 && p.idx < len(p.qs) {
		sb.WriteString(sgrColor("yellow", fmt.Sprintf("（第 %d/%d 问）\n", p.idx+1, len(p.qs))))
		sb.WriteString(sgrColor("yellow", strings.TrimRight(builtins.RenderPlainQuestions([]builtins.Question{p.qs[p.idx]}), "\n")+"\n"))
	} else {
		body := renderQuestions(p.questions)
		// questions 原始 JSON 缺失/损坏时 renderQuestions 会返回原字符串（可能为空），
		// 此时回退到已解析的 qs，否则单问题场景会渲染成空白（用户看不到任何题目）。
		if strings.TrimSpace(body) == "" {
			body = strings.TrimRight(builtins.RenderPlainQuestions(p.qs), "\n")
		}
		sb.WriteString(sgrColor("yellow", body+"\n"))
	}
	sb.WriteString("\n")
	return sb.String()
}

// showNotice 在状态栏尾部显示一条持续数秒的轻提示（后台自学习结果等）。
// 可从任意 goroutine 调用：写字段后回事件循环重绘状态栏，到期后再清空重绘。
func (m *tuiModel) showNotice(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	m.noticeMu.Lock()
	m.noticeText = text
	m.noticeUntil = time.Now().Add(8 * time.Second)
	m.noticeMu.Unlock()
	if !m.running.Load() {
		return // 事件循环没跑，无需重绘（字段已记下，下次渲染可见）
	}
	m.app.QueueUpdateDraw(func() { m.statusBarDirect() })
	// 到期后再重绘一次，让提示自动消失。
	time.AfterFunc(8*time.Second+200*time.Millisecond, func() {
		if !m.running.Load() {
			return
		}
		m.app.QueueUpdateDraw(func() { m.statusBarDirect() })
	})
}

// statusBarDirect 直接渲染状态栏（事件循环内用）
func (m *tuiModel) statusBarDirect() {
	m.projBarDirect()
	text := m.statusBarText()
	m.statusBar.SetText(text).SetDynamicColors(true)
	m.syncStatusBarHeight(text)
}

// statusBarText 构建状态栏第二行起的全部内容（纯动态颜色标记文本）。
// 单独抽出来是为了「先算文本、再按宽度决定占几行渲染」——
// 窄终端下内容本来就放不下，写死 1 行会被截断成一堆省略号。
func (m *tuiModel) statusBarText() string {
	s := &m.stats
	var sb strings.Builder

	// 等待进度指示：spinner 动画 + 轮换宣传语 + 已等待秒数
	// （固定在状态栏，不影响聊天区；流式回复真正输出文本后由「▲ 回复中」接管，spinner 才消失。
	//  注意：不能在 streamActive 置真时就隐藏——首个流式 delta 与首个可见文本之间可能有数秒间隔
	//  （如思考阶段），此时若立即隐藏动画会出现「动画没了但内容迟迟不来」的空白期。）
	m.streamMu.Lock()
	streaming := m.streamActive
	streamText := m.extr.Text()
	// 行内实时输出 token 估算（EstimateTokens 口径只展示变化：CJK 按字符、其他按 4 字符/token）
	streamOutTok := 0
	havingOut := m.streamOutCJK > 0 || m.streamOutNonCJK > 0
	if havingOut {
		streamOutTok = m.streamOutCJK + (m.streamOutNonCJK+3)/4
	}
	streamPromptEst := m.streamPromptEst
	m.streamMu.Unlock()
	if m.loading && (!streaming || streamText == "") {
		frame := spinnerFrames[int(m.spinnerIdx.Load())%len(spinnerFrames)]
		line := spinnerLines[int(m.spinnerLine.Load())%len(spinnerLines)]
		secs := int((time.Now().UnixNano() - m.spinnerSet.Load()) / int64(time.Second))
		sb.WriteString(sgrColor("yellow", fmt.Sprintf("%s %s 已等待 %d 秒 ", frame, line, secs)))
		sb.WriteString(sgrColor("fuchsia", "| "))
	}

	sb.WriteString(sgrColor("fuchsia", "tokens: "))
	sb.WriteString(formatTokens(s.CumulativeTotalTokens))
	sb.WriteString(sgrColor("fuchsia", "(in:"))
	sb.WriteString(formatTokens(s.CumulativePromptTokens))
	sb.WriteString(sgrColor("fuchsia", " out:"))
	sb.WriteString(formatTokens(s.CumulativeCompletionTokens))
	sb.WriteString(sgrColor("fuchsia", ")"))
	// 流式回复中：追加本步实时（输入来自 loop 首次分片附带的估算，
	// 输出为流式 Thinking+Content 实际内容的增量估算；服务端下发 usage 分片后排精确值）
	if streaming && (streamPromptEst > 0 || havingOut) {
		sb.WriteString(sgrColor("teal", fmt.Sprintf(" 本步 in≈%d out≈%d", streamPromptEst, streamOutTok)))
	}

	if a := m.agent; a != nil && a.Compactor != nil {
		limit := a.Compactor.ContextWindow - a.Compactor.ReserveTokens
		if limit > 0 && len(m.lines) > 0 {
			// 估算结果按「消息数 + 行数」缓存：优先用 agent 的真实会话历史
			// （a.Initial，模型实际看到的消息，工具结果是全文）——显示行里的
			// 工具结果是截断后的（"→ " + result），按显示行估算会严重低估。
			// 状态栏在 spinner/流式/bash 输出时被高频重绘（每 60~100ms 一次），
			// 不缓存的话每次都要遍历全部消息重算 EstimateTokens，长会话下会把
			// 事件循环拖慢，用户看到的就是「输入框卡住」。
			msgs := len(a.Initial)
			if m.ctxEstLines != len(m.lines) || m.ctxEstMsgs != msgs {
				if msgs > 0 {
					m.ctxEst = agent.EstimateMessages(a.Initial)
				} else {
					est := 0
					for i := 1; i < len(m.lines); i++ {
						est += agent.EstimateTokens(agent.Message{Content: m.lines[i].content})
					}
					m.ctxEst = est
				}
				m.ctxEstLines, m.ctxEstMsgs = len(m.lines), msgs
			}
			est := m.ctxEst
			// 流式正在输出的回复同样计入估算（与任务结束后该消息入 lines 的趋势一致），
			// 使「上下文:」在回复过程中持续增长，不再只有整条结束才跳变。
			est += streamOutTok
			pct := float64(est) / float64(limit) * 100
			color := "green"
			if pct > 80 {
				color = "red"
			} else if pct > 60 {
				color = "yellow"
			}
			sb.WriteString(sgrColor("fuchsia", " | "))
			sb.WriteString(sgrColor(color, fmt.Sprintf("上下文: %.0f%%", pct)))
		}
	}

	if s.CumulativeCachedTokens > 0 && s.CumulativePromptTokens > 0 {
		hit := float64(s.CumulativeCachedTokens) / float64(s.CumulativePromptTokens) * 100
		sb.WriteString(sgrColor("fuchsia", " | "))
		sb.WriteString(sgrColor("fuchsia", fmt.Sprintf("缓存: %.0f%%", hit)))
	} else {
		sb.WriteString(sgrColor("fuchsia", " | "))
		sb.WriteString(sgrColor("fuchsia", "缓存: -"))
	}

	// 展示当前模型会话级平滑平均速度（累计输出 / 累计耗时），切换模型时自动清零。
	if s.ModelAvgTokPerSec > 0 {
		sb.WriteString(sgrColor("fuchsia", " | "))
		sb.WriteString(sgrColor("yellow", fmt.Sprintf("%.0f tok/s", s.ModelAvgTokPerSec)))
	} else {
		sb.WriteString(sgrColor("fuchsia", " | "))
		sb.WriteString(sgrColor("fuchsia", ". tok/s"))
	}

	level := s.ThinkingLevel
	if level == "" {
		level = "auto"
	}
	sb.WriteString(sgrColor("fuchsia", " | "))
	model := s.ModelName
	if model == "" {
		model = m.agent.Model()
	}
	sb.WriteString(sgrColor("teal", model))

	sb.WriteString(sgrColor("fuchsia", " | "))
	sb.WriteString(sgrColor("fuchsia", "思考: "))
	if level == "off" {
		sb.WriteString(sgrColor("grey", level))
	} else {
		sb.WriteString(sgrColor("fuchsia", level))
	}

	// 子任务进度（GAP-S3 推送式可见性）：delegate_task 派发的运行中子任务
	// 最近一步。仅在确有 RUNNING 子任务时显示——子任务完成后行自动消失，
	// 不留陈旧文本（否则状态栏永远挂着上一单的尾巴）。
	if m.subProgress != "" && m.agentHasRunningSub() {
		sb.WriteString(sgrColor("fuchsia", " | "))
		sb.WriteString(sgrColor("yellow", m.subProgress))
	}

	// 轻提示（toast）：后台自学习沉淀结果等，显示约 8 秒后由 showNotice 的定时器清掉。
	m.noticeMu.Lock()
	note := m.noticeText
	noteAlive := note != "" && time.Now().Before(m.noticeUntil)
	m.noticeMu.Unlock()
	if noteAlive {
		sb.WriteString(sgrColor("fuchsia", " | "))
		sb.WriteString(sgrColor("yellow", note))
	}

	return sb.String()
}

// agentHasRunningSub 是否存在运行中的子任务（状态栏每次重绘都会调用，
// SubAgents.List 只是一次 RLock + 小 map 遍历，开销可忽略）。
func (m *tuiModel) agentHasRunningSub() bool {
	if m.agent == nil || m.agent.SubAgents == nil {
		return false
	}
	for _, h := range m.agent.SubAgents.List() {
		if h.State == agent.SubagentRunning {
			return true
		}
	}
	return false
}

// syncStatusBarHeight 按当前终端宽度计算状态栏需要几行，必要时调整 flex 高度。
//
// 为什么不能写死 1 行：状态栏内容（tokens/上下文/缓存/tok-s/模型/思考等级）在
// 80 列终端里本来就超过一行，硬截断后用户只能看到半截。这里用与 tview 相同的
// 排版规则（宽字符占 2 列）实测总宽度，超过就多占一行，并把内容整体交给
// TextView 自动折行（SetWordWrap 默认开）。
//
// 必须先算「未折行时的总宽度」：一旦控件宽度小于内容宽度，GetInnerRect 的
// 宽度就是控件自身的宽度、拿不到内容真实宽度，所以测量用屏幕宽度而不是控件宽度。
func (m *tuiModel) syncStatusBarHeight(text string) {
	m.syncBarHeight(m.statusBar, text, &m.statusRows, &m.statusWidth, &m.statusRaw)
}

// syncBarHeight 通用的「按宽度决定底部条行数」：算出 text 在当前终端宽度下折行
// 需要几行，与缓存不同时才 ResizeItem（每次重绘都调会触发整屏重排）。
func (m *tuiModel) syncBarHeight(view *tview.TextView, text string, rowsCache, widthCache *int, rawCache *string) {
	if view == nil || m.flex == nil {
		return
	}
	w := m.terminalWidth()
	if w <= 0 {
		w = 80
	}
	*rawCache = text
	rows := measureRows(stripDynamicColors(text), w)
	if rows < 1 {
		rows = 1
	}
	// 上限：极端窄的终端里这两行能被折成十几行，把聊天区挤没。
	// 最多给 3 行（再多用户该调宽窗口了），超出的部分由 TextView 自身裁掉。
	if maxRows := m.maxBarRows(); rows > maxRows {
		rows = maxRows
	}
	if rows == *rowsCache && w == *widthCache {
		return
	}
	*rowsCache, *widthCache = rows, w
	m.flex.ResizeItem(view, rows, 0)
}

// maxBarRows 单条底部栏最多占几行（窄终端下防止把聊天区挤没）。
func (m *tuiModel) maxBarRows() int {
	const hardCap = 3
	h := m.terminalHeight()
	if h <= 0 {
		return hardCap
	}
	if h/6 < hardCap {
		return h / 6
	}
	return hardCap
}

// terminalHeight 取当前终端可见高度（拿不到时返回 0）。
// 只看真实屏幕尺寸：textView 的矩形要等 flex 布局后才有效，早期/测试里可能是
// 一个无关的小值，用它算「最多几行」会把状态栏无谓压在 1 行。
func (m *tuiModel) terminalHeight() int {
	if m.heightOverride > 0 {
		return m.heightOverride
	}
	if m.scr != nil {
		if _, h := m.scr.Size(); h > 0 {
			return h
		}
	}
	return 0
}

// terminalWidth 取当前终端可见宽度（拿不到时回退 80）。
func (m *tuiModel) terminalWidth() int {
	if m.widthOverride > 0 {
		return m.widthOverride
	}
	if m.scr != nil {
		if w, _ := m.scr.Size(); w > 0 {
			return w
		}
	}
	if m.textView != nil {
		if _, _, w, _ := m.textView.GetInnerRect(); w > 0 {
			return w
		}
	}
	if _, _, w, _ := m.statusBar.GetInnerRect(); w > 0 {
		return w
	}
	return 0
}

// stripDynamicColors 去掉 sgrColor 产生的 [tag] / [::b] 标记，得到用于测宽的纯文本。
// 用 tview 的转义约定处理 [[ 这类转义形式，避免把用户内容误当标签剥掉。
func stripDynamicColors(s string) string {
	var sb strings.Builder
	inTag := false
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case inTag:
			if c == ']' {
				inTag = false
			}
		case c == '[':
			if i+1 < len(runes) && runes[i+1] == '[' { // [[ 是转义方括号（tview 约定）
				sb.WriteRune('[')
				i++
				continue
			}
			inTag = true
		default:
			sb.WriteRune(c)
		}
	}
	return sb.String()
}

// measureView 专门用来测行数的临时 TextView（复用，避免每次分配）。
// 为什么不用自己算宽度：折行规则（uniseg 单词边界、CJK 双宽、样式标签不计宽）
// 与 tview 内部实现强绑定，自己抄一份必然逐字符对不上，而这里差一行就是
// 「状态栏底部多出空白」或「最后半行被切掉」。直接借 tview 自己的排版代码最准。
var (
	measureView   *tview.TextView
	measureViewMu sync.Mutex
)

// measureRows 返回 text 在 width 列下折行后的行数（与真实渲染一致）。
func measureRows(text string, width int) int {
	if width <= 0 {
		return 1
	}
	measureViewMu.Lock()
	defer measureViewMu.Unlock()
	if measureView == nil {
		// 动态颜色关闭：传进来的是已剥掉标签的纯文本，再开动态颜色会把
		// 内容里的 [ 当成标签解析，量出来的宽度就不对了。
		measureView = tview.NewTextView().SetDynamicColors(false).SetRegions(false)
	}
	// 注意必须用 SetSize（它设置 field width/height，GetWrappedLineCount 读的是这个），
	// SetRect 只改布局矩形，不影响折行计算。
	measureView.SetSize(10000, width)
	measureView.SetText(text)
	rows := measureView.GetWrappedLineCount()
	if rows < 1 {
		rows = 1
	}
	return rows
}

// projBarDirect 渲染状态栏第一行（项目行）。
// 只读缓存快照，不跑 git 命令：这行跟着状态栏高频重绘。
//
// 宽度不够时只对【目录段】做滞动：分支/会话/时长等短而重要的段始终固定，
// 目录段末端（项目名）比开头重要，所以窗口末端对齐路径末尾并在那里停留。
func (m *tuiModel) projBarDirect() {
	if m.projBar == nil {
		return // 单测中手工构造的 tuiModel 可能没建组件
	}
	dir := redactHome(m.project.Dir)
	info := m.project
	// MCP 统计实时取（连接是惰性的，快照会过期）；未注入时保持 0
	if m.mcpStats != nil {
		info.MCPConf, info.MCPConn = m.mcpStats()
	}
	modeText, modeColor := m.modeStatus()
	info.Mode = modeText
	line := projectLine(info, m.curSessionID(), m.startedAt, time.Now())
	if _, _, w, _ := m.projBar.GetInnerRect(); w > 0 {
		// 固定段宽度 = 完整行 + 目录段 + 「📁 」前缀 → 用空白目录算出的固定部分
		// （不用空串避免 fallback "?" 干扰宽度）
		idx := strings.Index(line, dir)
		if idx >= 0 {
			head := "📁 "
			tail := line[idx+len(dir):]
			avail := w - len([]rune(head)) - len([]rune(tail))
			if avail > 0 && len([]rune(dir)) > avail {
				shown := windowPath(dir, avail, int(m.projScrollTick.Load()))
				line = head + shown + tail
				m.startProjScroll()
			} else {
				m.stopProjScroll()
			}
		}
	}
	// 模式段单独上色：正常/计划/拷问三种状态必须一眼可辨，
	// 其余部分保持 grey（项目行是次要信息，不该抢聊天区的注意力）。
	text := colorizeSegment(line, modeText, modeColor, "grey")
	m.projBar.SetText(text).SetDynamicColors(true)
	// 项目行也要按宽度自适应：窄终端下 📁/分支/模式/会话/时长 一行放不下，
	// 只做路径滞动解决不了（滞动只管目录段，其余段的宽度是固定的）。
	m.syncBarHeight(m.projBar, text, &m.projRows, &m.projWidth, &m.projRaw)
}

// colorizeSegment 把 line 中的 seg 用 segColor 上色、其余部分用 baseColor。
// seg 为空或不在 line 中时整行按 baseColor 输出。
func colorizeSegment(line, seg, segColor, baseColor string) string {
	if seg == "" {
		return sgrColor(baseColor, line)
	}
	idx := strings.Index(line, seg)
	if idx < 0 {
		return sgrColor(baseColor, line)
	}
	var sb strings.Builder
	if pre := line[:idx]; pre != "" {
		sb.WriteString(sgrColor(baseColor, pre))
	}
	sb.WriteString(sgrColor(segColor, seg))
	if post := line[idx+len(seg):]; post != "" {
		sb.WriteString(sgrColor(baseColor, post))
	}
	return sb.String()
}

// modeStatus 返回状态栏第一行要显示的模式段文本与颜色。
//
// 三种状态必须始终可见（含「正常编码模式」）：模式会让模型行为整体改变——
// 拷问模式一直提问、计划模式迟迟不动手。没有常驻指示时，用户只能从模型话术
// 猜自己是不是还卡在某个模式里。
func (m *tuiModel) modeStatus() (text, color string) {
	if m.agent == nil {
		return "", ""
	}
	grill := m.agent.GrillMode != nil && m.agent.GrillMode.IsActive()
	plan := m.agent.PlanMode != nil && m.agent.PlanMode.IsActive()
	switch {
	case grill && plan:
		return "拷问+计划模式（/grill off · /plan off 退出）", "fuchsia"
	case grill:
		return "拷问模式（/grill off 退出）", "yellow"
	case plan:
		return "计划模式（/plan off 退出）", "aqua"
	}
	return "正常编码模式", "green"
}

// startProjScroll 启动项目行滞动循环（仅路径超宽时需要）。
// 复用 spinnerLoop 的既有模式：独立 goroutine + QueueUpdateDraw 回事件循环重绘。
func (m *tuiModel) startProjScroll() {
	if m.projScrollOn.Swap(true) {
		return // 已在跑
	}
	go func() {
		t := time.NewTicker(400 * time.Millisecond)
		defer t.Stop()
		for range t.C {
			if !m.projScrollOn.Load() {
				return
			}
			m.projScrollTick.Add(1)
			// 只重绘项目行，不动整屏
			m.app.QueueUpdateDraw(func() { m.projBarDirect() })
		}
	}()
}

func (m *tuiModel) stopProjScroll() {
	m.projScrollOn.Store(false)
}

// refreshProjectInfo 同步采集项目信息（会跑 git 命令）。
//
// ⚠ 只允许在「事件循环尚未启动/已停止」时调用（如 newTuiModel 构造期）。
// 事件循环运行期间一律用 refreshProjectInfoAsync —— 在事件循环里跑外部命令是
// 「TUI 卡住、键盘全哑，但 WebUI 正常」这类事故的头号成因（见 runGit 注释）。
func (m *tuiModel) refreshProjectInfo() {
	wd, _ := os.Getwd()
	m.project = collectProjectInfo(wd)
}

// refreshProjectInfoAsync 在后台采集项目信息，采完回事件循环回填并重绘项目行。
//
// 调用点：每次任务结束（工作区可能因工具调用变脏）。此时正处在事件循环线程，
// 绝不能同步跑 git（网络盘/大仓库上 git status 可达数十秒 → 键盘全哑）。
// projRefreshPending 做合并：任务连续结束多次也只跑一趟。
func (m *tuiModel) refreshProjectInfoAsync() {
	if m.projRefreshPending.Swap(true) {
		return // 已有一次在跑，合并
	}
	go func() {
		wd, _ := os.Getwd()
		t0 := time.Now()
		info := collectProjectInfo(wd)
		// 慢采集留痕：下次再遇到「界面发涩/卡顿」能直接看出是不是 git 拖的。
		if d := time.Since(t0); d > 500*time.Millisecond {
			diag.Logf("tui", "项目信息采集耗时 %v（git 慢，状态栏可能短暂滞后）", d)
		}
		apply := func() {
			m.project = info
			m.projBarDirect()
		}
		// 事件循环没在跑（用户已退出/尚未启动）时 QueueUpdateDraw 会永久阻塞，
		// 此时直接回填即可（没有界面要刷）。
		if !m.running.Load() {
			apply()
			m.projRefreshPending.Store(false)
			return
		}
		m.app.QueueUpdateDraw(func() {
			apply()
			m.projRefreshPending.Store(false)
		})
	}()
}

// redactHome 把家目录前缀换成 ~，省一行宽度也更符合终端习惯。
func redactHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	return strings.ReplaceAll(p, home, "~")
}

// sameUsage 判断两个用量是否等同（用于流内 usage 分片入账与任务结束时补账的去重）。
// 值比较而非仅指针：同一 OpenAI 实例可能复用 lastUsage 对象指针（逐步覆盖）。
func sameUsage(a, b *agent.Usage) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.PromptTokens == b.PromptTokens &&
		a.CompletionTokens == b.CompletionTokens &&
		a.TotalTokens == b.TotalTokens &&
		a.CachedTokens == b.CachedTokens
}

// recentUserMessages 返回输入区 ↑/↓ 历史浏览用的条目（最新在前，与 histIdx=0 表示
// 「最新一条」的语义对齐）。
//
// 数据源优先 m.inputHistory —— 它记录了本会话**所有**提交过的输入，包括不进
// m.agent.Initial 的斜杠命令（/market、/model …）与 ! 本地命令，这样敲过的命令
// 也能按 ↑ 调回来重发。inputHistory 在 newTuiModel 里用会话历史的普通用户消息预填，
// 因此续接会话后旧消息同样可回溯。
//
// 未预填时（如单测直接构造 tuiModel）回退到从 m.agent.Initial 提取「普通用户消息」
// （role=user 且 Kind==""，排除工具结果/压缩摘要等内部消息）。
func (m *tuiModel) recentUserMessages() []string {
	out := make([]string, 0, len(m.inputHistory))
	if len(m.inputHistory) > 0 {
		out = append(out, m.inputHistory...)
	} else {
		for _, msg := range m.agent.Initial {
			if msg.Role == agent.RoleUser && msg.Kind == "" {
				out = append(out, msg.Content)
			}
		}
	}
	// 反转：最新在前
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// recordInput 把一次提交的原文记入 inputHistory（相邻重复不重复记），
// 供 ↑ 键调回，包括 / 斜杠命令与 ! 本地命令。
func (m *tuiModel) recordInput(s string) {
	if s == "" {
		return
	}
	if n := len(m.inputHistory); n > 0 && m.inputHistory[n-1] == s {
		return
	}
	m.inputHistory = append(m.inputHistory, s)
	// 防无限增长：只保留最近 500 条
	const maxHist = 500
	if len(m.inputHistory) > maxHist {
		m.inputHistory = append([]string(nil), m.inputHistory[len(m.inputHistory)-maxHist:]...)
	}
}

// =============================================================================
// 从 goroutine 安全渲染（用 QueueUpdateDraw，但不会造成死锁）
// =============================================================================

// renderAll 从任意 goroutine 安全更新 UI。
//
// 走 queueRenderAsync 合并：任务运行期间钩子/流式/bash 输出可能每秒请求几十次
// 重绘，全量 renderAllDirect 每次都重建最近 30 条消息 + 状态栏。若不合并，
// 请求会排队堆积，用户按键（同样走事件循环）只能排在后面 → 输入框发涩。
// 合并安全：renderAllDirect 是全量重建，真正执行时读到的是最新状态。
func (m *tuiModel) renderAll() {
	m.queueRenderAsync()
}

// queueRenderAsync 请求一次聊天区全量重绘；已有一次排队时直接返回（合并）。
func (m *tuiModel) queueRenderAsync() {
	if m.renderPending.Swap(true) {
		return
	}
	m.app.QueueUpdateDraw(func() {
		m.renderPending.Store(false)
		m.renderAllDirect()
	})
}

// updateStatusBar 从任意 goroutine 安全更新状态栏
func (m *tuiModel) updateStatusBar() {
	m.app.QueueUpdateDraw(func() {
		m.statusBarDirect()
	})
}

// =============================================================================
// 添加消息（事件循环内调用直接版，goroutine 调用 QueueUpdate 版）
// =============================================================================

// addChatLine 添加消息并渲染（仅从事件循环调用）
func (m *tuiModel) addChatLine(line chatLine) {
	m.lines = append(m.lines, line)
	m.renderAllDirect()
}

// addChatLineAsync 从 goroutine 安全添加消息
func (m *tuiModel) addChatLineAsync(line chatLine) {
	m.lines = append(m.lines, line)
	m.renderAll()
}

// cancelCurrentTask 真正取消当前任务（ESC 确认不是终端泄漏序列后调用）。
// 可能在事件循环内（确认 ESC 的按键分支）或定时器 goroutine（挂起超时）中调用。
func (m *tuiModel) cancelCurrentTask() {
	if !m.loading {
		return
	}
	diag.Logf("tui", "ESC 确认 → 取消任务")
	// 真正请求中止 agent 循环：循环在下一个检查点停止并返回 ErrAborted。
	// 此前这里只做了 setLoading(false) + 打印提示，从未调用 Abort()，
	// 导致 agent 在后台继续跑，工具调用/流式输出继续刷屏（任务实际未取消）。
	m.agent.Abort()
	m.canceling.Store(true) // 阻止新任务启动，直到旧任务 goroutine 真正退出
	m.setLoading(false)
	m.addChatLine(chatLine{role: "err", content: "任务已取消（当前步骤结束后停止）", ts: time.Now()})
}

// stopCurrentTask 处理 /stop（/abort）命令：停止当前任务，语义与 ESC 相同，
// 但不需要两段式确认，且在没有任务运行时给出明确提示（而非静默）。
// 与 ESC 的区别：额外清空「待注入的纠正消息」和「排队消息」——用户既然要求停止，
// 这些消息不应在本轮结束后又被自动补发（否则「停止」之后任务自己又跑起来）。
func (m *tuiModel) stopCurrentTask() {
	if !m.loading && !m.canceling.Load() {
		m.addChatLine(chatLine{role: "err", content: "当前没有正在运行的任务", ts: time.Now()})
		m.renderAllDirect()
		return
	}
	diag.Logf("tui", "/stop → 取消任务")
	m.agent.Abort()
	m.agent.ClearSteer()
	dropped := 0
	if len(m.queue) > 0 {
		dropped = len(m.queue)
		m.queue = nil
		m.renderQueue()
	}
	if m.loading {
		m.canceling.Store(true) // 阻止新任务启动，直到旧任务 goroutine 真正退出
		m.setLoading(false)
	}
	msg := "⏹ 任务已停止（当前步骤结束后退出）"
	if dropped > 0 {
		msg += fmt.Sprintf("，已丢弃 %d 条排队消息", dropped)
	}
	m.addChatLine(chatLine{role: "err", content: msg, ts: time.Now()})
}

// setLoading 设置加载状态（仅从事件循环调用）。loading 变化联动 spinner 启停。
func (m *tuiModel) setLoading(loading bool) {
	m.loading = loading
	if loading {
		m.startSpinner()
	} else {
		m.stopSpinner()
		// 任务结束：工具可能改动了工作区，刷新项目行的 ✱改动 计数（异步，勿阻塞事件循环）
		m.refreshProjectInfoAsync()
	}
	m.renderAllDirect()
}

// startSpinner 启动等待指示（仅从事件循环调用）。重复调用安全（已在跑则仅重置计时）。
func (m *tuiModel) startSpinner() {
	m.spinnerSet.Store(time.Now().UnixNano())
	if m.spinnerOn.Swap(true) {
		return // 循环已在运行
	}
	go m.spinnerLoop()
}

// stopSpinner 停止等待指示（仅从事件循环调用）。
func (m *tuiModel) stopSpinner() {
	m.spinnerOn.Store(false)
}

// spinnerLoop spinner 动画循环：每 100ms 换一帧，每 4s 轮换一条宣传语。
// 仅在 loading 且未进入流式回复时刷新状态栏（流式后由「▲ 回复中」接管）。
func (m *tuiModel) spinnerLoop() {
	i := 0
	lineStart := time.Now()
	for m.spinnerOn.Load() {
		m.spinnerIdx.Store(int32(i % len(spinnerFrames)))
		if time.Since(lineStart) >= 4*time.Second {
			lineStart = time.Now()
			m.spinnerLine.Add(1)
		}
		i++
		// 已有一次全量重绘排队时不重复排：那次重绘会连同状态栏一起刷新，
		// 避免 spinner 与流式/bash 输出争抢事件循环（任务运行期间输入框发涩的成因之一）。
		if !m.renderPending.Load() {
			m.app.QueueUpdateDraw(func() {
				if m.loading {
					m.statusBarDirect()
				}
			})
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// renderQueue 渲染排队消息列表（仅从事件循环调用）。
// queueView 初始注册为 0 高度（不可见）；队列非空时用 ResizeItem 动态分配高度。
// 旧 bug：AddItem(queueView, 0, 0) 的 fixedSize=0+proportion=0 恒为 0 高度，排队永远不可见。
func (m *tuiModel) renderQueue() {
	if len(m.queue) == 0 {
		m.queueView.SetText("")
		m.flex.ResizeItem(m.queueView, 0, 0) // 隐藏：0 高度
		m.queueVisible = false
		return
	}
	var sb strings.Builder
	sb.WriteString(sgrColor("yellow", fmt.Sprintf("排队 (%d条)  Alt+↑ 取回：", len(m.queue))))
	shown := 0
	for i, q := range m.queue {
		if shown >= 7 {
			sb.WriteString("\n")
			sb.WriteString(sgrColor("yellow", fmt.Sprintf("... 还有 %d 条", len(m.queue)-i)))
			break
		}
		// 截断长消息，每行最多 60 字符
		content := q
		if len(content) > 60 {
			content = content[:57] + "..."
		}
		sb.WriteString("\n")
		sb.WriteString(sgrColor("yellow", fmt.Sprintf("%d: %s", i+1, tview.Escape(content))))
		shown++
	}
	m.queueView.SetText(sb.String()).SetDynamicColors(true)
	// 固定高度：标题 + 最多 7 条（含省略行），防止队列内容挤压聊天区
	h := len(m.queue) + 1
	if h > 8 {
		h = 8
	}
	m.flex.ResizeItem(m.queueView, h, 0)
	m.queueVisible = true
}

// renderTodos 渲染待办清单（仅从事件循环调用）。
// 显示在输入框上方（autoComplete 之下），有未完成待办时出现，全部完成或无待办时隐藏。
// 状态来自 builtins 包内的 pi 式 todo 全局状态，todo 工具每次 add/toggle/clear 后调用本函数刷新。
func (m *tuiModel) renderTodos() {
	if m.todoView == nil || m.flex == nil {
		return
	}
	todos := builtins.PiTodoList()
	// 只展示未完成项；没有未完成项就不占用屏幕（用户随时可 /todos 看全量）
	var pending []builtins.PiTodo
	for _, t := range todos {
		if !t.Done {
			pending = append(pending, t)
		}
	}
	if len(pending) == 0 {
		m.todoView.SetText("")
		m.flex.ResizeItem(m.todoView, 0, 0)
		m.todoVisible = false
		return
	}
	var sb strings.Builder
	sb.WriteString(sgrColor("fuchsia", fmt.Sprintf("待办 (%d项未完成)  /todos 查看全部：", len(pending))))
	body := 0
	for i, t := range pending {
		if i >= 5 {
			sb.WriteString("\n")
			sb.WriteString(sgrColor("fuchsia", fmt.Sprintf("... 还有 %d 项", len(pending)-i)))
			body++
			break
		}
		line := fmt.Sprintf("[ ] #%d %s", t.ID, t.Text)
		if r := []rune(line); len(r) > 60 {
			line = string(r[:57]) + "..."
		}
		sb.WriteString("\n")
		sb.WriteString(sgrColor("yellow", tview.Escape(line)))
		body++
	}
	m.todoView.SetText(sb.String()).SetDynamicColors(true)
	m.flex.ResizeItem(m.todoView, body+1, 0) // 标题 1 行 + 正文
	m.todoVisible = true
}

// refreshTodosAsync 从任意 goroutine 安全刷新待办清单（todo 工具在 agent goroutine 中执行）。
func (m *tuiModel) refreshTodosAsync() {
	m.app.QueueUpdateDraw(func() {
		m.renderTodos()
	})
}

// setLoadingAsync 从 goroutine 安全设置加载状态（loading 赋值挪入事件循环回调，避免数据竞争）
func (m *tuiModel) setLoadingAsync(loading bool) {
	m.app.QueueUpdateDraw(func() {
		m.loading = loading
		if !loading {
			m.stopSpinner()
			// 任务结束：工具可能改动了工作区，刷新项目行的 ✱改动 计数（异步，勿阻塞事件循环）
			m.refreshProjectInfoAsync()
		}
		if !loading {
			// 任务收尾：整屏 Sync 一次。任务运行期间可能有过绕过 tcell 的输出
			// （第三方库 log、子进程、终端自身提示），它们的字在 tcell 眼里是
			// 「已画好的空格」，普通重绘永远盖不掉 → 表现为屏幕上残留文字。
			m.resyncScreen()
		} else {
			m.renderAllDirect()
		}
		// 任务结束后，如果有排队的消息则立即发送（在事件循环中安全）
		if !loading && len(m.queue) > 0 {
			q := m.queue[len(m.queue)-1]
			m.queue = m.queue[:len(m.queue)-1]
			m.renderQueue() // 队列条数已变，刷新列表/移除组件
			m.startTask(q)
		}
	})
}

func (m *tuiModel) startTask(input string) {
	// 持久化用户消息
	if len(m.lines) > 0 && m.store != nil && m.curSessionID() != "" {
		m.store.Append(m.curSessionID(), agent.Message{Role: agent.RoleUser, Content: input})
	}

	m.liveMu.Lock()
	evtCh := make(chan toolCallInfo, 20)
	m.evtCh = evtCh
	m.liveMu.Unlock()

	// 新任务开始：清掉上一个任务遗留的「Esc 待确认」状态，避免上一轮按过
	// 一次 Esc 就让本轮第一次 Esc 直接把任务杀掉（见 esc_guard.go 两段式取消）。
	m.escArmedAt = time.Time{}
	m.escPending = false
	m.escSeq++

	// 每次任务开始：复位流式状态（提取器、节流、实时统计；streamCountedUsage 清空
	// 是为了防止上个任务的 usage 指针被复用后误命中 sameUsage 去重而漏记本任务用量）
	m.streamMu.Lock()
	m.streamStep = -1
	m.streamActive = false
	m.extr.Reset()
	m.streamLastFlush = time.Now()
	m.streamFlushBusy = false
	m.streamStepStart = time.Time{}
	m.streamPromptEst = 0
	m.streamOutCJK = 0
	m.streamOutNonCJK = 0
	m.streamOutStart = time.Time{}
	m.streamPendingUsage = nil
	m.streamCountedUsage = nil
	m.streamMu.Unlock()

	// 挂载流式回调：LLM 逐 token 增量 → 增量提取（reply 的 text 字段）→ 节流刷新聊天区。
	// 每次任务重新挂载（闭包捕获本次提取器状态）；任务结束/被替换时由 goroutine 卸载。
	m.agent.OnLLMStream = func(step int, d agent.StreamDelta) {
		// 已请求中止：丢弃后续流式渲染（agent 循环将在下一个检查点退出）
		if m.agent.Aborted() {
			return
		}
		m.streamMu.Lock()
		if step != m.streamStep {
			// 新步骤（新一轮 LLM 调用）：重置提取器与实时统计
			m.streamStep = step
			m.streamActive = true
			m.extr.Reset()
			m.streamStepStart = time.Now()
			m.streamPromptEst = d.PromptEst
			m.streamOutCJK = 0
			m.streamOutNonCJK = 0
			m.streamOutStart = time.Time{} // 待首个输出分片到时再计时
		}
		// 输出 token 估算累计：Thinking 与 Content 都是模型实际输出（均计费），
		// 用与 EstimateTokens 同口径的增量计数器（CJK 按字符、其他按 4 字符/token），
		// 避免每个分片对全量内容重新扫一遍。
		for _, seg := range []string{d.Thinking, d.Content} {
			if seg == "" {
				continue
			}
			if m.streamOutStart.IsZero() {
				m.streamOutStart = time.Now()
			}
			for _, r := range seg {
				if r >= 0x4E00 && r <= 0x9FFF {
					m.streamOutCJK++
				} else {
					m.streamOutNonCJK++
				}
			}
		}
		if d.Usage != nil {
			// 流末尾精确用量（服务端随 usage chunk 下发）：排队待事件循环入账，
			// 并强制立刻刷新（usage 分片可能落在 60ms 节流窗口外，必须及时展示）。
			m.streamPendingUsage = d.Usage
			m.streamLastFlush = time.Time{}
		}
		if d.Content != "" {
			m.extr.Feed(d.Content)
		}
		// 节流（60ms）：避免每个 token 都触发一次全量渲染
		flush := !m.streamFlushBusy && time.Since(m.streamLastFlush) >= 60*time.Millisecond
		if flush {
			m.streamFlushBusy = true
			m.streamLastFlush = time.Now()
			m.streamMu.Unlock()
			m.flushStream()
			return
		}
		m.streamMu.Unlock()
	}

	m.setLoading(true)
	m.stats.RequestStartTime = time.Now()
	// bash 增量输出：注册回调 + 清空上轮残留（任务结束会注销）
	m.clearBashLive()
	m.setBashLive(true)
	m.addChatLine(chatLine{role: "user", content: input, ts: time.Now()})

	// 设置 ask_user_question 回调：阻塞等待用户在聊天区回答（通过 askPending channel 传递）。
	// 注意必须走 builtins.SetAskUser——工具读的是 builtins 包内的回调，
	// 只设 m.agent.AskUser 会让工具永远走「无交互界面」降级分支。
	// 计划审批（exit_plan_mode）同形复用同一机制，否则会静默 approve。
	m.askMu.Lock()
	m.askPending = nil
	m.askMu.Unlock()
	builtins.SetAskUser(m.askViaChat)
	// 权限门禁确认（GAP-S2）：与 ask_user_question 同一弹窗通路（gate 内已串行化）
	if m.agent.Permission != nil {
		m.agent.Permission.SetAskUser(m.askViaChat)
	}
	agent.SetPlanAskUser(m.askViaChat)

	// 工具交换收集：每次工具执行后记录，任务结束时持久化到会话文件 + Initial。
	// 会话恢复后模型能看到之前试过什么（修复“工具调用过程不落盘”的黑盒问题）。
	m.liveMu.Lock()
	m.toolLog = nil
	m.liveMu.Unlock()
	m.agent.OnToolExchange = func(tool, args, callID, reply, reason, out string, err error) {
		msgs := agent.ToolExchangeMessagesWith(callID, reply, tool, args, reason, out, err)
		m.liveMu.Lock()
		m.toolLog = append(m.toolLog, msgs...)
		m.liveMu.Unlock()
	}

	// 压缩落盘 + 可见提示：压缩会摘要掉会话文件里的历史消息，必须写一条
	// compaction 记录（否则退出续接时又把全量历史读回来，白压一遍）；
	// 同时提示用户——此前压缩完全静默，用户只看得到「上下文: 102%」不掉，误以为没压缩。
	m.agent.OnCompact = func(summary string, dropped, tokensBefore int) {
		if id := m.curSessionID(); id != "" && m.store != nil {
			if err := m.store.AppendCompaction(id, summary, dropped, tokensBefore); err != nil {
				diag.Logf("tui", "压缩记录落盘失败: %v", err)
			}
		}
		m.addChatLineAsync(chatLine{
			role: "system",
			content: fmt.Sprintf("✂ 上下文已压缩：摘要掉 %d 条历史消息（压缩前约 %d tokens）。本轮后续请求与状态栏按压缩后的上下文计算。",
				dropped, tokensBefore),
			ts: time.Now(),
		})
	}

	// 输出截断提示：finish_reason=length 时回答被 max_tokens 砍断，看着完整实则残缺。
	// 不提示的话用户不知道还需要说「继续」。走 err role：红色，与普通系统消息区分。
	m.agent.OnTruncated = func(step int) {
		_ = step // 仅需告知用户；步号已在 diag 日志里（notifyTruncated）
		m.addChatLineAsync(chatLine{
			role:    "err",
			content: "回答被输出长度上限（max_tokens）截断，内容不完整。可输入「继续」让模型接着做，或用 /config max_tokens 调大上限。",
			ts:      time.Now(),
		})
	}

	go func() {
		// 任务 goroutine 退出时解除“取消中”状态（新任务可安全启动，不会再干扰本任务）
		defer m.canceling.Store(false)
		// panic 兜底：TUI 里 panic 会先让 tview 恢复屏幕再抛出，终端上看不出发生了什么
		// （表现为“任务突然中止”）。这里落盘完整堆栈，便于事后定位。
		defer func() {
			if p := recover(); p != nil {
				diag.Logf("panic", "agent 任务 goroutine panic: %v\n%s", p, debug.Stack())
				panic(p)
			}
		}()
		diag.Logf("agent", "run start: %q (input=%d chars)", truncateInput(input, 80), len(input))
		reply, err := m.agent.Run(input)

		// 任务结束：卸载流式回调、停止流式渲染，并强制刷新一次补上尾部增量；
		// 实时统计字段一并清零（streamCountedUsage 保留——下方 AddUsage 去重时仍需比对）
		m.streamMu.Lock()
		m.streamActive = false
		m.agent.OnLLMStream = nil
		m.streamStepStart = time.Time{}
		m.streamPromptEst = 0
		m.streamOutCJK = 0
		m.streamOutNonCJK = 0
		m.streamOutStart = time.Time{}
		m.streamPendingUsage = nil
		m.streamMu.Unlock()
		m.app.QueueUpdateDraw(func() {
			m.renderAllDirect()
			if !m.userScrolledUp {
				m.textView.ScrollToEnd()
			}
		})
		// 任务结束：注销 bash 增量回调（实时块不再显示）
		m.setBashLive(false)

		// 任务有效性检查：若用户已取消并发出新任务（evtCh 被替换），丢弃本次结果
		m.liveMu.Lock()
		mine := m.evtCh == evtCh
		if mine {
			m.evtCh = nil
		}
		exchanges := m.toolLog
		m.toolLog = nil
		m.liveMu.Unlock()
		m.agent.OnToolExchange = nil
		m.agent.OnTruncated = nil
		if !mine {
			return
		}

		// 未被当前循环消费的 steer（任务在 loop 吞掉纠正消息前就已结束）：抽出尾部未消费的
		// steer 用户消息，作为新的独立任务补发（经 setLoadingAsync(false) 的 queue 回调），
		// 避免用户刚发的纠正被静默丢弃。已消费的 steer 已进 toolLog，会按序持久化。
		if m.agent.PendingSteer() {
			var leftover string
			// 收尾用：把尾部属于「steer 用户消息」（纯 RoleUser、非工具结果）的那几条抽出来
			cut := len(exchanges)
			for cut > 0 {
				lastMsg := exchanges[cut-1]
				if lastMsg.Role == agent.RoleUser && lastMsg.Kind == "" {
					leftover = lastMsg.Content
					cut--
					break
				}
				break
			}
			if leftover != "" {
				exchanges = exchanges[:cut]
				// 在事件循环中入队，让 setLoadingAsync(false) 的 queue 回调启动补发任务
				m.app.QueueUpdateDraw(func() {
					m.queue = append(m.queue, leftover)
					m.renderQueue()
				})
			}
		}

		// 工具交换历史落盘：会话文件（Initial 的追加在下方 user 之后，保持对话顺序）
		for _, msg := range exchanges {
			if m.store != nil && m.curSessionID() != "" {
				_ = m.store.Append(m.curSessionID(), msg)
			}
		}

		elapsed := time.Since(m.stats.RequestStartTime)

		// 精确用量入账：若最后一轮调用的 usage 已在流内分片入账（流内 usage 到达时 AddUsage），
		// 这里跳过累计避免重复计数；其余情况（服务端不下发流内 usage）仍按旧路径补一次。
		if ut, ok := m.agent.LLM.(interface{ LastUsage() *agent.Usage }); ok {
			if u := ut.LastUsage(); u != nil {
				m.streamMu.Lock()
				counted := m.streamCountedUsage
				m.streamMu.Unlock()
				if !sameUsage(counted, u) {
					if notice := m.recordUsage(u, elapsed); notice != "" {
						m.addChatLineAsync(chatLine{role: "err", content: notice, ts: time.Now()})
					}
				}
			}
		}
		if ut, ok := m.agent.LLM.(interface{ ThinkingEnabled() string }); ok {
			m.stats.ThinkingLevel = ut.ThinkingEnabled()
		}
		prevModel := m.stats.ModelName
		m.stats.ModelName = m.agent.Model()
		if prevModel != "" && prevModel != m.agent.Model() {
			m.stats.ResetModelStats()
		}

		// 无论成功与否，都追加本次 user 消息到初始历史（供下次 Run 继承）
		m.agent.Initial = append(m.agent.Initial, agent.Message{Role: agent.RoleUser, Content: input})
		// 工具交换追加到 Initial（user 之后、reply 之前，与循环内消息顺序一致；
		// 会话恢复后模型能看到之前试过什么，不再重复无效尝试）
		for _, msg := range exchanges {
			m.agent.Initial = append(m.agent.Initial, msg)
		}

		if err != nil {
			if errors.Is(err, agent.ErrAborted) {
				// 用户已通过 ESC 主动取消：不重复报错（ESC 时已提示过），只做收尾
				log.Printf("任务已被用户取消")
				diag.Logf("agent", "run end: aborted by user")
			} else {
				diag.Logf("agent", "run end: err=%v", err)
				m.addChatLineAsync(chatLine{role: "err", content: err.Error(), ts: time.Now()})
			}
		} else {
			diag.Logf("agent", "run end: ok (reply=%d chars)", len(reply))
			m.addChatLineAsync(chatLine{role: "bot", content: reply, ts: time.Now()})
			if m.store != nil && m.curSessionID() != "" {
				m.store.Append(m.curSessionID(), agent.Message{Role: agent.RoleAssistant, Content: reply})
			}
			// 追加 bot 回复到初始历史（工具调用/结果不追加，它们是内部实现细节）
			m.agent.Initial = append(m.agent.Initial, agent.Message{Role: agent.RoleAssistant, Content: reply})
		}

		m.setLoadingAsync(false)
		// queue 在 setLoadingAsync 的 QueueUpdateDraw 回调中处理
	}()
}

// flushStream 流式刷新：把当前提取到的回复文本快照送到事件循环渲染。
// 从流式回调 goroutine 调用；通过 QueueUpdateDraw 在事件循环中安全更新 TUI。
func (m *tuiModel) flushStream() {
	m.app.QueueUpdateDraw(func() {
		m.streamMu.Lock()
		active := m.streamActive && m.extr.Replying()
		text := m.extr.Text()
		usage := m.streamPendingUsage
		m.streamPendingUsage = nil
		outStart := m.streamOutStart
		stepStart := m.streamStepStart
		m.streamFlushBusy = false
		m.streamMu.Unlock()

		if usage != nil {
			// 流内精确用量（服务端在流末尾下发）：在事件循环内入账——
			// 累计 tokens / 缓存命中率 / 本轮速度立即变为精确值，无需等整次任务结束。
			start := outStart
			if start.IsZero() {
				start = stepStart
			}
			var dur time.Duration
			if !start.IsZero() {
				dur = time.Since(start)
			}
			notice := m.recordUsage(usage, dur)
			if notice != "" {
				// 在事件循环内，可直接写入聊天区
				m.lines = append(m.lines, chatLine{role: "err", content: notice, ts: time.Now()})
			}
		}

		// 拷贝模式：不覆盖拷贝视图（否则选择高亮/拷贝位置被流式重绘打乱）。
		// 流式内容仍在后台正常累积（text 持续写入），退出拷贝模式后一次补全。
		if m.copyMode {
			m.statusBarDirect() // 拷贝模式仍刷新状态栏（tokens/上下文/缓存实时可见）
			return
		}
		if !active || text == "" {
			// 思考阶段/工具决策中尚无可见文本：状态栏也要实时更新（本步 in/out 估算、tok/s）
			m.statusBarDirect()
			return
		}
		m.renderAllDirect()
		if !m.userScrolledUp {
			m.textView.ScrollToEnd()
		}
	})
}

// =============================================================================
// 构造
// =============================================================================

func newTuiModel(a *agent.Agent, st *session.Store, sid string, titleCache *session.TitleCache) *tuiModel {
	m := &tuiModel{
		agent:     a,
		store:     st,
		sessionID: sid,
		userColor: "white",
		aiColor:   "green",
		startedAt: time.Now(),
		lines: []chatLine{
			{role: "system", content: banner(), ts: time.Now()},
		},
		stats:        tuiStats{ModelName: a.Model()},
		clip:         newClipboard(),
		copyMode:     false,
		pasteGuard:   pasteGuardEnabledFor(os.Getenv),
		pasteBurst:   pasteBurstEnabled(),
		escConfirm:   escConfirmEnabled(),
		escSeqDecode: escSeqDecodeEnabled(),
		renderer: func() *glamour.TermRenderer {
			r, _ := glamour.NewTermRenderer(
				glamour.WithAutoStyle(),
				// 不用 WithWordWrap：glamour 会把 \n 替换成空格+\n，剥除 ANSI 后
				// 这些字面量 \n 会原样显示。改由 tview 根据终端宽度自动换行。
			)
			return r
		}(),
	}
	// 项目行初值：工作目录 + git 分支 + 改动计数（仅启动时跑一次 git）
	m.refreshProjectInfo()
	// 从配置加载颜色设置
	if cfg, err := config.Load(config.DefaultPath()); err == nil {
		if cfg.UserColor != "" {
			m.userColor = cfg.UserColor
		}
		if cfg.AiColor != "" {
			m.aiColor = cfg.AiColor
		}
		if cfg.CacheMissNotice != nil && *cfg.CacheMissNotice {
			m.cacheMissEnabled.Store(true)
			agent.SetCacheMissNoticeEnabled(true) // 同步全局开关（供 server 侧共用）
		}
	}
	// 用会话历史里的普通用户消息预填输入历史，保证续接会话后 ↑ 仍能回溯旧提问
	for _, msg := range a.Initial {
		if msg.Role == agent.RoleUser && msg.Kind == "" {
			m.recordInput(msg.Content)
		}
	}
	// 若有加载的历史消息，渲染到聊天区
	if len(a.Initial) > 0 {
		for _, msg := range a.Initial {
			// 会话中的工具交换消息渲染为工具行（而非 user/bot 长文本）
			switch msg.Kind {
			case agent.KindToolCall:
				// 会话恢复：若该工具调用前模型说了说明文字（reason），先渲染为一条 AI 消息
				if reason := toolCallReason(msg.Content); reason != "" {
					m.lines = append(m.lines, chatLine{role: "bot", content: reason, ts: time.Now()})
				}
				m.lines = append(m.lines, chatLine{role: "tool", content: "🔄 " + msg.ToolName + "(" + truncateArgs(msg.ToolArgs) + ")", ts: time.Now()})
				continue
			case agent.KindToolResult:
				result := builtins.StripTodoMarker(strings.TrimPrefix(msg.Content, "工具结果: "))
				result = strings.TrimSpace(result)
				if parsed, ok := extractToolOutput(result); ok {
					result = parsed
				}
				result = collapseToolResult(result)
				m.lines = append(m.lines, chatLine{role: "tool", content: "→ " + result, ts: time.Now()})
				continue
			}
			role := "bot"
			if msg.Role == agent.RoleUser {
				role = "user"
			}
			m.lines = append(m.lines, chatLine{role: role, content: msg.Content, ts: time.Now()})
		}
	}

	// 文本视图（聊天区，可滚动）
	m.textView = tview.NewTextView().
		SetDynamicColors(true).
		SetScrollable(true).
		SetWordWrap(true)
	// 不画边框（SetBorder(false)）：左右竖线会在终端按住 Shift 多行选择复制时被一并选中，
	// 干扰复制内容（垂直滚动仍需固定的 chat 区与输入框分隔由 banner/内容自身完成）。
	// 保留滚动能力；标题「开阳 Mizar」已由首行 system banner 呈现，无需边框标题。

	// 输入框（多行 textarea，仿"派"的编辑器形态：支持多行输入，Enter 发送，Alt+Enter 换行）
	m.inputField = tview.NewTextArea().
		SetLabel("> ").
		SetPlaceholder("输入任务（Enter 发送，Alt+Enter 换行），/help 查看命令，/quit 退出")

	// 接上剪贴板桥接：Ctrl-Q 复制选中 / Ctrl-V 粘贴（内部缓冲 + OSC52 + X11 本地）
	// tview 的 copy 回调签名是 func(string)，不接收 set 的返回值，这里包一层。
	m.inputField.SetClipboard(func(s string) { m.clip.set(s) }, m.clip.get)

	// 状态栏（无边框，flex 只用 fixedSize=1 不够放边框+内容）
	m.statusBar = tview.NewTextView().
		SetDynamicColors(true).
		SetRegions(false)

	// 项目行（状态栏第一行）：📁 目录 ⎇ 分支 ✱改动 │ 会话 xxx │ 已运行 12m
	// 与状态栏分开两个 TextView，是兔在拷贝模式/模型选择器那些临时提示
	// （直接 statusBar.SetText 覆盖整行）把项目信息冲掉。
	m.projBar = tview.NewTextView().
		SetDynamicColors(true).
		SetRegions(false)

	// 排队消息列表（显示在输入框上方，无边框）
	m.queueView = tview.NewTextView().
		SetDynamicColors(true).
		SetRegions(false)

	// 待办清单（显示在输入框上方，仅在有待办时出现）
	m.todoView = tview.NewTextView().
		SetDynamicColors(true).
		SetRegions(false).
		SetText("")

	// 自动提示条（显示在输入框上方，仅在输入 / 时出现）
	m.autoComplete = tview.NewTextView().
		SetDynamicColors(true).
		SetRegions(false).
		SetText("")

	// 布局：垂直排列（聊天区占满剩余空间 → 排队列表 → 自动提示 → 输入框 → 状态栏）
	// queueView 初始 0 高度隐藏；渲染队列时由 renderQueue → ResizeItem 动态调高。
	// 输入框固定 5 行高度（内容多时内部滚动），聊天区独占剩余空间
	m.flex = tview.NewFlex().
		SetDirection(tview.FlexRow).
		AddItem(m.textView, 0, 1, true).
		AddItem(m.queueView, 0, 0, false).
		AddItem(m.todoView, 0, 0, false).
		AddItem(m.autoComplete, 1, 0, false).
		AddItem(m.inputField, 5, 0, false).
		AddItem(m.projBar, 1, 0, false).
		AddItem(m.statusBar, 1, 0, false)

	// 应用
	m.app = tview.NewApplication()
	// 鼠标上报跟随运行期开关（/mouse 可切；MIZAR_MOUSE / config.mouse 设初值）。
	// tcell ≥ v2.13 在 Windows 上走 win32-input-mode + VT 解析，鼠标事件能正确还原；
	// 万一遇到会泄漏字符的老终端，esc_guard/esc_seq 会兜底吞掉泄漏序列。详见 platform_input.go。
	m.app.EnableMouse(MouseEnabled())
	// 让 /mouse 命令在 TUI 里能真正切换鼠标（Application.EnableMouse 是线程安全的）。
	// 这里不做重画：/mouse 走 DispatchAsync（goroutine）→ 完成后调用方已经用
	// QueueUpdateDraw 刷新界面；在这里再 QueueUpdate 一次反而可能死锁
	// （若调用方在事件循环线程内，QueueUpdate 会阻塞等待事件循环本身）。
	registerTUISetMouse(func(on bool) error {
		// 屏幕尚未装配时（Run 之前 / 单测）只记状态，别碰 Application：
		// tview 的 QueueUpdate 在事件循环未启动时会永久阻塞。
		if m.scr == nil {
			return nil
		}
		m.app.EnableMouse(on)
		return nil
	})
	m.app.EnablePaste(true) // 启用 bracketed paste：粘贴多行文本时作为整体处理（Unix 生效；Windows 由 pasteGuard 兜底）

	// 鼠标事件捕获：滚轮自己处理、左键自己拖选（见 selection.go）、右键粘贴。
	// 具体逻辑抽到 mouseCapture 里，便于单测（Shift 放行这条不变式必须锁住）。
	m.app.SetMouseCapture(m.mouseCapture)

	// 选区反色：画完再叠一层。不塞进 renderAllDirect 的文本里，是因为流式输出
	// 每 60ms 全量重建一次文本，塞进去会被反复冲掉；画后叠加最省事，
	// 也不干扰滚动/换行计算。
	m.app.SetAfterDrawFunc(func(screen tcell.Screen) {
		m.drawSelectionHighlight(screen)
	})

	// 全局按键捕获：Enter 发送、Alt+Enter 换行
	m.app.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		// 粘贴换行防护：Windows 无 bracketed paste，粘贴多行文本的换行会变成裸 Enter。
		// 记录按键时间，毫秒级连发的 Enter 视为粘贴换行 → 插入换行而非提交。
		// 注意：本函数返回 nil 表示事件被吞掉（InputCapture 语义），与 MouseCapture 相反。
		now := time.Now()
		defer func() { m.lastKeyAt = now }()
		// 有拖选选区时，Esc 只清选区（不取消任务、不退出其它界面）：
		// 与常见 GUI「按 Esc 取消选择」一致，也避免误按 Esc 就把正在跑的任务停掉。
		if event.Key() == tcell.KeyEsc && m.escClearsSelection() {
			return nil
		}
		// 原始 VT 序列解码（见 esc_seq.go）：把 ESC[D 这类逐字符到达的序列拼回
		// 真正的按键（方向键、Home/End、F 键、Alt+字符），并吞掉泄漏的鼠标序列。
		// 必须在所有按键逻辑之前——否则序列字符会被当成普通文本塞进输入框。
		// replacement 可能是「同一个事件」（未变换，例如 Alt+K），此时继续走下面
		// 的正常处理（滚动键、拷贝模式、输入框……）。
		if handled, replacement := m.escSeqKey(event, now); handled {
			if replacement == nil {
				return nil
			}
			event = replacement
		}
		// 伪 ESC / ConPTY 鼠标泄漏序列防护（见 esc_guard.go）：吞掉泄漏字符，
		// 挂起 Esc 待确认，确认不是泄漏后才真正取消任务。
		seq, guard := m.escGuardKey(event, now)
		switch guard {
		case escGuardConsumed:
			return nil
		case escGuardPendingEsc:
			m.scheduleEscConfirm(seq)
			return nil
		}
		// 粘贴突发合并（见 paste_burst.go）：Windows 没有 bracketed paste，粘贴的
		// 每个字符都是独立 KeyRune。若逐字写进输入框，每字都会触发 changedFunc
		// 的全文扫描 + 一次全屏重绘 → 观感「一个字一个字地蹦」。这里先攒批，
		// 空闲 30ms 后一次性 SetText（changedFunc 只跑一次），攒批期间跳过重绘。
		// 必须放在模型选择器/pasteGuard 之前：粘贴内容不该触发任何逐键逻辑。
		if m.pasteBurstKey(event, now) {
			return nil
		}
		// 模型选择器：接管 ↑↓ / j·k / Enter / Esc/q。
		// ⚠ 必须放在所有 Enter/↑↓ 处理之前：
		//   - Enter：选择器打开时输入框已被清空，若落到「发送」分支，
		//     submitInput("") 直接 return，既不确认也不关选择器
		//     （2026-10-16 实测：按回车后清单不消失）。
		//   - Enter：若先过 pasteGuard，连按回车会被当成粘贴换行插入 "\n"。
		//   - ↑↓：会被历史浏览先吃掉。
		if handled, ret := m.handleModelPickerKey(event); handled {
			return ret
		}
		if m.pasteGuard && event.Key() == tcell.KeyEnter && event.Modifiers()&tcell.ModAlt == 0 {
			if isPasteNewline(now, m.lastKeyAt) || isPasteNewline(now, m.lastNewlineAt) {
				m.lastNewlineAt = now
				m.numpadState = 0 // 小键盘序列不会含 Enter，顺带复位避免状态卡住
				cur := m.inputField.GetText()
				m.inputField.SetText(cur+"\n", true)
				return nil
			}
		}

		// 小键盘数字键状态机：\x1bOx → 数字
		// tcell 把 \x1bOx 拆成 Alt+O 事件 + 普通字母事件
		// 我们需要组合它们并映射为数字
		numpadMap := map[rune]rune{
			'q': '1', 'r': '2', 's': '3', 't': '4', 'u': '5',
			'v': '6', 'w': '7', 'x': '8', 'y': '9', 'p': '0',
		}
		switch m.numpadState {
		case 0: // 等待 Alt+O
			if event.Key() == tcell.KeyRune && event.Rune() == 'O' && event.Modifiers()&tcell.ModAlt != 0 {
				m.numpadState = 1
				return nil
			}
		case 1: // 已收到 Alt+O，等待第二个字符
			m.numpadState = 0
			if digit, ok := numpadMap[event.Rune()]; ok {
				// 替换为普通数字事件
				return tcell.NewEventKey(tcell.KeyRune, digit, tcell.ModNone)
			}
			// 不是小键盘序列，正常处理
		}

		// Enter 发送时退出历史浏览模式
		if event.Key() == tcell.KeyEnter && event.Modifiers()&tcell.ModAlt == 0 {
			m.histIdx = -1
			m.histSnapshot = ""
			send := m.inputField.GetText()
			m.inputField.SetText("", true)
			m.submitInput(send)
			return nil
		}
		if event.Key() == tcell.KeyCtrlT {
			if toggle, ok := m.agent.LLM.(interface{ ToggleThinking() string }); ok {
				newLevel := toggle.ToggleThinking()
				m.stats.ThinkingLevel = newLevel
				// 持久化到 config.json，避免每次启动都回到默认 auto
				if cfg, err := config.LoadForWrite(config.DefaultPath()); err == nil {
					cfg.ThinkingLevel = newLevel
					if err := config.Save(config.DefaultPath(), cfg); err != nil {
						log.Printf("Ctrl+T 思考等级持久化失败: %v", err)
					}
				}
				m.addChatLine(chatLine{role: "err", content: "思考等级已切换: " + newLevel, ts: time.Now()})
			}
			return nil
		}
		// 注：任务运行中的 Esc（取消任务）已由本函数最前面的 escGuardKey 接管——
		// 它会先挂起 escJunkWindow 确认不是 ConPTY 泄漏的鼠标序列，再真正取消。
		// Ctrl+L：强制整屏重画（Sync），清掉任何被外部写入的残留文字。
		// 终端标准语义就是「清屏重绘」，这里映射成 tcell 的 Sync + 全量渲染。
		if event.Key() == tcell.KeyCtrlL {
			m.addChatLine(chatLine{role: "err", content: "✓ 已强制重绘整屏", ts: time.Now()})
			if tuiRequestResync != nil {
				tuiRequestResync()
			}
			return nil
		}
		// Ctrl+C 不退出：清空输入框并退出历史浏览
		if event.Key() == tcell.KeyCtrlC {
			m.histIdx = -1
			m.histSnapshot = ""
			m.inputField.SetText("", true)
			return nil
		}
		// Ctrl+Q：统一复制快捷键。
		//  - 输入框有选区 → 复制输入框选中文字
		//  - 否则若焦点不在输入框（或无选区）且聊天区在视口内 → 复制最近一条 AI 回复
		//    （聊天区无 tview 自带选区语义，退化为「一键复制最近回复」，与 Alt+L 同路径）
		if event.Key() == tcell.KeyCtrlQ {
			if copyInputSelectionToClipboard(m.inputField, m.clip) {
				return nil
			}
			m.copyLastReply()
			return nil
		}
		// 历史消息浏览：↑ 上一条，↓ 下一条（仅普通用户消息：排除工具结果/压缩摘要等内部消息）
		// 拷贝模式下 ↑/↓ 交给 copyMove，不触发历史浏览
		if !m.copyMode && event.Key() == tcell.KeyUp && event.Modifiers()&tcell.ModAlt == 0 && !m.loading {
			if m.histIdx == -1 {
				// 首次按↑：保存当前输入快照，从最新历史开始
				m.histSnapshot = m.inputField.GetText()
				m.histIdx = 0
			} else {
				m.histIdx++
			}
			userMsgs := m.recentUserMessages()
			if m.histIdx < len(userMsgs) {
				m.inputField.SetText(userMsgs[m.histIdx], true)
				m.renderAllDirect()
			} else {
				// 超出范围：回到最新
				m.histIdx = 0
				if len(userMsgs) > 0 {
					m.inputField.SetText(userMsgs[0], true)
				}
			}
			return nil
		}
		if !m.copyMode && event.Key() == tcell.KeyDown && event.Modifiers()&tcell.ModAlt == 0 && m.histIdx != -1 && !m.loading {
			m.histIdx--
			if m.histIdx < 0 {
				// 回到当前输入
				m.histIdx = -1
				m.inputField.SetText(m.histSnapshot, true)
			} else {
				userMsgs := m.recentUserMessages()
				if m.histIdx < len(userMsgs) {
					m.inputField.SetText(userMsgs[m.histIdx], true)
				}
			}
			m.renderAllDirect()
			return nil
		}
		// Alt+↑ 取回最后一条排队消息
		if event.Key() == tcell.KeyUp && event.Modifiers()&tcell.ModAlt != 0 && len(m.queue) > 0 {
			last := m.queue[len(m.queue)-1]
			m.queue = m.queue[:len(m.queue)-1]
			m.inputField.SetText(last, true)
			m.renderAllDirect()
			m.renderQueue()
			return nil
		}
		// vim 风格滚动聊天历史（统一走 scrollChat）
		//   Ctrl+U / Ctrl+Y / Alt+K  上滚 10 行
		//   Ctrl+D / Alt+J           下滚 10 行
		//   Alt+G / Alt+Shift+G      跳到顶部 / 底部（Shift+G 即大写 G）
		// 为什么不做裸 gg：g 是常用字母，吞掉首个 g 会让「git/google…」少一个键，
		// 而不吞又无法区分 gg 与普通文本，得不偿失，改用无歧义的 Alt+G。
		if event.Key() == tcell.KeyCtrlU || event.Key() == tcell.KeyCtrlY {
			m.scrollChat(-10)
			return nil
		}
		if event.Key() == tcell.KeyCtrlD {
			m.scrollChat(10)
			return nil
		}
		if event.Key() == tcell.KeyRune && event.Modifiers()&tcell.ModAlt != 0 {
			switch event.Rune() {
			case 'k':
				m.scrollChat(-10)
				return nil
			case 'j':
				m.scrollChat(10)
				return nil
			case 'g':
				m.scrollChat(-1 << 20)
				return nil
			case 'G':
				m.scrollChat(1 << 20)
				return nil
			}
		}

		// PgUp/PgDn 滚动聊天历史
		if event.Key() == tcell.KeyPgUp {
			m.scrollChat(-10)
			return nil
		}
		if event.Key() == tcell.KeyPgDn {
			m.scrollChat(10)
			return nil
		}
		// ---- 拷贝模式与剪贴板快捷键（Alt 系，避免与输入文本冲突） ----
		// Alt+L：一键复制最近一条 AI 回复到剪贴板
		if event.Key() == tcell.KeyRune && event.Rune() == 'l' && event.Modifiers()&tcell.ModAlt != 0 {
			m.copyLastReply()
			return nil
		}
		// Alt+C：进入/退出拷贝模式（任意区域选择复制，暂停流式自动滚动避免闪烁）
		if event.Key() == tcell.KeyRune && event.Rune() == 'c' && event.Modifiers()&tcell.ModAlt != 0 {
			if m.copyMode {
				m.exitCopyMode()
			} else {
				m.enterCopyMode()
			}
			return nil
		}
		// Shift+Insert：粘贴（部分终端把它映射为 paste 键，这里并入剪贴板桥接）
		if event.Key() == tcell.KeyInsert && event.Modifiers()&tcell.ModShift != 0 {
			text := m.clip.get()
			if text != "" {
				cur := m.inputField.GetText()
				m.inputField.SetText(cur+text, true)
			}
			return nil
		}

		// 拷贝模式：接管方向键 / 选择 / 复制 / 退出
		if m.copyMode {
			switch {
			case event.Key() == tcell.KeyRune && event.Rune() == 'q',
				event.Key() == tcell.KeyEsc:
				m.exitCopyMode()
			case event.Key() == tcell.KeyRune && (event.Rune() == 'v' || event.Rune() == ' '):
				// 逐行标记：当前行入选/出选（支持跳行选）
				m.copyStartMark()
			case event.Key() == tcell.KeyRune && event.Rune() == 'r':
				// 范围选区：以当前行为锚点，↑↓ 扩展
				m.copyStartRange()
			case event.Key() == tcell.KeyRune && event.Rune() == 'y':
				m.copySelectionToClipboard()
			case event.Key() == tcell.KeyUp:
				m.copyMove(-1)
			case event.Key() == tcell.KeyDown:
				m.copyMove(1)
			case event.Key() == tcell.KeyPgUp, event.Key() == tcell.KeyCtrlU:
				m.copyMove(-10)
			case event.Key() == tcell.KeyPgDn, event.Key() == tcell.KeyCtrlD:
				m.copyMove(10)
			case event.Key() == tcell.KeyEnd:
				m.copyMoveToEnd()
			default:
				return event
			}
			m.renderCopyMode()
			return nil
		}
		return event
	})

	// TextArea 的 finished 由 Tab/Esc 触发（Enter 发送走全局键盘捕获）
	m.inputField.SetFinishedFunc(func(key tcell.Key) {
		if key == tcell.KeyEsc {
			// ESC：收起提示条，保留已输入内容
			m.autoComplete.SetText("")
			m.autoCompleteList = nil
			return
		}
		if key != tcell.KeyTab {
			return
		}
		// Tab 键：自动补全命令或路径
		current := m.inputField.GetText()
		trimmed := strings.TrimSpace(current)
		// 命令补全
		if strings.HasPrefix(trimmed, "/") {
			fields := strings.Fields(trimmed)
			cmdName := strings.TrimPrefix(fields[0], "/")
			var matches []string
			for _, c := range m.agent.Commands.List() {
				if c.Name == cmdName {
					matches = append(matches, "/"+c.Name)
				} else if strings.HasPrefix(c.Name, cmdName) {
					matches = append(matches, "/"+c.Name)
				}
			}
			if len(matches) == 1 {
				// 唯一匹配：替换为完整命令
				prefix := ""
				if len(fields) > 1 {
					prefix = " " + fields[1]
				}
				m.inputField.SetText(matches[0]+prefix, true)
				m.renderAllDirect()
			} else if len(matches) > 1 {
				var sb strings.Builder
				sb.WriteString(sgrColor("yellow", "  匹配命令: "))
				for i, cm := range matches {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString(cm)
				}
				m.autoComplete.SetText(sb.String())
				m.autoCompleteList = matches
			} else {
				m.autoComplete.SetText("")
				m.autoCompleteList = nil
			}
			return
		}
		// @ 路径/工具/命令补全
		if atIdx := lastAtMentionIndex(current); atIdx >= 0 {
			// 收集工具名列表
			var toolNames []string
			for _, t := range m.agent.Plugins.Tools() {
				toolNames = append(toolNames, t.Name)
			}
			var cmdNames []string
			for _, c := range m.agent.Commands.List() {
				cmdNames = append(cmdNames, "/"+c.Name)
			}
			candidates := completeAtRaw(atAfterToken(current, atIdx), cmdNames, toolNames)
			if len(candidates) == 1 {
				// 唯一匹配：填入候选
				// 如果候选是纯路径（不含 @cmd:/@tool:/@file: 等分类前缀），保留 @ 后内容不变
				// 如果是分类前缀形式，则替换 @ 后的部分
				candidate := candidates[0]
				base := current[:atIdx+1]
				// 检查是否有分类前缀（如 @cmd:, @tool:, @file:, @read:, @dir:）
				if strings.Contains(candidate, ":") && !strings.HasPrefix(candidate, "/") {
					m.inputField.SetText(base+candidate, true)
				} else {
					// 纯路径：直接用路径替换 @ 后面的内容
					m.inputField.SetText(base+candidate, true)
				}
				m.renderAllDirect()
				return
			}
			// 多候选：优先补公共前缀（类似 bash tab）
			if len(candidates) > 1 {
				cp := commonPrefix(candidates)
				after := atAfterToken(current, atIdx)
				if cp != "" && len(cp) > len(after) {
					// 有更长公共前缀：直接补到输入框，并在提示条显示剩余候选
					base := current[:atIdx+1]
					m.inputField.SetText(base+cp, true)
					m.renderAllDirect()
					var sb strings.Builder
					sb.WriteString(sgrColor("yellow", "  候选: "))
					for i, c := range candidates {
						if i > 0 {
							sb.WriteString(", ")
						}
						sb.WriteString(c)
					}
					m.autoComplete.SetText(sb.String())
					m.autoCompleteList = candidates
					return
				}
			}
			// 无公共前缀可补：显示提示条
			var sb strings.Builder
			sb.WriteString(sgrColor("yellow", "  匹配: "))
			for i, c := range candidates {
				if i > 0 {
					sb.WriteString(", ")
				}
				sb.WriteString(c)
			}
			m.autoComplete.SetText(sb.String())
			m.autoCompleteList = candidates
			return
		}
		m.autoComplete.SetText("")
		m.autoCompleteList = nil
	})

	// 实时输入监听：输入 / 或 @ 时显示命令/路径提示条
	m.inputField.SetChangedFunc(func() {
		current := m.inputField.GetText()
		trimmed := strings.TrimSpace(current)
		if strings.HasPrefix(trimmed, "/") {
			fields := strings.Fields(trimmed)
			cmdName := strings.TrimPrefix(fields[0], "/")
			var matches []string
			for _, c := range m.agent.Commands.List() {
				if c.Name == cmdName {
					matches = append(matches, "/"+c.Name)
				} else if strings.HasPrefix(c.Name, cmdName) {
					matches = append(matches, "/"+c.Name)
				}
			}
			if len(matches) > 0 {
				var sb strings.Builder
				sb.WriteString(sgrColor("yellow", "  匹配命令: "))
				for i, cm := range matches {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString(cm)
				}
				m.autoComplete.SetText(sb.String())
			} else {
				m.autoComplete.SetText("")
			}
		} else if idx := lastAtMentionIndex(current); idx >= 0 {
			// @ 补全：仅在 @ 处于 token 边界时触发（否则粘贴密码也会弹候选）
			after := atAfterToken(current, idx)
			var toolNames []string
			for _, t := range m.agent.Plugins.Tools() {
				toolNames = append(toolNames, t.Name)
			}
			var cmdNames []string
			for _, c := range m.agent.Commands.List() {
				cmdNames = append(cmdNames, "/"+c.Name)
			}
			candidates := completeAtRaw(after, cmdNames, toolNames)
			if len(candidates) > 0 {
				var sb strings.Builder
				sb.WriteString(sgrColor("yellow", "  匹配: "))
				for i, c := range candidates {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString(c)
				}
				m.autoComplete.SetText(sb.String())
			} else {
				m.autoComplete.SetText("")
			}
		} else {
			m.autoComplete.SetText("")
		}
	})

	// 钩子只注册一次：从 m.evtCh 发送工具调用
	if a.Hooks != nil {
		a.Hooks.OnToolCall(func(ctx *agent.HookContext) error {
			// 已请求中止：不再渲染后续工具调用（循环将在下一个检查点退出）
			if m.agent.Aborted() {
				return nil
			}
			call := toolCallInfo{Tool: ctx.Tool, Args: truncateArgs(ctx.Args)}
			// 工具调用步：流式控制文本不显示——重置提取器、停止流式渲染（后续由工具行接替）
			m.streamMu.Lock()
			m.streamActive = false
			m.streamStep = -1
			// 若模型在调用工具前先说了一句说明文字，把它渲染为一条 AI 消息（让用户理解为何执行这些命令）
			intro := m.extr.ToolIntro()
			m.extr.Reset()
			m.streamMu.Unlock()
			if intro != "" {
				m.addChatLineAsync(chatLine{role: "bot", content: intro, ts: time.Now()})
			} else if ctx.Reason != "" {
				m.addChatLineAsync(chatLine{role: "bot", content: ctx.Reason, ts: time.Now()})
			}
			m.addChatLineAsync(chatLine{role: "tool", content: call.Tool + "(" + call.Args + ")", ts: time.Now()})
			return nil
		})
		a.Hooks.OnToolResult(func(ctx *agent.HookContext) error {
			// 已请求中止：不再渲染后续工具结果
			if m.agent.Aborted() {
				return nil
			}
			if ctx.Err != nil {
				m.addChatLineAsync(chatLine{role: "err", content: ctx.Tool + " 失败: " + ctx.Err.Error(), ts: time.Now()})
			} else if ctx.Result != "" {
				// todo 工具返回后刷新输入框上方的待办清单
				if ctx.Tool == "todo" {
					m.refreshTodosAsync()
				}
				// 工具结果：从 ToolResult JSON 中提取 output 字段，并折叠为单行缩略，避免长输出喧宾夺主
				result := builtins.StripTodoMarker(ctx.Result)
				result = strings.TrimSpace(result)
				if parsed, ok := extractToolOutput(result); ok {
					result = parsed
				}
				result = collapseToolResult(result)
				m.addChatLineAsync(chatLine{role: "tool", content: "→ " + result, ts: time.Now()})
			}
			return nil
		})
	}

	// 恢复会话后（SetTodosFromHistory 已在构造前回放）立即按当前状态显示待办清单
	m.renderTodos()

	return m
}

// addQuitHint 退出前把会话续接提示渲染为对话消息（用户要求退出时能直接看到，
// 不依赖退出后的 stdout/stderr 时序）。
func (m *tuiModel) addQuitHint() {
	hint := "“再见”"
	if m.curSessionID() != "" {
		short := m.curSessionID()
		if len(short) > 8 {
			short = short[:8]
		}
		hint = fmt.Sprintf("会话 %s: 用 mizar -session %s 续接\n下次可直接 mizar -c 续接最后一次退出的会话", short, m.curSessionID())
	}
	// addChatLine 会立即 renderAllDirect（事件循环内调用，提交在 app.Stop 前的最后一次绘制）
	m.addChatLine(chatLine{role: "system", content: hint, ts: time.Now()})
}

// askViaChat 是 TUI 侧的问答实现：把问题（带编号选项）渲染进聊天区，
// 阻塞等待用户在输入框回复编号/文字。供 ask_user_question 与计划审批共用。
// 从 agent goroutine 调用；答案由 submitInput 在事件循环中填入 channel。
func (m *tuiModel) askViaChat(questionsJSON string) (string, error) {
	var qs []builtins.Question
	_ = json.Unmarshal([]byte(questionsJSON), &qs)
	if len(qs) == 0 {
		return "[]", nil
	}
	ch := make(chan string, 1)
	m.askMu.Lock()
	m.askPending = &askPending{questions: questionsJSON, qs: qs, answerCh: ch}
	m.askMu.Unlock()
	// 通知事件循环渲染问题提示（QueueUpdateDraw 安全）
	m.app.QueueUpdateDraw(func() { m.renderAllDirect() })

	clearPending := func() {
		m.askMu.Lock()
		if m.askPending != nil && m.askPending.answerCh == ch {
			m.askPending = nil
		}
		m.askMu.Unlock()
	}

	// 轮询 Aborted：用户按 ESC 取消任务时不能干等（工具阻塞会让
	// canceling 一直是 true，期间所有新输入都被排队）。
	// 不设等待上限：人在忙时可能几分钟才回来看一眼，固定超时会让用户
	// 刚看到题目就已过期。退出路径只有「作答」与「ESC 取消任务」。
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case ans := <-ch:
			clearPending()
			return ans, nil
		case <-ticker.C:
			if m.agent.Aborted() {
				clearPending()
				return "[]", nil
			}
		}
	}
}

// submitInput 处理发送：命令派发 / 退出 / 排队 / 启动任务
func (m *tuiModel) submitInput(s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	// 记入输入历史（含 / 斜杠命令与 ! 本地命令），供 ↑ 键调回重发
	m.recordInput(s)
	// "!" 前缀：本地命令经平台默认 shell 直接执行（不经模型），命令与输出都纳入对话历史。
	if strings.HasPrefix(s, "!") {
		cmd := strings.TrimSpace(strings.TrimPrefix(s, "!"))
		if cmd == "" {
			m.addChatLine(chatLine{role: "err", content: "! 后面为空，用法: !ls -la", ts: time.Now()})
			m.renderAllDirect()
			return
		}
		m.addChatLine(chatLine{role: "user", content: "!" + cmd, ts: time.Now()})
		m.renderAllDirect()
		go func() {
			out, err := runUserBash(cmd)
			out = strings.TrimRight(out, "\n")
			echo := buildBashEchoContent(cmd, out, err)
			m.app.QueueUpdateDraw(func() {
				// cmd 角色保留原始换行，不按 markdown 重排
				m.addChatLine(chatLine{role: "cmd", content: echo, ts: time.Now()})
				// 命令与输出都写入内存历史，下一轮模型能延续上下文
				m.agent.Initial = append(m.agent.Initial, agent.Message{Role: agent.RoleUser, Content: "!" + cmd})
				m.agent.Initial = append(m.agent.Initial, agent.Message{Role: agent.RoleAssistant, Content: echo})
				// 落盘，保证会话重启后仍可续接
				if m.store != nil && m.curSessionID() != "" {
					m.store.Append(m.curSessionID(), agent.Message{Role: agent.RoleUser, Content: "!" + cmd})
					m.store.Append(m.curSessionID(), agent.Message{Role: agent.RoleAssistant, Content: echo})
				}
				m.renderAllDirect()
			})
		}()
		return
	}
	// 若当前有 ask_user_question 等待回答，将输入作为答案（优先于正常任务流）。
	// 多问题时逐问收集：未答完不发 channel，只在聊天区提示进入下一问。
	//
	// ⚠ 本函数整体运行在 tcell 事件循环线程（InputCapture → Enter → submitInput），
	// 此处绝不能调 m.app.QueueUpdateDraw：它投递后阻塞等待回调在事件循环里执行完，
	// 而事件循环线程正在这里等 → 自死锁，表现就是「回答完第一个问题后键盘全哑」。
	// 事件循环内直接用 addChatLine / renderAllDirect。
	m.askMu.Lock()
	pending := m.askPending
	var askPayload string
	askDone := false
	if pending != nil {
		askPayload, askDone = applyAnswer(pending, s)
		if askDone {
			m.askPending = nil
		}
	}
	m.askMu.Unlock()
	if pending != nil {
		m.addChatLine(chatLine{role: "user", content: "【回答问题】" + s, ts: time.Now()})
		if askDone {
			// answerCh 有 1 槽缓冲，事件循环内发送不会阻塞。
			pending.answerCh <- askPayload
		} else {
			m.renderAllDirect()
		}
		return
	}

	// 以 "/" 开头不一定是命令："/data/xxx/xxx 看看…" 这类路径消息要照常
	// 交给 Agent，否则会被当成未知命令吞掉。
	if strings.HasPrefix(s, "/") && m.agent.Commands.LooksLikeCommand(s) {
		// 在会话里先显示用户输入的斜杠命令
		m.addChatLine(chatLine{role: "user", content: s, ts: time.Now()})
		// /quit 与 /exit 在命令分发之前拦截：先把续接提示渲染进对话列表，
		// 再优雅退出（旧实现走命令注册表的 quit→os.Exit(0)，进程直接终结，
		// runTUI 退出后的续接提示永远不会打印）。
		if s == "/quit" || s == "/exit" {
			m.addQuitHint()
			m.app.Stop()
			return
		}
		// /redraw：强制整屏重画（Sync）。屏幕若被外部写入（log/Printf/OSC52）留下
		// 擦不掉的残留文字，用它一次性抹掉；Ctrl+L 同效。
		if s == "/redraw" {
			if tuiRequestResync != nil {
				tuiRequestResync()
			}
			m.addChatLine(chatLine{role: "err", content: "✓ 已强制重绘整屏（Ctrl+L 同效）", ts: time.Now()})
			return
		}
		// /stop（/abort）：立即停止当前任务。在事件循环内直接处理（与 ESC 同路径），
		// 不绕 DispatchAsync——它 5s 超时且要再投递回事件循环，容易在忙时超时。
		if s == "/stop" || s == "/abort" {
			m.stopCurrentTask()
			return
		}
		// /model（无参数）：TUI 下不打印清单，而是直接弹 ↑↓ 选择器，
		// 省掉「看到清单后还要再手打一遍模型名」的一步。
		// 带参数的 /model <name> 仍走命令（保留直接指定任意模型名的能力）。
		if s == "/model" {
			// 任务运行中不开选择器：loading 时 Esc 已被「取消任务」占用。
			// 选择器打开后 Esc 会被 handleModelPickerKey 优先接管（它在 InputCapture
			// 最前面），不会误杀任务；但为免用户在「以为要取消任务」时误开选择器，
			// 仍在任务期间直接拒绝。
			if m.loading || m.canceling.Load() {
				m.addChatLine(chatLine{role: "err", content: "任务运行中无法切换模型，请先 Esc 取消或等任务结束", ts: time.Now()})
				return
			}
			m.openModelPicker()
			return
		}
		// 慢命令先给一句即时反馈（/model 这类直接弹选择器的走不到这里）
		if ack := m.agent.Commands.Ack(s); ack != "" {
			m.addChatLine(chatLine{role: "cmd", content: ack, ts: time.Now()})
		}
		// 异步执行命令，避免网络IO（如 /model）阻塞主线程
		ch := m.agent.Commands.DispatchAsync(s, 5*time.Second)
		go func() {
			result := <-ch
			m.app.QueueUpdateDraw(func() {
				if result.Err != nil {
					m.addChatLine(chatLine{role: "err", content: result.Err.Error(), ts: time.Now()})
				}
				if result.Out != "" {
					// 命令输出是给人看的纯文本清单，不是 markdown：用 cmd 角色
					// 渲染（保留换行、不重排），见 renderAllDirect 的注释。
					m.addChatLine(chatLine{role: "cmd", content: result.Out, ts: time.Now()})
				}
				prevModel := m.stats.ModelName
				m.stats.ModelName = m.agent.Model()
				if prevModel != "" && prevModel != m.agent.Model() {
					m.stats.ResetModelStats()
				}
				if ut, ok := m.agent.LLM.(interface{ ThinkingEnabled() string }); ok {
					m.stats.ThinkingLevel = ut.ThinkingEnabled()
				}
				if strings.HasPrefix(s, "/color") {
					m.renderAllDirect()
				} else if strings.HasPrefix(s, "/todos") {
					// 已在事件循环回调整内，直接渲染（QueueUpdateDraw 会自死锁）
					m.renderTodos()
				} else {
					m.statusBarDirect()
				}
			})
			// /grill、/plan 这类「进入模式即应开跑」的命令会请求一轮自动对话
			// （见 RequestKickoff）：命令收尾后补投一次，用户不必再打「开始」。
			// 单独投递、不放进上面的回调里：submitInput 会再走 startTask 全套流程。
			if kick := m.agent.Commands.TakeKickoff(); kick != "" {
				m.app.QueueUpdateDraw(func() { m.submitInput(kick) })
			}
		}()
		return
	}

	if s == "/quit" || s == "/exit" {
		m.app.Stop()
		return
	}

	// @ 引用解析：@file: / @cmd: / @tool: / 纯路径 → 自然语言指令（与 interactive 模式一致）。
	// 此前 TUI 缺失这一步，模型收到的是 "@/tmp/x.png 看看这个图" 原文，
	// 引导模型去用 read/bash 乱试而不是用相关工具（如插件提供的 image_describe）。
	// 注意：必须在入队之前解析，排队消息经 setLoadingAsync 回调直接 startTask，
	// 不再经过 submitInput，若原文入队会跳过解析。
	var cmdNames, toolNames []string
	for _, c := range m.agent.Commands.List() {
		cmdNames = append(cmdNames, "/"+c.Name)
	}
	for _, t := range m.agent.Plugins.Tools() {
		toolNames = append(toolNames, t.Name)
	}
	s = resolveAtRef(s, cmdNames, toolNames)

	if m.loading || m.canceling.Load() {
		// 任务运行中：立即把用户消息 steer 进当前循环（对齐 pi 的快速介入），而不是等任务跑完。
		// 循环在【下一次 LLM 调用前】把该消息注入为 user 消息，打断正在进行的工具链。
		// 取消中（旧任务 goroutine 尚未退出）时 steer 无意义，改为排队，任务结束后自动发送。
		if m.canceling.Load() {
			m.queue = append(m.queue, s)
			m.renderAllDirect()
			m.renderQueue()
			return
		}
		m.agent.Steer(s)
		// 立即展示用户消息 + 收进工具交换日志（保证任务结束时能按顺序持久化到会话文件与 Initial，
		// 当前 Run 的消息不落盘，否则下次 Run 会看不到这次纠正）。
		m.liveMu.Lock()
		m.toolLog = append(m.toolLog, agent.Message{Role: agent.RoleUser, Content: s})
		m.liveMu.Unlock()
		m.addChatLine(chatLine{role: "user", content: s, ts: time.Now()})
		m.renderAllDirect()
		return
	}

	m.startTask(s)
}

// deliverReminderHook 注册「定时提醒 → 聊天区」的投递通道（TUI 专用）。
// 以前提醒是 fmt.Printf 到 stdout，直接盖在 tcell 画出的界面上，永远擦不掉。
func (m *tuiModel) deliverReminderHook() {
	tuiDeliverReminder = func(prompt string) {
		// 定时提醒不只是打一行字：要「唤醒 agent」——
		// - 空闲：提醒内容作为新一轮任务启动（自主循环的关键一环）
		// - 任务运行中：steer 进当前循环（下一次 LLM 调用前注入），
		//   与用户在任务中打字的行为一致
		// - 取消中：steer 无意义，入队等任务结束后自动发送
		// 以上操作都改非线程安全状态，必须投递回事件循环线程。
		m.app.QueueUpdateDraw(func() {
			wake := "⏰ 【定时提醒】" + prompt
			if m.canceling.Load() {
				m.queue = append(m.queue, wake)
				m.renderQueue()
				return
			}
			m.addChatLine(chatLine{role: "err", content: wake, ts: time.Now()})
			if m.loading {
				m.agent.Steer(wake + "\n（提醒到期，请处理上述事项）")
				return
			}
			m.startTask(wake)
		})
	}
	// 子任务进度推送（GAP-S3 收尾）：OnStep 进度行 → 状态栏最近一步显示。
	// 回调在子 agent goroutine 里同步触发，必须投递回事件循环再改 UI 状态。
	if m.agent != nil && m.agent.SubAgents != nil {
		m.agent.SubAgents.SetOnProgress(func(id, line string) {
			m.app.QueueUpdateDraw(func() {
				m.subProgress = fmt.Sprintf("%s: %s", id, line)
				m.statusBarDirect()
			})
		})
	}
	tuiRequestResync = func() {
		// Ctrl+L（InputCapture）与 /redraw（submitInput）都已运行在事件循环线程，
		// 必须直接重绘；若在此处再 m.app.QueueUpdate 会与事件循环互等而死锁。
		m.resyncRequest()
	}
	// /stop 由命令注册表在 goroutine 里调用（DispatchAsync），必须投递回事件循环，
	// 因为 stopCurrentTask 会操作 m.queue / m.loading / 重绘（非线程安全）。
	tuiStopTask = func() {
		m.app.QueueUpdateDraw(func() { m.stopCurrentTask() })
	}
}

func (m *tuiModel) Run() error {
	// 初始渲染：直接 SetText（因事件循环尚未启动，不能用 QueueUpdateDraw）。
	//
	// 必须走 renderAllDirect 而不是只写 banner：newTuiModel 已把会话历史
	// （a.Initial）填进 m.lines，只写 banner 会让历史不显示——
	// 用户发一条消息后 renderAllDirect 才首次运行，历史才“突然出现”。
	// renderAllDirect 不访问 m.app，在事件循环前调用是安全的。
	m.renderAllDirect()

	// 诊断日志：记录 TUI 生命周期与初始化参数，定位“启动后莫名退出”类问题
	diag.Logf("tui", "start: model=%s session=%s logs=%s msgs=%d",
		m.agent.Model(), m.curSessionID(), diag.Path(), len(m.lines))

	// 接管所有会污染终端的输出通道（见 tui_output.go）：标准 log → 诊断文件、
	// OSC52 改走 tcell 的屏幕通道（不直写 stderr）、定时提醒改走聊天区。否则任何一次 log.Printf 都会在屏幕上
	// 留下 tcell 无法擦除的残留文字（屏幕右半边/上半区突然多出几行字）。
	enableTUIOutputDiscipline()
	m.deliverReminderHook()
	defer disableTUIOutputDiscipline()

	// 粘贴攒批期间抑制屏幕输出（见 paste_burst.go）：tview 对每个按键事件都会
	// 走一次 a.draw()，而 draw 的屏幕输出是逐行 WriteConsole，粘贴几百字就是
	// 上百次全屏重画 —— 这正是「一个字一个字地蹦、长文本要等很久」的主因。
	// 用一层薄包装拦掉 Show()（攒批期间内容还没落进输入框，跳过是安全的），
	// 攒批结束落盘后由 QueueUpdateDraw 触发一次真正的重画。
	//
	// 注意：tview 在 screen 已存在时会跳过 Run() 里的 Init/EnableMouse/EnablePaste，
	// 因此这里必须自己把屏幕装好（见 screen_setup.go）。装屏失败不算致命——
	// 回落到 tview 默认建屏路径（Run() 会再 NewScreen 一次），只是失去攒批抑制。
	if err := m.initScreen(); err != nil {
		diag.Logf("tui", "自定义屏幕装配失败（回落默认）: %v", err)
	}
	m.app.SetRoot(m.flex, true)
	m.app.SetFocus(m.inputField)
	m.startScreenWatchdog()
	defer m.stopScreenWatchdog()
	// 事件循环卡顿看门狗：TUI 假死（键盘全哑、进程仍在）时把 goroutine 栈写进诊断日志。
	m.startLoopLagWatchdog()
	m.running.Store(true)
	err := m.app.Run()
	m.running.Store(false)
	diag.Logf("tui", "exit: err=%v", err)
	return err
}

// wheelScroll 处理鼠标滚轮（MouseCapture 内调用，已在事件循环线程）。
//
// 为什么不能让 TextView 自己处理：tview 的 TextView.MouseHandler 只调整内部的
// lineOffset，不通知任何人，我们的 userScrolledUp 保持 false。之后每次
// renderAllDirect（流式回复 60ms 一次、bash 实时输出 80ms 一次、看门狗重绘）
// 都会「不跟随就 ScrollToEnd」把视图拽回底部——滚轮滚动被瞬间撤销，用户感知就是
// 「内容区滚轮彻底没用」。这里统一走 scrollChat，顺带维护 userScrolledUp。
//
// 返回 true 表示已消费该滚轮事件（指针不在聊天区内时返回 false，交回默认处理）。
func (m *tuiModel) wheelScroll(action tview.MouseAction, event *tcell.EventMouse) bool {
	if m.textView == nil || event == nil {
		return false
	}
	if !m.textView.InRect(event.Position()) {
		return false
	}
	if m.copyMode {
		return false // 拷贝模式有自己的视图，滚轮交给 tview 默认逻辑
	}
	if action == tview.MouseScrollUp {
		m.scrollChat(-wheelScrollLines)
	} else {
		m.scrollChat(wheelScrollLines)
	}
	return true
}

// wheelScrollLines 滚轮一格的滚动行数（3 行是终端/浏览器通行的手感）。
const wheelScrollLines = 3

// scrollChat 按行滚动聊天区：delta>0 向下、delta<0 向上；量级足够大时等价于跳到底/顶。
// 所有滚动键位（PgUp/PgDn、Ctrl+U/D、Alt+K/J、gg/G）统一走这里，避免多份偏移逻辑。
// userScrolledUp 的语义：向上滚不改变它（可能本来就在翻历史），滚到底则恢复自动跟随。
func (m *tuiModel) scrollChat(delta int) {
	row, _ := m.textView.GetScrollOffset()
	if delta < 0 {
		m.userScrolledUp = true
		if row+delta < 0 {
			m.textView.ScrollToBeginning()
			return
		}
		m.textView.ScrollTo(row+delta, 0)
		return
	}
	// 「到底」的判据是「再加 delta 会超过最大偏移」，而不是「超过总行数」：
	// 总行数含视口高度，row 最大只能到 total-viewHeight。早先拿 total 比会
	// 永远判不到底 → userScrolledUp 不复位，滚轮往下滚到底后仍被当成「停在历史里」。
	if row+delta >= m.maxScrollRow() {
		m.userScrolledUp = false
		m.textView.ScrollToEnd()
		return
	}
	m.textView.ScrollTo(row+delta, 0)
}

// maxScrollRow 聊天区可用的最大滚动偏移（总行数 - 视口高度，至少 0）。
func (m *tuiModel) maxScrollRow() int {
	total := m.textView.GetWrappedLineCount()
	_, _, _, h := m.textView.GetInnerRect()
	max := total - h
	if max < 0 {
		return 0
	}
	return max
}

// =============================================================================
// 拷贝模式（任意区域选择复制）
//
// 背景：AI 流式回复时界面持续重绘，按住 Shift+鼠标选择的文本会被一次次画掉，
// 根本无法完成复制。拷贝模式解决：进入后暂停流式重绘与自动滚动，把聊天记录渲染
// 成可滚动的选择视图，用键盘移动光标标记选区，复制到剪贴板（内部缓冲 + OSC52 + X11）。
//
// 键位：
//   Alt+C                 进入/退出拷贝模式
//   ↑/↓                   移动光标 / 扩展选区
//   PgUp/PgDn、Ctrl+U/D   大范围移动
//   v 或 空格        标记选区起点（再次按＝取消选区）
//   y               复制选中文本到剪贴板
//   q 或 Esc         退出
// =============================================================================

// enterCopyMode 进入拷贝模式：暂停流式自动滚动，光标停在末尾。
//
// UX：支持两种选区方式
//   - 逐行标记：光标停在目标行按 v/空格 标记/取消，可任意跳行挑多行（非连续）
//   - 范围选择：按 r 把锚点设到当前行，之后 ↑↓ 扩展连续选区（lo/hi 自动反向）
//
// 进入时标记集为空、范围选区未激活，光标停在末尾。
func (m *tuiModel) enterCopyMode() {
	m.copyMode = true
	n := len(m.lines)
	m.copyCursor = n - 1
	if m.copyCursor < 0 {
		m.copyCursor = 0
	}
	m.copyEnd = m.copyCursor
	m.copyBase = m.copyCursor
	m.copyActive = false
	m.copyMarked = make(map[int]bool)
	m.userScrolledUp = true // 暂停自动滚动
	m.autoComplete.SetText("")
	m.autoCompleteList = nil
	m.renderCopyMode()
}

// exitCopyMode 退出拷贝模式，恢复自动滚动。
func (m *tuiModel) exitCopyMode() {
	m.copyMode = false
	m.copyActive = false
	m.copyMarked = nil
	m.userScrolledUp = false
	m.textView.ScrollToEnd()
	m.renderAllDirect()
}

// copyMove 移动光标；范围选区激活时扩展 copyEnd，否则单点移动光标。
func (m *tuiModel) copyMove(delta int) {
	if len(m.lines) == 0 {
		return
	}
	n := len(m.lines)
	if m.copyActive {
		m.copyEnd += delta
		if m.copyEnd < 0 {
			m.copyEnd = 0
		}
		if m.copyEnd >= n {
			m.copyEnd = n - 1
		}
		m.copyCursor = m.copyEnd
		return
	}
	m.copyCursor += delta
	if m.copyCursor < 0 {
		m.copyCursor = 0
	}
	if m.copyCursor >= n {
		m.copyCursor = n - 1
	}
	m.copyEnd = m.copyCursor
}

// copyMoveToEnd 跳到最末一行（用于快速定位到最新回复）。
func (m *tuiModel) copyMoveToEnd() {
	if len(m.lines) == 0 {
		return
	}
	m.copyCursor = len(m.lines) - 1
	if m.copyActive {
		m.copyEnd = m.copyCursor
	} else {
		m.copyEnd = m.copyCursor
	}
}

// copyStartMark 逐行标记/取消当前光标所在行（v 或 空格）。
// 与范围选区互斥：标记时清除范围选区。
func (m *tuiModel) copyStartMark() {
	m.copyActive = false
	m.copyEnd = m.copyCursor
	if m.copyMarked == nil {
		m.copyMarked = make(map[int]bool)
	}
	if m.copyMarked[m.copyCursor] {
		delete(m.copyMarked, m.copyCursor)
	} else {
		m.copyMarked[m.copyCursor] = true
	}
}

// copyStartRange 用当前光标作为范围选区的锚点（r 键），↑↓ 即扩展连续选区。
func (m *tuiModel) copyStartRange() {
	m.copyActive = true
	m.copyBase = m.copyCursor
	m.copyEnd = m.copyCursor
}

// copySelectionToClipboard 把选中内容复制到剪贴板。
// 优先逐行标记集；标记集为空但已用 r 进入范围选区（copyActive）时按范围复制；
// 两者都没有时给出明确提示，避免回退成"复制末行/整屏"。
func (m *tuiModel) copySelectionToClipboard() {
	// 先用逐行标记集
	var idxs []int
	for i := range m.copyMarked {
		if i >= 0 && i < len(m.lines) {
			idxs = append(idxs, i)
		}
	}
	sort.Ints(idxs)
	if len(idxs) > 0 {
		var sb strings.Builder
		for k, i := range idxs {
			sb.WriteString(m.linePlainText(i))
			if k < len(idxs)-1 {
				sb.WriteString("\n")
			}
		}
		text := strings.TrimSpace(sb.String())
		if text == "" {
			return
		}
		external := m.clip.set(text)
		msg := copyLinesNotice(len(idxs), external)
		m.addChatLine(chatLine{role: "err", content: msg, ts: time.Now()})
		m.statusBarDirect()
		m.exitCopyMode()
		m.statusBarDirect() // 退出后立即同步一次，确保状态栏已切回常规视图
		return
	}

	// 回退到范围选区（必须显式按 r 激活）
	if !m.copyActive {
		m.addChatLine(chatLine{role: "err", content: "拷贝模式：请先用 v/空格 标记行，或按 r 进入范围选区", ts: time.Now()})
		m.statusBarDirect()
		m.renderCopyMode()
		return
	}

	lo, hi := m.copyBase, m.copyEnd
	if hi < lo {
		lo, hi = hi, lo
	}
	if lo < 0 {
		lo = 0
	}
	if hi >= len(m.lines) {
		hi = len(m.lines) - 1
	}
	if lo > hi {
		m.addChatLine(chatLine{role: "err", content: "拷贝模式：请先用 v/空格 标记行，或按 r 进入范围选区", ts: time.Now()})
		m.statusBarDirect()
		return
	}
	var sb strings.Builder
	for i := lo; i <= hi; i++ {
		sb.WriteString(m.linePlainText(i))
		if i < hi {
			sb.WriteString("\n")
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return
	}
	external := m.clip.set(text)
	msg := copyLinesNotice(hi-lo+1, external)
	m.addChatLine(chatLine{role: "err", content: msg, ts: time.Now()})
	m.statusBarDirect()
	m.exitCopyMode()
	m.statusBarDirect()
}

// copyLastReply 一键复制最近一条 bot（AI）回复到剪贴板。
func (m *tuiModel) copyLastReply() {
	for i := len(m.lines) - 1; i >= 0; i-- {
		if m.lines[i].role == "bot" {
			external := m.clip.set(strings.TrimSpace(m.lines[i].content))
			m.addChatLine(chatLine{role: "err", content: copyReplyNotice(external), ts: time.Now()})
			return
		}
	}
	m.addChatLine(chatLine{role: "err", content: "拷贝：当前还没有 AI 回复可复制", ts: time.Now()})
}

// linePlainText 返回某行聊天消息的纯文本（无着色标记），供复制用。
func (m *tuiModel) linePlainText(i int) string {
	if i < 0 || i >= len(m.lines) {
		return ""
	}
	l := m.lines[i]
	t := l.ts.Format("15:04")
	switch l.role {
	case "user":
		return fmt.Sprintf("▶ [%s] %s", t, l.content)
	case "bot":
		return fmt.Sprintf("▲ [%s]\n%s", t, l.content)
	case "err":
		return fmt.Sprintf("✗ [%s] %s", t, l.content)
	case "tool":
		return fmt.Sprintf("🔧 [%s] %s", t, l.content)
	default: // system
		return l.content
	}
}

// renderCopyMode 渲染拷贝模式视图：全量聊天记录 + 选区高亮 + 底部键位提示条。
func (m *tuiModel) renderCopyMode() {
	var sb strings.Builder
	sb.WriteString(sgrColor("yellow", "〔拷贝模式〕↑↓ 移动 · v/空格 标记行 · r 进入范围选区 · y 复制 · q/Esc 退出\n"))
	lo, hi := m.copyBase, m.copyEnd
	if hi < lo {
		lo, hi = hi, lo
	}
	for i := range m.lines {
		content := m.linePlainText(i)
		marked := m.copyMarked[i]                     // 逐行标记
		inRange := m.copyActive && i >= lo && i <= hi // 范围选区
		isCursor := i == m.copyCursor                 // 光标所在行
		prefix := "  "
		if marked {
			prefix = "✓ "
		} else if inRange {
			prefix = "· "
		} else if isCursor {
			prefix = "▸ "
		}
		var line string
		switch {
		case isCursor:
			line = sgrColor("black:white", fmt.Sprintf("%s%s", prefix, content))
		case marked:
			line = sgrColor("cyan", fmt.Sprintf("%s%s", prefix, content))
		case inRange:
			line = sgrColor("white", fmt.Sprintf("%s%s", prefix, content))
		default:
			line = fmt.Sprintf("%s%s", prefix, content)
		}
		sb.WriteString(line + "\n")
	}
	m.textView.SetText(sb.String()).SetDynamicColors(true)
	// 滚动到光标所在行，保证可见
	m.textView.ScrollTo(m.copyCursor, 0)
	// 状态栏提示（同样按宽度自适应行数，避免短提示占着多行空白）
	note := sgrColor("yellow", "〔拷贝模式〕↑↓ 移动 · v 标记行 · r 范围选区 · y 复制 · q/Esc 退出")
	m.statusBar.SetText(note)
	m.syncStatusBarHeight(note)
}

// =============================================================================
// 模型选择器（/model 弹出，↑↓ 选择）
//
// 背景：旧 /model 只打印清单，用户还得手打一遍模型全名；弱模型/长名字（qwen3-235b-a22b）
// 手打易错，错一个字符就是 404 或静默换了别的模型。本选择器让用户直接上下选 + 回车确认。
//
// 键位：
//   ↑/↓ 或 k/j   移动光标
//   Enter        确认切换（写入配置，与 /model <name> 同一条路径）
//   Esc 或 q     取消
//
// 实现沿用拷贝模式的套路：接管聊天区 TextView 渲染，不引入 tview.Modal，
// 以免与现有 InputCapture / 粘贴防护 / 鼠标捕获逻辑打架。
// =============================================================================

// openModelPicker 拉取清单并进入选择器（在事件循环内调用）。
// 拉取失败或无模型时不开选择器，直接给出提示——选择器在空清单下无意义。
func (m *tuiModel) openModelPicker() {
	// 网络拉取放到后台：TUI 事件循环绝不能阻塞在 HTTP 上
	// （旧版 /model 正是为此才走 DispatchAsync）。
	m.addChatLine(chatLine{role: "system", content: "正在获取模型清单…", ts: time.Now()})
	go func() {
		baseURL, apiKey := m.agent.LLMInfo()
		models, err := config.ListModels(baseURL, apiKey, m.agent.LLMUserAgent())
		m.app.QueueUpdateDraw(func() {
			if err != nil {
				m.addChatLine(chatLine{role: "err", content: fmt.Sprintf("获取模型清单失败: %v（可 /model <名称> 直接指定）", err), ts: time.Now()})
				return
			}
			if len(models) == 0 {
				m.addChatLine(chatLine{role: "err", content: "供应商未返回可用模型（可 /model <名称> 直接指定）", ts: time.Now()})
				return
			}
			// 可见行数取聊天区可用高度（减去标题/提示/状态栏），回退默认
			rows := defaultPickerRows
			if _, _, _, h := m.textView.GetInnerRect(); h > 6 {
				rows = h - 3
			}
			m.modelPickerActive = newModelPicker(models, m.agent.Model(), rows)
			m.inputField.SetText("", true)
			m.renderModelPicker()
		})
	}()
}

// handleModelPickerKey 处理模型选择器打开时的按键。
// 返回 (handled, ret)：handled=true 时调用方应立即 return ret（nil 表示事件已吞）。
//
// ⚠ 调用位置必须在 InputCapture 的**所有** Enter/↑↓ 处理之前（含 pasteGuard、
// Enter 发送、历史浏览）：选择器打开时输入框已被清空，一旦 Enter 落到「发送」
// 分支，submitInput("") 会直接 return，既不确认也不关选择器
// （2026-10-16 实测：按回车后清单不消失）。同理 ↑↓ 会被历史浏览先吃掉。
func (m *tuiModel) handleModelPickerKey(event *tcell.EventKey) (bool, *tcell.EventKey) {
	if m.modelPickerActive == nil {
		return false, event
	}
	switch {
	case event.Key() == tcell.KeyUp:
		m.modelPickerActive.Move(-1)
	case event.Key() == tcell.KeyDown:
		m.modelPickerActive.Move(1)
	case event.Key() == tcell.KeyRune && event.Rune() == 'j':
		m.modelPickerActive.Move(1)
	case event.Key() == tcell.KeyRune && event.Rune() == 'k':
		m.modelPickerActive.Move(-1)
	case event.Key() == tcell.KeyEnter:
		m.confirmModelPicker()
		return true, nil
	case event.Key() == tcell.KeyEsc,
		event.Key() == tcell.KeyRune && event.Rune() == 'q':
		m.closeModelPicker()
		return true, nil
	default:
		return true, event // 其余按键交回输入框（仍可正常打字/取消）
	}
	m.renderModelPicker()
	return true, nil
}

// closeModelPicker 退出选择器并恢复普通视图。
func (m *tuiModel) closeModelPicker() {
	m.modelPickerActive = nil
	m.renderAllDirect()
}

// confirmModelPicker 确认选择：切换模型并退出选择器。
// 切换逻辑复用 /model <name> 命令（持久化、清单校验单一份），但必须放在 goroutine：
// 命令内部会再拉一次清单（网络 IO），在事件循环里同步执行会卡住界面
// （这正是旧版 /model 走 DispatchAsync 的原因）。
func (m *tuiModel) confirmModelPicker() {
	p := m.modelPickerActive
	if p == nil {
		return
	}
	name, ok := p.Selected()
	m.modelPickerActive = nil
	m.inputField.SetText("", true)
	if !ok {
		m.renderAllDirect()
		return
	}
	m.addChatLine(chatLine{role: "system", content: "正在切换到 " + name + " …", ts: time.Now()})
	cmds := m.agent.Commands
	if cmds == nil {
		m.addChatLine(chatLine{role: "err", content: "命令注册表不可用，无法切换模型", ts: time.Now()})
		return
	}
	go func() {
		_, out, err := cmds.Dispatch("/model " + name)
		m.app.QueueUpdateDraw(func() {
			if err != nil {
				m.addChatLine(chatLine{role: "err", content: err.Error(), ts: time.Now()})
			} else if out != "" {
				m.addChatLine(chatLine{role: "bot", content: out, ts: time.Now()})
			}
			// 模型名变化时重置统计（与 submitInput 的命令分支一致）
			prev := m.stats.ModelName
			m.stats.ModelName = m.agent.Model()
			if prev != "" && prev != m.agent.Model() {
				m.stats.ResetModelStats()
			}
			m.statusBarDirect()
		})
	}()
}

// renderModelPicker 把清单渲染进聊天区（光标行高亮）。
func (m *tuiModel) renderModelPicker() {
	p := m.modelPickerActive
	if p == nil {
		return
	}
	var sb strings.Builder
	sb.WriteString(sgrColor("yellow", "〔模型选择〕↑↓/j·k 移动 · Enter 确认 · Esc/q 取消") + "[-:-:-:-]\n\n")
	lo, hi := p.Lines()
	if lo > 0 {
		sb.WriteString(sgrColor("gray", fmt.Sprintf("  ↑ 还有 %d 个\n", lo)))
	}
	for i := lo; i < hi; i++ {
		name := p.models[i]
		mark := "  "
		if name == m.agent.Model() {
			mark = "* "
		}
		line := fmt.Sprintf("  %s%s", mark, name)
		if i == p.cursor {
			sb.WriteString("[black:white]▸ " + line + " [-:-:-:-]" + "\n")
		} else {
			sb.WriteString("  " + line + "\n")
		}
	}
	if hi < len(p.models) {
		sb.WriteString(sgrColor("gray", fmt.Sprintf("  ↓ 还有 %d 个\n", len(p.models)-hi)))
	}
	m.textView.SetText(sb.String()).SetDynamicColors(true)
	// 让选中行尽量居中：把光标行滚到视口中部
	if offset := p.cursor - (hi-lo)/2; offset > 0 {
		m.textView.ScrollTo(offset, 0)
	} else {
		m.textView.ScrollTo(0, 0)
	}
	note := sgrColor("yellow", "〔模型选择〕↑↓ 移动 · Enter 确认 · Esc 取消")
	m.statusBar.SetText(note)
	m.syncStatusBarHeight(note)
}

func truncateArgs(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 80 {
		return s
	}
	return s[:77] + "..."
}

// extractToolOutput 从 ToolResult JSON（{"tool_name":...,"args":...,"output":...}）中提取 output 字段。
// 若解析失败或无 output 字段则返回原始字符串（回退行为）。
func extractToolOutput(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "{") {
		return s, false
	}
	// 宽容扫描 output 字段（容忍畸形 JSON）
	idx := strings.Index(s, `"output":`)
	if idx < 0 {
		return s, false
	}
	idx += len(`"output":`)
	for idx < len(s) && strings.ContainsRune(" \t\n", rune(s[idx])) {
		idx++
	}
	if idx >= len(s) || s[idx] != '"' {
		// output 非字符串值，尝试作为数字/布尔直接返回
		end := idx
		for end < len(s) && strings.ContainsRune("0123456789.+-eEtruefalsenull", rune(s[end])) {
			end++
		}
		if end > idx {
			return s[idx:end], true
		}
		return s, false
	}
	idx++ // skip opening quote
	start := idx
	for idx < len(s) && s[idx] != '"' {
		if s[idx] == '\\' && idx+1 < len(s) {
			idx++
		}
		idx++
	}
	if idx >= len(s) {
		return s, false
	}
	// 反序列化 JSON 字符串值（处理转义）
	raw := s[start:idx]
	var unescaped string
	if err := json.Unmarshal([]byte(`"`+raw+`"`), &unescaped); err != nil {
		unescaped = raw
	}
	return unescaped, true
}

// collapseToolResult 将工具输出折叠为单行缩略：若输出含多行则仅保留首行，
// 并标注折叠的额外行数；单行超长时按 300 字符截断。避免长输出占据整个聊天区。
func collapseToolResult(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		extra := 1 + strings.Count(s[i+1:], "\n")
		line := strings.TrimRight(s[:i], " \t\r")
		if len(line) > 300 {
			line = line[:297] + "..."
		}
		return fmt.Sprintf("%s …(+%d 行)", line, extra)
	}
	if len(s) > 300 {
		s = s[:297] + "..."
	}
	return s
}

// toolCallReason 从工具调用控制 JSON（{"action":"tool",...,"reason":"..."}）中提取说明文字。
// 容忍畸形 JSON（若顶层 reason 字段可识别则返回，否则返回空）。
// 供会话恢复时渲染“模型为何执行这些命令”的说明。
func toolCallReason(content string) string {
	s := strings.TrimSpace(content)
	brace := strings.Index(s, "{")
	if brace < 0 {
		return ""
	}
	s = s[brace:]
	p := strings.Index(s, `"reason":`)
	if p < 0 {
		return ""
	}
	p += len(`"reason":`)
	for p < len(s) && (s[p] == ' ' || s[p] == '\t' || s[p] == '\n') {
		p++
	}
	if p >= len(s) || s[p] != '"' {
		return ""
	}
	p++
	var b strings.Builder
	for p < len(s) {
		c := s[p]
		if c == '\\' && p+1 < len(s) {
			switch s[p+1] {
			case 'n':
				b.WriteByte('\n')
				p += 2
			case 't':
				b.WriteByte('\t')
				p += 2
			case 'r':
				b.WriteByte('\r')
				p += 2
			case '"':
				b.WriteByte('"')
				p += 2
			case '\\':
				b.WriteByte('\\')
				p += 2
			default:
				b.WriteByte('\\')
				b.WriteByte(s[p+1])
				p += 2
			}
			continue
		}
		if c == '"' {
			return strings.TrimSpace(b.String())
		}
		b.WriteByte(c)
		p++
	}
	return ""
}

// runTUI 接收 main 持有的 *sessionID：TUI 内 /session 切换、/fork 分叉后，
// 落盘目标经 curSessionID() 立即跟随（此前传值拷贝，切换后仍写旧文件）。
func runTUI(a *agent.Agent, st *session.Store, sessionID *string, titleCache *session.TitleCache, mcpStats func() (int, int)) {
	m := newTuiModel(a, st, *sessionID, titleCache)
	m.sessionIDFn = func() string { return *sessionID }
	m.mcpStats = mcpStats
	// 后台自学习等轻提示 → 状态栏 toast（仅在有写入时才推，见 BackgroundReview）。
	registerUINotice(func(_, text string) { m.showNotice(text) })
	if err := m.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "TUI 退出: %v，回退经典模式\n", err)
		fmt.Println(banner())
		classicFallback(a, st, sessionID)
		return
	}
	// TUI 正常退出后输出续接提示（此时框架已释放终端）
	if *sessionID != "" {
		short := *sessionID
		if len(short) > 8 {
			short = short[:8]
		}
		fmt.Printf("\n会话 %s: 用 mizar -session %s 续接（或 mizar -c 续接最后一次退出的会话）\n", short, *sessionID)
	}
}

func classicFallback(a *agent.Agent, st *session.Store, sessionID *string) {
	for {
		var line string
		fmt.Print("> ")
		_, err := fmt.Scanln(&line)
		if err != nil {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" || line == "/quit" || line == "/exit" {
			break
		}
		if strings.HasPrefix(line, "/") {
			if ack := a.Commands.Ack(line); ack != "" {
				fmt.Println(ack)
			}
			if handled, out, err := a.Commands.Dispatch(line); handled {
				if err != nil {
					fmt.Printf("命令错误: %v\n", err)
				}
				if out != "" {
					fmt.Println(out)
				}
				// 自动开跑（见 RequestKickoff）：/grill、/plan 进入模式后直接送一轮对话
				if kick := a.Commands.TakeKickoff(); kick != "" {
					fmt.Printf("> %s\n", kick)
					line = kick
				} else {
					continue
				}
			}
		}
		reply, err := a.Run(line)
		if err != nil {
			fmt.Printf("错误: %v\n", err)
			continue
		}
		fmt.Println(reply)
		// 追加本轮对话到初始历史，使后续 Run 继承上下文；
		// 同时落盘会话（否则经典模式下 /compact 永远读不到历史，
		// 且会话无法续接）。与 TUI 的 Initial 维护保持一致。
		a.Initial = append(a.Initial,
			agent.Message{Role: agent.RoleUser, Content: line},
			agent.Message{Role: agent.RoleAssistant, Content: reply})
		if st != nil && *sessionID != "" {
			st.Append(*sessionID, agent.Message{Role: agent.RoleUser, Content: line})
			st.Append(*sessionID, agent.Message{Role: agent.RoleAssistant, Content: reply})
		}
	}
}

// mouseCapture 全局鼠标捕获（tview Application.SetMouseCapture 的实现）。
//
// 不变式：
//   - 滚轮自己处理（交给 TextView 会绕过 userScrolledUp，导致被自动拉回底部）；
//   - 左键自己拖选复制（selection.go）；Shift+左键一律放行给终端原生选择；
//   - 右键按下即粘贴（鼠标上报模式下终端自带的右键菜单不弹）。
func (m *tuiModel) mouseCapture(event *tcell.EventMouse, action tview.MouseAction) (*tcell.EventMouse, tview.MouseAction) {

	// 左键点击/拖拽：消耗掉，焦点保持在输入框
	// 文本选择：按住 Shift 拖动，由终端模拟器处理（tcell 鼠标跟踪模式下不拦截 Shift+拖拽）
	switch action {
	case tview.MouseScrollUp, tview.MouseScrollDown:
		// 滚轮**必须自己处理**，不能交给 TextView 的 MouseHandler：
		// 它只改自己的 lineOffset，我们完全不知情 → userScrolledUp 仍是 false，
		// 而流式/看门狗每次 renderAllDirect 都会「不在底部就 ScrollToEnd」，
		// 于是滚轮刚滚上去就被拽回底部，观感就是「滚轮没反应 / 用不了」。
		if m.wheelScroll(action, event) {
			return nil, tview.MouseConsumed
		}
		return event, action
	case tview.MouseLeftDown, tview.MouseLeftUp, tview.MouseLeftClick, tview.MouseLeftDoubleClick:
		// 左键：自己实现拖选复制（见 selection.go），不再单纯丢弃。
		// Shift+拖拽故意不接管：鼠标上报模式下 Shift 是终端原生选择的逃生通道，
		// 即使事件传到这里也放行（返回 event 让它继续走），保证那条退路永远可用。
		if event != nil && event.Modifiers()&tcell.ModShift != 0 {
			return event, action
		}
		m.handleLeftMouse(action, event)
		return nil, tview.MouseConsumed
	case tview.MouseMove:
		// 拖动中的移动：只有在已按下左键时才是拖选（否则是悬停，不必处理）
		if m.sel.active && event != nil && event.Buttons()&tcell.ButtonPrimary != 0 {
			x, y := event.Position()
			m.updateSelection(x, y)
			// 拖到聊天区边界外自动滚动：一次选长段落不用松手再滚。
			// 选区变化的重画由 tview 负责（consumed=true 会触发 draw），
			// 反色由 AfterDrawFunc 叠加（见 drawSelectionHighlight）。
			m.autoScrollWhileDragging(y)
			return nil, tview.MouseConsumed
		}
		return event, action
	case tview.MouseRightDown, tview.MouseRightUp, tview.MouseRightClick:
		// 右键粘贴：鼠标跟踪模式下终端自带的右键粘贴菜单不会弹出，
		// 这里在鼠标按下的瞬间把剪贴板内容插入输入框，恢复用户"右键粘贴"习惯。
		if action == tview.MouseRightDown {
			text := m.clip.get()
			if text != "" && m.inputField.HasFocus() {
				cur := m.inputField.GetText()
				m.inputField.SetText(cur+text, true)
			} else if text != "" {
				m.inputField.SetText(text, true)
			}
		}
		return nil, tview.MouseConsumed
	}
	return event, action
}
