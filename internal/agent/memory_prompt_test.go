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

// 核心回归：memory 内容变化后，前一轮与本轮的「system + 历史」前缀逐字节相同，
// 只有 memory 消息这一条的内容变了——这正是缓存命中率不再断崖的保证。
func TestMemoryChangeKeepsHistoryPrefixStable(t *testing.T) {
	var runs [][]Message
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		runs = append(runs, append([]Message(nil), msgs...))
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()
	a.SetMemoryPrompt("【记忆快照 v1】用户偏好结论先行")
	// 两轮保持完全相同的历史，只改 memory（模拟 memory 工具写入一条新事实）。
	// 注意：不能把第一轮消息塞回 Initial——历史长度变了，memory 的绝对下标
	// 自然后移，那是正常的；要验的是「相同历史下 memory 变化不影响前面前缀」。
	a.Initial = []Message{
		{Role: RoleUser, Content: "固定历史问题"},
		{Role: RoleAssistant, Content: "固定历史回复"},
	}

	if _, err := a.Run("第一轮"); err != nil {
		t.Fatal(err)
	}
	a.SetMemoryPrompt("【记忆快照 v2】用户偏好结论先行 + 新增：用中文")
	if _, err := a.Run("第二轮"); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("捕获请求数 = %d，应为 2", len(runs))
	}

	// 找两轮里的 memory 消息下标，验证它前面的一切逐字节相同
	findMem := func(msgs []Message) int {
		for i, m := range msgs {
			if m.Kind == KindMemory {
				return i
			}
		}
		return -1
	}
	i0, i1 := findMem(runs[0]), findMem(runs[1])
	if i0 < 0 || i1 < 0 {
		t.Fatalf("两轮都应有 memory 消息，got %d / %d", i0, i1)
	}
	if i0 != i1 {
		t.Errorf("memory 消息位置漂移: %d → %d（应固定在历史之后、本轮 user 之前）", i0, i1)
	}
	for i := 0; i < i0; i++ {
		if runs[0][i].Role != runs[1][i].Role || runs[0][i].Content != runs[1][i].Content {
			t.Fatalf("第 %d 条前缀变化（缓存会失效）：\n第一轮 %.80q\n第二轮 %.80q",
				i, runs[0][i].Content, runs[1][i].Content)
		}
	}
	if !strings.Contains(runs[0][i0].Content, "v1") || !strings.Contains(runs[1][i1].Content, "v2") {
		t.Errorf("memory 内容未更新: %q / %q", runs[0][i0].Content, runs[1][i1].Content)
	}
	// memory 消息必须是本轮最后一条之前（turnMsg 在它之后）
	if i0 >= len(runs[0])-1 || i1 >= len(runs[1])-1 {
		t.Error("memory 消息应在 turnMsg 之前")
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
