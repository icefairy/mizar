package agent

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Compactor 会话压缩器。
//
// 设计目标（综合 pi compaction 源码 + 2026 缓存最佳实践）：
//  1. 触发：估算 context tokens > ContextWindow - ReserveTokens
//  2. 切点：从后往前累计 KeepRecentTokens，只在普通 user/assistant 消息处切
//     （绝不切在 tool_result——它必须跟随 tool_call）
//  3. 摘要：结构化格式（Goal/Progress/Decisions/Next Steps/Critical Context），
//     保留精确文件路径/函数名/错误消息
//  4. 缓存友好：摘要插入位置固定（system 之后），摘要内容在两次压缩之间保持稳定，
//     使压缩后的前缀依然可命中缓存
type Compactor struct {
	ContextWindow    int // 模型上下文窗口（token）
	ReserveTokens    int // 窗口保留余量（默认 16384）
	KeepRecentTokens int // 保留最近多少 token（默认 20000）
	MaxSummaryTokens int // 摘要最大 token（默认 2000）

	// Summarize 实际执行摘要的 LLM 调用（由调用方注入，便于 mock 与独立路由）。
	// messages 是切点之前的所有消息，返回摘要文本。
	Summarize func(messages []Message) (string, error)
}

// 摘要输出预算的边界值。
const (
	// DefaultSummaryTokens 模型 output limit 未知时的回退摘要预算。
	DefaultSummaryTokens = 1500
	// MaxSummaryTokensCap 摘要预算硬上限，避免个别模型 output limit 过大而浪费。
	MaxSummaryTokensCap = 8000
)

// EffectiveSummaryTokens 计算摘要请求的输出预算。
//
// 对齐 pi 1.4.0：摘要的输出去掉固定小上限，改为跟随模型 output limit，
// 否则推理型模型会把固定的预算耗在 reasoning 上，报 "generation hit the token cap"，
// 再走降级重试既浪费 token 又可能拿到空摘要。
//
// 优先级：显式配置（configured）> 模型 output limit 推导 > DefaultSummaryTokens。
// modelMaxOutput 为 0 表示未知。
func EffectiveSummaryTokens(modelMaxOutput, configured int) int {
	if configured > 0 {
		return min(configured, MaxSummaryTokensCap)
	}
	if modelMaxOutput <= 0 {
		return DefaultSummaryTokens
	}
	// 取模型 output limit 的一半，但不低于默认值、不高于硬上限。
	budget := modelMaxOutput / 2
	if budget < DefaultSummaryTokens {
		return DefaultSummaryTokens
	}
	return min(budget, MaxSummaryTokensCap)
}

// SummaryTokenBudget 返回当前压缩器实际使用的摘要输出预算。
func (c *Compactor) SummaryTokenBudget() int {
	if c == nil {
		return DefaultSummaryTokens
	}
	return EffectiveSummaryTokens(0, c.MaxSummaryTokens)
}

// DefaultCompactor 返回默认配置的压缩器。
func DefaultCompactor(summarize func([]Message) (string, error)) *Compactor {
	return &Compactor{
		ContextWindow:    128000,
		ReserveTokens:    16384,
		KeepRecentTokens: 20000,
		MaxSummaryTokens: 2000,
		Summarize:        summarize,
	}
}

