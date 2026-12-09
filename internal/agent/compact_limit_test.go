package agent

import (
	"errors"
	"strings"
	"testing"
)

// parseContextLimit 必须能从上游 400 错误里解析出真实上下文上限，
// 使摘要输入截断与用户虚高的 context_window 配置解耦。
func TestParseContextLimit(t *testing.T) {
	cases := []struct {
		err  string
		want int
	}{
		{`llm status 400: {"code":11115,"msg":"prompt is too long: 100001 tokens > 100000 maximum"}`, 100000},
		{`llm status 400: prompt is too long: 200001 tokens > 200000 maximum`, 200000},
		{`llm status 400: maximum context length is 128000 tokens, however you requested 130000 tokens`, 128000},
		{`llm status 400: this model's maximum context length is 8192 tokens`, 8192},
		{`llm status 400: something else entirely`, 0},
		{`network timeout`, 0},
	}
	for _, c := range cases {
		got := parseContextLimit(errors.New(c.err))
		if got != c.want {
			t.Errorf("parseContextLimit(%q) = %d, want %d", c.err, got, c.want)
		}
	}
}

// 回归：用户把 context_window 配成 1M，上游真实上限只有 100k。
// 第一次全量摘要请求报 400 且错误里带 "100000 maximum"。
// 修复后：SummarizeSafe 应解析出 100k，直接用 80%(=80000) 预算截断重试，
// 第二次就成功——而不是按 1M 窗口的 25%(=250k)/10%(=100k) 前两次白烧仍失败。
func TestSummarizeSafe_UsesUpstreamLimitFromError(t *testing.T) {
	calls := 0
	c := DefaultCompactor(func(msgs []Message) (string, error) {
		calls++
		est := EstimateMessages(msgs)
		if est > 100000 {
			return "", errors.New(`llm status 400: {"msg":"prompt is too long: 100001 tokens > 100000 maximum"}`)
		}
		return "## Goal\n摘要成功", nil
	})
	c.ContextWindow = 1000000 // 用户虚高配置

	msgs := []Message{{Role: RoleSystem, Content: "sys"}}
	for i := 0; i < 400; i++ {
		msgs = append(msgs, Message{Role: RoleUser, Content: strings.Repeat("内容", 500)})
	}
	s, err := c.SummarizeSafe(msgs)
	if err != nil {
		t.Fatalf("SummarizeSafe 应降级成功: %v", err)
	}
	if !strings.Contains(s, "摘要成功") {
		t.Fatalf("摘要内容异常: %q", s)
	}
	if calls > 2 {
		t.Fatalf("解析出上游上限后应最多 2 次调用（全量 1 次 + 截断 1 次），实际 %d 次", calls)
	}
}

// 回归（用户实际报错场景）：自动压缩 CompactSegment 在"本地配 1M / 上游真实 100k"下，
// 摘要请求第一次超限报 400，SummarizeSafe 解析出 100k 并截断重试成功 → 压缩整体成功。
// 修复前：CompactSegment 直接 c.Summarize 全量 → 400 → compact_fail，压缩永远失败。
func TestCompactSegment_UpstreamLimitFromError(t *testing.T) {
	calls := 0
	c := DefaultCompactor(func(msgs []Message) (string, error) {
		calls++
		if EstimateMessages(msgs) > 100000 {
			return "", errors.New(`llm status 400: {"code":11115,"msg":"prompt is too long: 100001 tokens > 100000 maximum"}`)
		}
		return "## Goal\n摘要成功", nil
	})
	c.ContextWindow = 1000000 // 用户虚高配置
	c.ReserveTokens = 200000
	c.KeepRecentTokens = 150000

	msgs := []Message{{Role: RoleSystem, Content: "SYS"}}
	for i := 0; i < 400; i++ {
		msgs = append(msgs, Message{Role: RoleUser, Content: strings.Repeat("历史内容", 200)})
	}
	msgs = append(msgs, Message{Role: RoleUser, Content: "本轮问题"})

	res, err := c.CompactSegment(msgs, 1, len(msgs)-1)
	if err != nil {
		t.Fatalf("CompactSegment 应靠解析上游上限自愈成功，实际: %v", err)
	}
	if !res.Compacted {
		t.Fatal("应完成压缩")
	}
	if calls < 2 {
		t.Fatalf("应触发至少一次截断重试，实际调用 %d 次", calls)
	}
	// 系统前缀与本轮问题必须原样保留
	if res.Messages[0].Content != "SYS" {
		t.Errorf("系统前缀被改动")
	}
	if last := res.Messages[len(res.Messages)-1]; last.Content != "本轮问题" {
		t.Errorf("本轮消息被改动")
	}
}
