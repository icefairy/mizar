package agent

import (
	"strings"
	"testing"
)

// TestCompactSegmentKeepsTurn 只压历史段：段外（系统前缀、本轮消息）必须原样保留。
// 历史被压掉后若把本轮也一起压掉，调用方在 Run 返回后重新追加本轮就会重复，
// 上下文不降反升。
func TestCompactSegmentKeepsTurn(t *testing.T) {
	c := DefaultCompactor(func(msgs []Message) (string, error) { return "## Goal\n摘要", nil })
	c.ContextWindow = 1000
	c.ReserveTokens = 100
	c.KeepRecentTokens = 100 // 小预算 → 历史段里必有切点

	msgs := []Message{
		{Role: RoleSystem, Content: "SYS"},
		{Role: RoleUser, Content: strings.Repeat("a", 350)},
		{Role: RoleAssistant, Content: strings.Repeat("b", 350)},
		{Role: RoleUser, Content: strings.Repeat("c", 350)},
		{Role: RoleAssistant, Content: strings.Repeat("d", 350)},
		{Role: RoleUser, Content: "本轮问题"},
	}
	turnBefore := len(msgs) - 1

	res, err := c.CompactSegment(msgs, 1, turnBefore)
	if err != nil {
		t.Fatalf("CompactSegment: %v", err)
	}
	if !res.Compacted {
		t.Fatal("历史段有切点，应该压缩")
	}
	// 从后往前累计到 KeepRecentTokens(100) 即停在最后一条（100 tokens）→ 切点在下标 4
	if res.Dropped != 3 {
		t.Errorf("应摘要掉 3 条历史消息，实际 %d", res.Dropped)
	}
	// 段外：系统前缀与本轮消息保持原位
	if res.Messages[0].Content != "SYS" {
		t.Errorf("系统前缀被改动: %q", res.Messages[0].Content)
	}
	if last := res.Messages[len(res.Messages)-1]; last.Content != "本轮问题" {
		t.Errorf("本轮消息被改动: %q", last.Content)
	}
	if res.Messages[1].Kind != KindSummary {
		t.Errorf("摘要应插在历史段起点（下标 1），实际 kind=%q", res.Messages[1].Kind)
	}
	if res.NewTo != len(res.Messages)-1 {
		t.Errorf("NewTo 应指向本轮消息起点，实际 %d / len=%d", res.NewTo, len(res.Messages))
	}
}

// TestCompactionWritesBackInitial 压缩后必须把结果回写会话历史。
//
// 回归用例：压缩只改本次 Run 的局部 msgs，调用方（TUI/CLI）在 Run 结束后把
// 压缩前的整段历史又重新追加进 Initial —— 状态栏永远停在压缩前的百分比
// （用户看到「上下文 102% 却一直不压缩」），且每轮白烧一次摘要调用。
func TestCompactionWritesBackInitial(t *testing.T) {
	var summarized []Message
	a, _, _ := newTestAgent(
		"{\"action\":\"reply\",\"text\":\"ok\"}",
		"{\"action\":\"reply\",\"text\":\"ok\"}",
	)
	a.Compactor = DefaultCompactor(func(msgs []Message) (string, error) {
		summarized = append([]Message(nil), msgs...)
		return "## Goal\n压缩摘要", nil
	})
	a.Compactor.ContextWindow = 3000
	a.Compactor.ReserveTokens = 300
	a.Compactor.KeepRecentTokens = 200

	// 造 3 轮历史（每条约 100~200 tokens）
	for i := 0; i < 3; i++ {
		a.Initial = append(a.Initial,
			Message{Role: RoleUser, Content: strings.Repeat("用户问题", 50)},
			Message{Role: RoleAssistant, Content: strings.Repeat("回答内容", 50)},
		)
	}
	before := EstimateMessages(a.Initial)
	if _, err := a.Run("继续"); err != nil {
		t.Fatalf("run: %v", err)
	}

	for _, m := range summarized {
		if strings.Contains(m.Content, "继续") {
			t.Fatalf("摘要输入不应包含本轮消息（本轮由调用方追加）: %q", m.Content)
		}
	}
	after := EstimateMessages(a.Initial)
	if after >= before {
		t.Fatalf("压缩后会话历史应变小：%d → %d", before, after)
	}
	if len(a.Initial) == 0 || a.Initial[0].Kind != KindSummary {
		t.Fatalf("会话历史应被回写为「摘要 + 保留段」，实际首条 kind=%q content=%.20q",
			a.Initial[0].Kind, a.Initial[0].Content)
	}
	// 回写的历史里不能带本轮消息：调用方会再追加一次
	for _, m := range a.Initial {
		if m.Content == "继续" {
			t.Fatal("会话历史里不应包含本轮 user 消息（调用方追加时会重复）")
		}
	}

	// 模拟调用方（TUI/CLI）在 Run 结束后追加本轮消息，再跑一轮：
	// 压缩成果必须留在 Initial 里，下一轮不应再摘要一次（否则每轮白烧一次调用）。
	a.Initial = append(a.Initial,
		Message{Role: RoleUser, Content: "下一轮问题"},
		Message{Role: RoleAssistant, Content: "ok"},
	)
	before2 := EstimateMessages(a.Initial)
	summarized = nil
	if _, err := a.Run("再问一句"); err != nil {
		t.Fatalf("run2: %v", err)
	}
	if len(summarized) > 0 {
		t.Fatalf("第二轮不应再次触发摘要（历史已压缩），实际摘要了 %d 条消息（%d tokens）",
			len(summarized), before2)
	}
}
