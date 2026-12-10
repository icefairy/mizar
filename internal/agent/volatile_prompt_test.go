package agent

import (
	"strings"
	"testing"
)

// TestVolatileNotInSystem 回归（v0.8.23）：工具清单 / 技能索引 / 插件说明必须
// 从 system 里挪出去，否则每次插件热加载、tool_search 加载工具、技能沉淀都会
// 重建整条 system，把它后面全部历史的前缀缓存一起作废。
func TestVolatileNotInSystem(t *testing.T) {
	a := New(&scriptLLM{}, testManager(t))
	a.SkillsPrompt = "## 可用技能\n- [技能:foo] 干点啥"
	a.PluginDir = "/tmp/plugins"

	sys := a.SystemPrompt()
	vol := a.VolatilePrompt()

	// volatile 段必须在 volatile 里
	for _, want := range []string{"可用技能", "插件目录", "ping"} {
		if !strings.Contains(vol, want) {
			t.Errorf("VolatilePrompt 缺少 %q:\n%s", want, vol)
		}
	}
	// 且必须在 system 外
	for _, bad := range []string{"可用技能", "插件目录", "- ping:"} {
		if strings.Contains(sys, bad) {
			t.Errorf("system 前缀不该含 volatile 内容 %q（会作废整条历史缓存）:\n%s", bad, sys)
		}
	}
}

// TestVolatileMessageIsUserRole 关键约束：volatile 必须以 **user** 角色出现在消息流里。
//
// 为什么不能用 system：网关（璇玑等）为兼容「system 只能出现一次」的严格上游，
// 会把所有 role=system 的消息合并回首位——那样挪出来等于没挪。
func TestVolatileMessageIsUserRole(t *testing.T) {
	var got []Message
	llm := &scriptLLM{fn: func(msgs []Message) (string, error) {
		got = append([]Message(nil), msgs...)
		return `{"action":"reply","text":"ok"}`, nil
	}}
	a := New(llm, testManager(t))
	a.Hooks = NewHooks()
	a.PluginDir = "/tmp/plugins" // 让 volatile 非空

	if _, err := a.Run("任务"); err != nil {
		t.Fatal(err)
	}
	idx := -1
	for i, m := range got {
		if m.Kind == KindVolatile {
			idx = i
			if m.Role != RoleUser {
				t.Fatalf("volatile 消息角色 = %s，必须是 user（system 会被网关合并回首位）", m.Role)
			}
		}
	}
	if idx < 0 {
		t.Fatal("消息流里应有一条 KindVolatile（工具/技能清单）")
	}
	// 必须在本轮 turn 之后：放之前会挤掉 turn 在历史里的位置，前缀在历史末尾就断
	turnIdx := -1
	for i, m := range got {
		if m.Role == RoleUser && m.Kind == "" {
			turnIdx = i
		}
	}
	if turnIdx < 0 || idx < turnIdx {
		t.Fatalf("volatile 应在 turn 之后（turn=%d volatile=%d），否则前缀复用不到整条 turn", turnIdx, idx)
	}
	// 且整个流里只有一条 system，且在首位（严格上游的硬约束）
	sysCount := 0
	for i, m := range got {
		if m.Role == RoleSystem {
			sysCount++
			if i != 0 {
				t.Fatalf("system 必须只在首位, 发现 index=%d", i)
			}
		}
	}
	if sysCount != 1 {
		t.Fatalf("system 条数 = %d，必须恰好 1（下游严格上游要求）", sysCount)
	}
}

// TestVolatileNotCutPoint volatile 消息不能作为压缩切点（它是每轮重算的运行时注入）。
func TestVolatileNotCutPoint(t *testing.T) {
	if (Message{Role: RoleUser, Kind: KindVolatile, Content: "x"}).IsCutPoint() {
		t.Error("KindVolatile 不应作为压缩切点")
	}
}

// TestVolatileChangeKeepsSystemPrefix 核心收益：工具/技能变化后 system 必须逐字节不变。
//
// 这是本次改动的全部意义所在——原来工具清单在 system 里，一次 ReloadTools 就让
// system + 其后全部历史的前缀失效。
func TestVolatileChangeKeepsSystemPrefix(t *testing.T) {
	a := New(&scriptLLM{}, testManager(t))
	a.PluginDir = "/tmp/plugins"
	before := a.SystemPrompt()

	// 模拟技能沉淀 / tool_search 加载工具后重建
	a.SkillsPrompt = "## 可用技能\n- [技能:new] 新增的"
	a.ReloadTools()

	after := a.SystemPrompt()
	if before != after {
		t.Fatalf("工具/技能变化后 system 前缀必须保持不变（volatile 已挪出）:\nbefore %.200q\nafter  %.200q", before, after)
	}
	// 而变化必须体现在 volatile 上
	if !strings.Contains(a.VolatilePrompt(), "新增的") {
		t.Error("VolatilePrompt 应反映最新的技能内容")
	}
}