// TuneForWindow 按模型上下文窗口自适应调整 Reserve/KeepRecent，是窗口调整的单一入口。
//
// 缓存友好（对齐 DS Harness 长前缀复用）：KeepRecent 随窗口**双向**自适应——
// 大窗口时放大到约 15% 窗口（1M → 150k），压缩后保留长前缀继续命中上游缓存；
// 小窗口时缩到不超过窗口 1/3，保证压缩后确实降到阈值以下、不反复触发。
//
// 历史坑：原来注入点只有「缩小」逻辑（keep > n/3 才降），用户配 1M 窗口时
// keep 仍停在默认 2 万 → 每次压缩把前缀砍回 2 万 → cache 段长不起来、
// 命中率卡在 96% 档。放大分支就是为修这个。
//
// 约束：
//   - window <= 0 直接忽略（不合法值不破坏现有配置）
//   - Reserve 不超过窗口 1/5；Keep 不超过窗口 1/3、不小于 500
//   - 128k 默认窗口下 15%=19200 < 默认 20000，不触发放大 → 老行为不变
func (c *Compactor) TuneForWindow(window int) {
	if c == nil || window <= 0 {
		return
	}
	c.ContextWindow = window
	if c.ReserveTokens > window/5 {
		c.ReserveTokens = window / 5
	}
	target := window * 15 / 100 // 缓存友好的长前缀目标
	if target > window/3 {
		target = window / 3
	}
	if target < 500 {
		target = 500
	}
	// 双向：过小放大（大窗口场景），过大缩小（小窗口场景）。
	if c.KeepRecentTokens < target {
		c.KeepRecentTokens = target
	} else if c.KeepRecentTokens > window/3 {
		c.KeepRecentTokens = window / 3
	}
	if c.KeepRecentTokens < 500 {
		c.KeepRecentTokens = 500
	}
}

// EstimateTokens 估算消息 token 数（保守启发式：中文按字符，其他按 3.5 字符/token）。
// 参照 pi 的 estimateTokens：非 ASCII 按 3.5 字符/token（pi 1.1 从 4 降到 3.5）。
// 4 会低估 ASCII 密集内容（日志/JSON/源码）的 token，导致压缩触发偏晚而请求超限。
// 3.5 用 (n*2+6)/7 实现上取整除法，避免引入浮点。
func EstimateTokens(m Message) int {
	if m.Content == "" {
		return 0
	}
	chars := utf8.RuneCountInString(m.Content)
	cjk := 0
	for _, r := range m.Content {
		if r >= 0x4E00 && r <= 0x9FFF {
			cjk++
		}
	}
	nonCJK := chars - cjk
	return cjk + (nonCJK*2+6)/7
}

// EstimateMessages 估算消息列表总 token。
func EstimateMessages(msgs []Message) int {
	total := 0
	for _, m := range msgs {
		total += EstimateTokens(m)
	}
	return total
}

// ShouldCompact 判断是否应触发压缩。
func (c *Compactor) ShouldCompact(estimated int) bool {
	if c == nil || c.Summarize == nil {
		return false
	}
	return estimated > c.ContextWindow-c.ReserveTokens
}

// FindCutPoint 找切点：从后往前累计消息，直到达到 KeepRecentTokens。
// 返回切点索引（从该索引开始保留），切点前的消息将被摘要。
// 返回 -1 表示没有合法切点（全部保留）。
//
// 算法（参照 pi findCutPoint）：
//   - 从后往前累计消息 token，超过预算的最近一个合法切点即为 cutIndex
//   - 合法切点 = IsCutPoint() 为 true（普通 user/assistant，非 tool_result/summary）
//   - 保证保留消息以切点为界，不会截断 tool_call 与其 tool_result 的配对
func (c *Compactor) FindCutPoint(msgs []Message) int {
	if c == nil {
		return -1
	}
	// 从后往前找最后一个合法切点（作为候选下界）
	lastCut := -1
	for i, m := range msgs {
		if m.IsCutPoint() {
			lastCut = i
		}
	}
	if lastCut < 0 {
		return -1 // 没有可切的消息
	}
	// 从后往前累计
	acc := 0
	cut := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		acc += EstimateTokens(msgs[i])
		if acc >= c.KeepRecentTokens {
			// 找最近的合法切点（<= i）
			for j := i; j >= 0; j-- {
				if msgs[j].IsCutPoint() {
					cut = j
					break
				}
			}
			break
		}
	}
	// 若累计不足 KeepRecentTokens，说明全部内容都在预算内，无需压缩。
	if cut < 0 {
		return -1
	}
	// 不能切在 index 0（system 之外的第一条），至少保留一条
	if cut < 0 {
		return -1
	}
	return cut
}

