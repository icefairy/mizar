package agent

import (
	"strings"
	"testing"
)

// P0（2026-12-08）：SkillRelevant(task) 按本轮任务挑选技能段。原先以 RoleSystem
// 注入在历史之前，出口 MergeSystemMessages 把它并进第一条 system——任务文本一变，
// system 整条字节级改写，其后全部历史前缀缓存作废（注释声称"不破坏缓存"，实现相反）。
// 修法：改为 KindSkill 的 user 消息追加在「历史之后、turnMsg 之前」，只有它自己
// 一条失效。下面三个测试锁定新契约。

func TestSkillRelevantNotInSystem(t *testing.T) {
	a := New(&scriptLLM{fn: func(msgs []Message) (string, error) {
		return `{"action":"reply","text":"ok"}`, nil
	}}, testManager(t))
	a.SkillRelevant = func(task string) string {
		return "## 相关技能\n- 用中文思考\n- 结论先行"
	}
	if _, err := a.Run("处理任务"); err != nil {
		t.Fatal(err)
	}
	// MergeSystemMessages 之前，内部序列里技能必须是独立 user 消息，绝不能是 system。
	// scriptLLM 默认返回 reply，捕获请求需要显式 fn。这里直接查 SystemPrompt 不含技能文本。
	p := a.SystemPrompt()
	if strings.Contains(p, "相关技能") || strings.Contains(p, "结论先行") {
		t.Errorf("技能不应拼进 system 前缀（会作废整条历史缓存）:\n%s", p)
	}
}

// 核心回归：两轮任务不同 → 技能内容不同，但「system + 历史」前缀逐字节相同，
// 只有 KindSkill 那一条内容变了。这是缓存命中率不再断崖的保证。
func TestSkillChangeKeepsHistoryPrefixStable(t *testing.T) {
	var runs [][]Message
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		runs = append(runs, append([]Message(nil), msgs...))
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()
	a.SkillRelevant = func(task string) string {
		return "SKILL-FOR-" + task
	}
	// 两轮历史完全相同，只改任务（从而改技能内容）。
	a.Initial = []Message{
		{Role: RoleUser, Content: "固定历史问题"},
		{Role: RoleAssistant, Content: "固定历史回复"},
	}
	if _, err := a.Run("任务A"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run("任务B"); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("捕获请求数 = %d，应为 2", len(runs))
	}

	findSkill := func(msgs []Message) int {
		for i, m := range msgs {
			if m.Kind == KindSkill {
				return i
			}
		}
		return -1
	}
	i0, i1 := findSkill(runs[0]), findSkill(runs[1])
	if i0 < 0 || i1 < 0 {
		t.Fatalf("两轮都应有 KindSkill 消息，got %d / %d", i0, i1)
	}
	if runs[0][i0].Role != RoleUser {
		t.Errorf("技能消息角色 = %s，应为 user（system 会破坏前缀）", runs[0][i0].Role)
	}
	if i0 != i1 {
		t.Errorf("技能消息位置漂移: %d → %d（应固定在历史之后、turnMsg 之前）", i0, i1)
	}
	// 技能消息之前的一切逐字节相同（system + 历史前缀稳定）。
	for i := 0; i < i0; i++ {
		if runs[0][i].Role != runs[1][i].Role || runs[0][i].Content != runs[1][i].Content {
			t.Fatalf("第 %d 条前缀变化（缓存会失效）：\n第一轮 %.80q\n第二轮 %.80q",
				i, runs[0][i].Content, runs[1][i].Content)
		}
	}
	if !strings.Contains(runs[0][i0].Content, "任务A") || !strings.Contains(runs[1][i1].Content, "任务B") {
		t.Errorf("技能内容未按任务更新: %q / %q", runs[0][i0].Content, runs[1][i1].Content)
	}
	// 技能消息必须在最后一条之前（turnMsg 在它之后）。
	if i0 >= len(runs[0])-1 || i1 >= len(runs[1])-1 {
		t.Error("技能消息应在 turnMsg 之前")
	}
	// 位置纪律：技能必须在历史之后（历史末条是"固定历史回复"）。
	histTail := -1
	for i, m := range runs[0] {
		if m.Content == "固定历史回复" {
			histTail = i
		}
	}
	if histTail < 0 || i0 <= histTail {
		t.Errorf("技能消息应在历史之后: histTail=%d skillIdx=%d", histTail, i0)
	}
}

func TestSkillNotCutPoint(t *testing.T) {
	if (Message{Role: RoleUser, Kind: KindSkill, Content: "skill"}).IsCutPoint() {
		t.Error("KindSkill 不应作为压缩切点（它是每轮重算的运行时注入，不是对话内容）")
	}
}
