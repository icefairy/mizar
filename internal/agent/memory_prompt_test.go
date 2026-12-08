package agent

import (
	"strings"
	"testing"
)

// P1（2026-12-07）：结构化记忆从 system 前缀移到「历史之后、本轮 user 之前」
// 以 KindMemory 消息追加。这样 memory 写入只作废它自己一条，前面 system + 长历史
// 逐字节稳定，不再因一次记忆写入让整条缓存前缀断崖。
//
// 旧的 TestMemoryPromptInjected / TestSetMemoryPromptInvalidatesCache 断言的是
// "memory 在 system 里 / SetMemoryPrompt 清缓存"——正是 P1 要废弃的行为，
// 已由下面三个测试替换为新契约。

func TestMemoryPromptNotInSystem(t *testing.T) {
	a := New(&scriptLLM{}, testManager(t))
	a.MemoryPrompt = "\n## 结构化记忆（MEMORY.md）\n### user\n- 偏好结论先行\n"
	p := a.SystemPrompt()
	if strings.Contains(p, "结构化记忆") || strings.Contains(p, "偏好结论先行") {
		t.Errorf("memory 不应再拼进 system 前缀（会作废整条历史缓存）:\n%s", p)
	}
}

func TestSetMemoryPromptKeepsSystemCache(t *testing.T) {
	a := New(&scriptLLM{}, testManager(t))
	a.MemoryPrompt = "\n## 结构化记忆\n- 旧事实\n"
	p1 := a.SystemPrompt()
	a.SetMemoryPrompt("\n## 结构化记忆\n- 新事实\n")
	p2 := a.SystemPrompt()
	if p1 != p2 {
		t.Error("SetMemoryPrompt 不应清空 system 缓存；system 前缀必须字节级不变")
	}
}

// 核心回归：memory 消息追加在 turn 之后。相同历史 + 相同任务下，memory 内容变化后，
// 「system + 历史 + 本轮 turn」前缀逐字节相同，只有 memory 这一条内容变——这是缓存
// 命中率不再断崖的保证（前缀可稳定延伸到整条 turn）。
func TestMemoryChangeKeepsHistoryPrefixStable(t *testing.T) {
	var runs [][]Message
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		runs = append(runs, append([]Message(nil), msgs...))
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()
	a.SetMemoryPrompt("【记忆快照 v1】用户偏好结论先行")
	// 两轮保持完全相同的历史 + 相同任务，只改 memory（模拟 memory 工具写入一条新事实）。
	a.Initial = []Message{
		{Role: RoleUser, Content: "固定历史问题"},
		{Role: RoleAssistant, Content: "固定历史回复"},
	}

	if _, err := a.Run("同一任务"); err != nil {
		t.Fatal(err)
	}
	a.SetMemoryPrompt("【记忆快照 v2】用户偏好结论先行 + 新增：用中文")
	if _, err := a.Run("同一任务"); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("捕获请求数 = %d，应为 2", len(runs))
	}

	findKind := func(msgs []Message, kind string) int {
		for i, m := range msgs {
			if m.Kind == kind {
				return i
			}
		}
		return -1
	}
	i0, i1 := findKind(runs[0], KindMemory), findKind(runs[1], KindMemory)
	if i0 < 0 || i1 < 0 {
		t.Fatalf("两轮都应有 memory 消息，got %d / %d", i0, i1)
	}
	if i0 != i1 {
		t.Errorf("memory 消息位置漂移: %d → %d（应固定在 turn 之后）", i0, i1)
	}
	// turn 索引（内容 = 任务文本）。
	t0 := -1
	for i, m := range runs[0] {
		if m.Content == "同一任务" {
			t0 = i
		}
	}
	if t0 < 0 {
		t.Fatal("找不到 turn 消息")
	}
	// memory 必须在 turn 之后（前缀延伸复用整条 turn）。
	if i0 <= t0 {
		t.Errorf("memory 应在 turn 之后: turnIdx=%d memIdx=%d", t0, i0)
	}
	// turn（含）之前的一切逐字节相同（system + 历史 + turn 前缀稳定）。
	for i := 0; i <= t0; i++ {
		if runs[0][i].Role != runs[1][i].Role || runs[0][i].Content != runs[1][i].Content {
			t.Fatalf("第 %d 条前缀变化（缓存会失效）：\n第一轮 %.80q\n第二轮 %.80q",
				i, runs[0][i].Content, runs[1][i].Content)
		}
	}
	if !strings.Contains(runs[0][i0].Content, "v1") || !strings.Contains(runs[1][i1].Content, "v2") {
		t.Errorf("memory 内容未更新: %q / %q", runs[0][i0].Content, runs[1][i1].Content)
	}
	// memory 应是最后一条（turn 之后）。
	if i0 != len(runs[0])-1 {
		t.Errorf("memory 应为最后一条, got idx=%d len=%d", i0, len(runs[0]))
	}
}

func TestMemoryPromptCloned(t *testing.T) {
	a := New(&scriptLLM{}, testManager(t))
	a.MemoryPrompt = "MEM-XYZ"
	b := a.Clone()
	if b.MemoryPrompt != "MEM-XYZ" {
		t.Errorf("Clone 应复制 MemoryPrompt，got %q", b.MemoryPrompt)
	}
}