// FindCutPointAt 找「保留最近 ≈ keepTokens」的切点：从后往前累计到 keepTokens，
// 取该位置往前最近的合法切点。用于强制压缩（上下文溢出兜底）——服务端已报超限，
// 不再受 ShouldCompact 本地估算阈值约束。
// 返回 -1 表示没有合法切点（无可保留边界，如只有 system）。
func (c *Compactor) FindCutPointAt(msgs []Message, keepTokens int) int {
	if c == nil || keepTokens < 0 {
		return -1
	}
	acc := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		acc += EstimateTokens(msgs[i])
		if acc >= keepTokens {
			for j := i; j >= 1; j-- { // j>=1：绝不切在 index 0（system）
				if msgs[j].IsCutPoint() {
					return j
				}
			}
			break
		}
	}
	return -1
}

// 上游 400 错误里常见的上下文上限格式：
//   - "prompt is too long: 100001 tokens > 100000 maximum"
//   - "maximum context length is 128000 tokens"
//   - "this model's maximum context length is 8192 tokens"
var reContextLimit = []*regexp.Regexp{
	regexp.MustCompile(`>\s*(\d+)\s+maximum`),
	regexp.MustCompile(`(?:maximum context length is|max context (?:length|window)(?: is| of)?)\s*(\d+)`),
}

