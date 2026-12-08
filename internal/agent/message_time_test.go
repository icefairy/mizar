package agent

import (
	"strings"
	"testing"
	"time"
)

// 时间感知：历史消息隔了很久再继续时，模型必须能意识到时间已流逝。

func TestHistoryTimeNoticeShortGapSilent(t *testing.T) {
	now := time.Date(2026, 10, 21, 15, 0, 0, 0, time.Local)
	msgs := []Message{
		{Role: RoleUser, Content: "hi", Timestamp: now.Add(-10 * time.Minute).Format(time.RFC3339)},
	}
	if got := HistoryTimeNotice(msgs, now); got != "" {
		t.Fatalf("短间隔不应提示，got %q", got)
	}
}

func TestHistoryTimeNoticeLongGap(t *testing.T) {
	now := time.Date(2026, 10, 21, 15, 0, 0, 0, time.Local)
	msgs := []Message{
		{Role: RoleUser, Content: "hi", Timestamp: now.Add(-25 * time.Hour).Format(time.RFC3339)},
	}
	got := HistoryTimeNotice(msgs, now)
	if got == "" {
		t.Fatal("隔一天应提示")
	}
	if !strings.Contains(got, "1 天") {
		t.Fatalf("应包含间隔时长，got %q", got)
	}
	if !strings.Contains(got, "请勿假定上下文仍然连贯") {
		t.Fatalf("应明确提示不要假定连贯，got %q", got)
	}
}

func TestHistoryTimeNoticeSkipsUntimestampedTail(t *testing.T) {
	now := time.Date(2026, 10, 21, 15, 0, 0, 0, time.Local)
	// 尾部消息无时间戳（旧数据）→ 向前找最近一条带时间戳的
	msgs := []Message{
		{Role: RoleUser, Content: "old", Timestamp: now.Add(-3 * 24 * time.Hour).Format(time.RFC3339)},
		{Role: RoleAssistant, Content: "reply"},
	}
	got := HistoryTimeNotice(msgs, now)
	if !strings.Contains(got, "3 天") {
		t.Fatalf("应跳过无时间戳的尾部消息，got %q", got)
	}
}

func TestHistoryTimeNoticeNoTimestamp(t *testing.T) {
	msgs := []Message{{Role: RoleUser, Content: "hi"}}
	if got := HistoryTimeNotice(msgs, time.Now()); got != "" {
		t.Fatalf("无时间戳不应编造提示，got %q", got)
	}
}

func TestTimeContext(t *testing.T) {
	ts := time.Date(2026, 10, 21, 15, 4, 5, 0, time.Local).Format(time.RFC3339)
	got := TimeContext(ts)
	if !strings.Contains(got, "2026-10-21 15:04:05") || !strings.Contains(got, "周三") {
		t.Fatalf("时间说明不完整: %q", got)
	}
	if TimeContext("") != "" || TimeContext("not-a-time") != "" {
		t.Fatal("非法时间戳应返回空串")
	}
}

func TestHumanDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "不到 1 分钟"},
		{5 * time.Minute, "5 分钟"},
		{2*time.Hour + 30*time.Minute, "2 小时"},
		{25 * time.Hour, "1 天 1 小时"},
		{10 * 24 * time.Hour, "10 天"},
	}
	for _, c := range cases {
		if got := humanDuration(c.d); got != c.want {
			t.Errorf("humanDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// TestRunNoClientClockInjection 验证 Run 不再在客户端注入时钟/时间提示。
// 2026-12-08 起时间感知交给上游璇玑网关 InjectTimeLine（注入到最后一条 user，不进历史前缀）；
// 客户端挂「当前实时时间」会在每轮 turn 尾部塞入逐秒变化内容，破坏 turn 前缀复用。
func TestRunNoClientClockInjection(t *testing.T) {
	var got []Message
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		got = append([]Message(nil), msgs...)
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()

	now := time.Date(2026, 10, 21, 15, 0, 0, 0, time.Local)
	a.Initial = []Message{
		{Role: RoleUser, Content: "之前的问题", Timestamp: now.Add(-48 * time.Hour).Format(time.RFC3339)},
		{Role: RoleAssistant, Content: "之前的回答", Timestamp: now.Add(-48 * time.Hour).Format(time.RFC3339)},
	}
	if _, err := a.Run("继续"); err != nil {
		t.Fatal(err)
	}
	for i, m := range got {
		if strings.Contains(m.Content, "当前实时时间") || strings.Contains(m.Content, "【时间提示】") {
			t.Fatalf("客户端不应再注入时钟/时间提示（交给网关），第 %d 条: %q", i, m.Content)
		}
	}
	// system + 2 历史 + turn = 4 条；turn 必须是纯任务文本
	if len(got) < 4 {
		t.Fatalf("消息数异常: %d", len(got))
	}
	last := got[len(got)-1]
	if last.Role != RoleUser || last.Content != "继续" {
		t.Fatalf("最后一条应为本轮纯任务 user 消息，got role=%s content=%q", last.Role, last.Content)
	}
}

// 前缀缓存不变式：无客户端时钟后，两轮之间「system + 历史 + 上一轮 turn」必须逐字节相同。
func TestRunKeepsCacheablePrefixStable(t *testing.T) {
	var runs [][]Message
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		runs = append(runs, append([]Message(nil), msgs...))
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()

	if _, err := a.Run("第一轮"); err != nil {
		t.Fatal(err)
	}
	// 模拟第二轮：上一轮 turn + reply 进入历史
	a.Initial = []Message{
		{Role: RoleUser, Content: "第一轮"},
		{Role: RoleAssistant, Content: "ok"},
	}
	if _, err := a.Run("第二轮"); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("捕获请求数 = %d，应为 2", len(runs))
	}
	// 第一轮请求：[system, turn"第一轮"]；第二轮：[system, user"第一轮", assistant"ok", turn"第二轮"]。
	// 第一轮请求整体应作为第二轮请求的前缀，逐条比对。
	for i := 0; i < len(runs[0]); i++ {
		if i >= len(runs[1]) {
			t.Fatalf("第二轮消息数偏少: %d vs %d", len(runs[1]), len(runs[0]))
		}
		if runs[0][i].Role != runs[1][i].Role || runs[0][i].Content != runs[1][i].Content {
			t.Fatalf("第 %d 条前缀发生变化（缓存会失效）：\n第一轮 %.80q\n第二轮 %.80q",
				i, runs[0][i].Content, runs[1][i].Content)
		}
	}
	if got := runs[1][len(runs[1])-1].Content; got != "第二轮" {
		t.Fatalf("第二轮末条应为本轮纯任务文本, got %q", got)
	}
}

// TestRunTimeContextDoesNotPolluteInitial 注入不得写回 a.Initial（否则每轮累积）。
func TestRunTimeContextDoesNotPolluteInitial(t *testing.T) {
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()
	before := len(a.Initial)
	if _, err := a.Run("task"); err != nil {
		t.Fatal(err)
	}
	if len(a.Initial) != before {
		t.Fatalf("Initial 被污染: %d → %d", before, len(a.Initial))
	}
}