// parseContextLimit 从错误文本解析上游真实上下文上限（token）。解析不到返回 0。
// 这是摘要截断与「用户虚高的 context_window 配置」解耦的关键：上游报多少就用多少。
func parseContextLimit(err error) int {
	if err == nil {
		return 0
	}
	s := err.Error()
	for _, re := range reContextLimit {
		if m := re.FindStringSubmatch(s); len(m) >= 2 {
			if n, e := strconv.Atoi(m[1]); e == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// summarizeSafeBudget 摘要输入的安全预算：优先用上游错误里解析出的真实上限（留 20% 余量），
// 解析不到才退回按 ContextWindow 的比例。返回 0 表示无法用该上限（让调用方走原阶梯）。
func (c *Compactor) summarizeSafeBudget(upstreamLimit, fracNum, fracDen int) int {
	if upstreamLimit > 0 {
		b := upstreamLimit * 4 / 5 // 80% 留余量：摘要请求还含 system + 指令开销
		if b < 500 {
			b = 500
		}
		return b
	}
	if c == nil || c.ContextWindow <= 0 {
		return 0
	}
	b := c.ContextWindow * fracNum / fracDen
	if b < 500 {
		b = 500
	}
	return b
}

// SummarizeSafe 生成摘要，并保证摘要请求本身不超过模型窗口（否则摘要调用也会 400）。
// 策略：先试全量；失败则解析上游真实上限并据此截断重试（与虚高的本地配置解耦），
// 解析不到上限再按输入 token 逐级截断（25% → 10% → 4% 窗口）重试，直至成功或耗尽。
func (c *Compactor) SummarizeSafe(msgs []Message) (string, error) {
	if c == nil || c.Summarize == nil {
		return "", fmt.Errorf("compactor not configured")
	}
	summary, err := c.Summarize(msgs)
	if err == nil {
		return summary, nil
	}
	// 关键：上游 400 里带真实上限（如 "100000 maximum"）时，直接用它截断——
	// 用户把 context_window 配成 1M 时，按 1M 的 25%/10% 截仍然爆 100k 上游。
	if limit := parseContextLimit(err); limit > 0 {
		budget := c.summarizeSafeBudget(limit, 1, 1)
		if trimmed := TrimMessagesToBudget(msgs, budget); len(trimmed) > 0 {
			if s, e2 := c.Summarize(trimmed); e2 == nil {
				return s, nil
			}
		}
	}
	// 逐级缩减输入（25% → 10% → 4% 窗口）重试
	for _, frac := range []float64{0.25, 0.10, 0.04} {
		budget := int(float64(c.ContextWindow) * frac)
		if budget < 500 {
			budget = 500
		}
		trimmed := TrimMessagesToBudget(msgs, budget)
		if len(trimmed) == 0 {
			continue
		}
		if s, e2 := c.Summarize(trimmed); e2 == nil {
			return s, nil
		}
	}
	return "", fmt.Errorf("summarize failed after trim: %w", err)
}

// TrimMessagesToBudget 从头部累计消息直到超出 budget（保留更早历史，丢弃尾部），
// 供摘要输入超限时降级使用。
func TrimMessagesToBudget(msgs []Message, budget int) []Message {
	var out []Message
	acc := 0
	for _, m := range msgs {
		t := EstimateTokens(m)
		if acc+t > budget && len(out) > 0 {
			break
		}
		out = append(out, m)
		acc += t
	}
	return out
}

// CompactForce 强制压缩（上下文溢出兜底）：不受 ShouldCompact 本地估算约束。
// 保留最近 keepTokens（≤0 时取 KeepRecentTokens/2，即"只保留一半"），
// 摘要输入超限时自动降级截断。
func (c *Compactor) CompactForce(msgs []Message, keepTokens int) ([]Message, error) {
	if c == nil || c.Summarize == nil {
		return msgs, fmt.Errorf("compactor not configured")
	}
	if keepTokens <= 0 {
		keepTokens = c.KeepRecentTokens / 2
	}
	cut := c.FindCutPointAt(msgs, keepTokens)
	if cut <= 0 {
		// 本地估算偏小（服务端实测超限但估算不足）→ 找不到 token 切点。
		// 回退：按「消息条数」折半，保留最近一半（符合"只保留一半历史"的兜底策略），
		// 找 len/2 附近最近的合法切点。
		mid := len(msgs) / 2
		for j := mid; j >= 1; j-- {
			if msgs[j].IsCutPoint() {
				cut = j
				break
			}
		}
		if cut <= 0 { // 仍无切点：逐条向后找第一个合法切点
			for j := 1; j < len(msgs); j++ {
				if msgs[j].IsCutPoint() {
					cut = j
					break
				}
			}
		}
		if cut <= 0 {
			return msgs, fmt.Errorf("no cut point available")
		}
	}
	toSummarize := msgs[:cut]
	keep := msgs[cut:]
	summary, err := c.SummarizeSafe(toSummarize)
	if err != nil {
		return msgs, err
	}
	var out []Message
	if len(msgs) > 0 && msgs[0].Role == RoleSystem {
		out = append(out, msgs[0])
	}
	out = append(out, Message{Role: RoleUser, Content: strings.TrimSpace(summary), Kind: KindSummary})
	out = append(out, keep...)
	return out, nil
}

// Compact 执行压缩：找到切点 → 对切点前消息生成摘要 → 返回新消息列表。
// 结构: [system?] + [summary(user, KindSummary)] + [cut: 保留的最近消息]
//
// split user span（参照 pi）：当切点落在某个 user span 内部（该 span 自身就超过
// KeepRecentTokens）时，额外为该 span 的前缀生成一份摘要，与历史摘要合并。
// 否则摘要里只有"用户想做什么"的概述，而该轮的具体进展（改了哪些文件、遇到什么错）
// 会因为前半段被摘要、后半段被保留而语义断裂。
func (c *Compactor) Compact(msgs []Message) ([]Message, error) {
	if c == nil || c.Summarize == nil {
		return msgs, nil
	}
	cut := c.FindCutPoint(msgs)
	if cut <= 0 {
		return msgs, nil
	}
	toSummarize := msgs[:cut]
	keep := msgs[cut:]
	summary, err := c.SummarizeSafe(toSummarize)
	if err != nil {
		return msgs, fmt.Errorf("summarize: %w", err)
	}
	summary = strings.TrimSpace(summary)
	// 空摘要绝不能当作成功：写进会话就是「静默丢弃前面所有消息」，
	// 比不压缩更糟（模型彻底失去这段历史且无任何补偿）。
	if summary == "" {
		return msgs, fmt.Errorf("summarize 返回空摘要（可能被模型输出上限截断或只产出 reasoning），放弃本次压缩")
	}

	// split user span：切点在 span 内部，该 span 的前缀部分需要单独摘要
	if isSplitUserSpan(msgs, cut) {
		prefix := splitSpanPrefix(msgs, cut)
		if len(prefix) > 0 {
			prefixSummary, perr := c.SummarizeSafe(prefix)
			if perr == nil && strings.TrimSpace(prefixSummary) != "" {
				summary = summary + "\n\n## 当前用户消息的前半段（已完成部分）\n" + strings.TrimSpace(prefixSummary)
			}
			// 前缀摘要失败不阻断主流程：已有历史摘要仍可用
		}
	}

	// 重建：保留已有 system（不新增空占位），插入摘要，再接保留消息
	var out []Message
	if len(msgs) > 0 && msgs[0].Role == RoleSystem {
		out = append(out, msgs[0])
	}
	out = append(out, Message{Role: RoleUser, Content: summary, Kind: KindSummary})
	out = append(out, keep...)

	// 压缩必须真的变小，否则这次摘要纯属浪费（还多花了一次 LLM 调用）。
	// 典型场景：KeepRecentTokens 过小 → 保留的消息本身就接近原大小，
	// 再叠加摘要开销反而更大。这种情况宁可放弃，也不写一条「越压越大」的记录。
	if before, after := EstimateMessages(msgs), EstimateMessages(out); after >= before {
		return msgs, fmt.Errorf("压缩后未变小（%d → %d tokens），放弃本次压缩", before, after)
	}
	return out, nil
}

// SegmentResult CompactSegment 的压缩结果。
type SegmentResult struct {
	Messages []Message // 压缩后的完整消息序列（前缀 + 摘要 + 保留段 + 段后内容）
	NewTo    int       // 压缩后「历史段」的结束下标（供调用方更新段边界）
	// Dropped 被摘要掉的会话消息条数（不含摘要消息本身，也不含已有的
	// KindSummary）。调用方拿它换算会话文件里的「保留起点」。
	Dropped   int
	Compacted bool
}

// CompactSegment 只压缩 msgs[from:to] 这一段（通常是「本轮之前的会话历史」），
// 段外内容原样保留：msgs[:from] + [摘要] + msgs[cut:to] + msgs[to:]。
//
// 为什么不压本轮：mizar 的调用方（TUI/CLI/WebUI）在 Run 返回后才把本轮
// user + 工具交换 + reply 追加进 Initial。若切点落进本轮，压缩结果回写 Initial
// 之后调用方又会把同一批消息追加一遍——上下文不降反升，且下一轮再次越线、
// 再摘要一次（每轮白烧一次 LLM 调用）。
func (c *Compactor) CompactSegment(msgs []Message, from, to int) (SegmentResult, error) {
	res := SegmentResult{Messages: msgs, NewTo: to}
	if c == nil || c.Summarize == nil {
		return res, fmt.Errorf("compactor not configured")
	}
	if from < 0 || to > len(msgs) || from >= to {
		return res, nil
	}
	cutRel := c.FindCutPoint(msgs[from:to])
	if cutRel <= 0 {
		return res, nil // 段内没有合法切点，原样返回
	}
	cut := from + cutRel
	toSummarize := msgs[from:cut]
	keep := msgs[cut:to]

	// 自动压缩用 SummarizeSafe：摘要请求本身可能超限（上游真实上限可能远低于
	// 用户配置的 context_window），失败时从 400 错误解析真实上限并截断重试。
	// 修复前这里直接 c.Summarize 全量发送 → 摘要请求 400 → compact_fail。
	summary, err := c.SummarizeSafe(toSummarize)
	if err != nil {
		return res, fmt.Errorf("summarize: %w", err)
	}
	summary = strings.TrimSpace(summary)
	// 空摘要绝不能当作成功：写进会话就是「静默丢弃前面所有消息」。
	if summary == "" {
		return res, fmt.Errorf("summarize 返回空摘要（可能被模型输出上限截断或只产出 reasoning），放弃本次压缩")
	}
	// split user span：切点落在某个 user span 内部时，补一份前缀摘要。
	if isSplitUserSpan(msgs, cut) {
		if prefix := splitSpanPrefix(msgs, cut); len(prefix) > 0 {
			if ps, perr := c.SummarizeSafe(prefix); perr == nil && strings.TrimSpace(ps) != "" {
				summary = summary + "\n\n## 当前用户消息的前半段（已完成部分）\n" + strings.TrimSpace(ps)
			}
		}
	}

	out := make([]Message, 0, len(msgs)-len(toSummarize)+1)
	out = append(out, msgs[:from]...)
	out = append(out, Message{Role: RoleUser, Content: summary, Kind: KindSummary})
	out = append(out, keep...)
	out = append(out, msgs[to:]...)

	if before, after := EstimateMessages(msgs), EstimateMessages(out); after >= before {
		return res, fmt.Errorf("压缩后未变小（%d → %d tokens），放弃本次压缩", before, after)
	}

	dropped := 0
	for _, m := range toSummarize {
		if m.Kind != KindSummary {
			dropped++
		}
	}
	return SegmentResult{
		Messages:  out,
		NewTo:     from + 1 + len(keep),
		Dropped:   dropped,
		Compacted: true,
	}, nil
}

// isSplitUserSpan 判断切点是否落在某个 user span 的内部。
// user span = 从一条 user 消息开始，到下一个 user 消息之前的所有消息。
// cut 指向 span 内部（即 cut 往前找最近的一条 user 消息之后还有内容被切走）时为 true。
func isSplitUserSpan(msgs []Message, cut int) bool {
	if cut <= 0 || cut >= len(msgs) {
		return false
	}
	// 切点本身就是 user 消息 → 正好切在 span 边界，不是 split
	if msgs[cut].Role == RoleUser && msgs[cut].Kind != KindToolResult && msgs[cut].Kind != KindSummary {
		return false
	}
	// 从 cut 往前找该 span 的起始 user 消息（摘要消息不是 span 起点，
	// 否则会把上一份摘要再摘要一遍）
	for i := cut - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser && msgs[i].Kind != KindToolResult && msgs[i].Kind != KindSummary {
			return true // 找到 span 起点，且它 < cut → 该 span 被切开
		}
	}
	return false
}

// splitSpanPrefix 返回被切开的 user span 中属于"前缀"的那部分消息（span 起点到 cut）。
func splitSpanPrefix(msgs []Message, cut int) []Message {
	start := -1
	for i := cut - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser && msgs[i].Kind != KindToolResult && msgs[i].Kind != KindSummary {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	return msgs[start:cut]
}

// BuildSummaryInput 构造摘要模型的输入正文：序列化对话 + 累计文件清单。
// 由 LLM 层（llm.SummarizeMessages）调用，保证序列化与文件追踪只有一处实现。
func BuildSummaryInput(msgs []Message) string {
	var sb strings.Builder
	sb.WriteString(SummaryPrompt)
	sb.WriteString("\n\n--- conversation ---\n")
	sb.WriteString(serializeConversation(msgs))
	reads, modified := collectFileTracking(msgs)
	if track := renderFileTracking(reads, modified); track != "" {
		sb.WriteString("\n--- files touched ---\n")
		sb.WriteString(track)
	}
	return sb.String()
}

// SummaryPrompt 生成摘要提示词（供 LLM 调用方使用）。
// 参照 pi 的 SUMMARIZATION_PROMPT 结构化格式。
const SummaryPrompt = `The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.

Use this EXACT format:

## Goal
[What is the user trying to accomplish?]

## Constraints & Preferences
- [Requirements, constraints, or preferences the user stated — exact wording when it matters]
- [Or "(none)" if the user stated none]

## Progress
### Done
- [x] [Completed tasks/changes]

### In Progress
- [ ] [Current work]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Data, examples, references, exact file paths, function names, error messages needed to continue]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, and error messages.`
