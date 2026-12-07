package main

import (
	"reflect"
	"testing"

	"mizar/internal/agent"
)

// TestRecentUserMessagesFiltersInternal 历史浏览只应循环「普通用户消息」：
// AI 回复（assistant）、工具结果/工具调用（role=user 但 kind 非空）均不应出现；
// 且顺序为最新在前（↑ 第一次按回最新一条）。
func TestRecentUserMessagesFiltersOnly(t *testing.T) {
	m := &tuiModel{
		agent: &agent.Agent{
			Initial: []agent.Message{
				{Role: agent.RoleUser, Content: "最早的问题"},                                          // 普通用户消息 → 应保留
				{Role: agent.RoleAssistant, Content: "AI 回复一"},                                    // AI 回复 → 排除
				{Role: agent.RoleUser, Kind: agent.KindToolResult, Content: "工具结果: {...}"},        // 工具结果 → 排除
				{Role: agent.RoleAssistant, Kind: agent.KindToolCall, Content: `{"tool":"bash"}`}, // 工具调用 → 排除
				{Role: agent.RoleUser, Content: "第二次提问"},                                          // 普通用户消息 → 保留
				{Role: agent.RoleAssistant, Content: "AI 回复二"},                                    // AI 回复 → 排除
				{Role: agent.RoleUser, Content: "刚刚的问题"},                                          // 最新普通用户消息 → 最前
			},
		},
	}
	got := m.recentUserMessages()
	want := []string{"刚刚的问题", "第二次提问", "最早的问题"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recentUserMessages = %#v, want %#v", got, want)
	}
}

// TestRecentUserMessagesEmpty 无用户消息时返回空（↑ 键不 panic）。
func TestRecentUserMessagesEmpty(t *testing.T) {
	m := &tuiModel{agent: &agent.Agent{Initial: []agent.Message{
		{Role: agent.RoleAssistant, Content: "只有 AI"},
		{Role: agent.RoleUser, Kind: agent.KindToolResult, Content: "工具结果"},
	}}}
	if got := m.recentUserMessages(); len(got) != 0 {
		t.Fatalf("want empty, got %#v", got)
	}
}

// 斜杠命令（以及 ! 本地命令）提交后应进入输入历史，可按 ↑ 调回重发。
// 这是「不进 m.agent.Initial」的那部分输入，靠 inputHistory 补上。
func TestInputHistoryIncludesSlashCommands(t *testing.T) {
	m := &tuiModel{agent: &agent.Agent{}}
	m.recordInput("/market cocos")
	m.recordInput("帮我看看这个仓库")
	m.recordInput("!ls -la")
	m.recordInput("/market cocos") // 相邻重复不重复记
	m.recordInput("/market ppt")

	got := m.recentUserMessages()
	want := []string{"/market ppt", "/market cocos", "!ls -la", "帮我看看这个仓库", "/market cocos"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recentUserMessages = %#v, want %#v", got, want)
	}
	// 第一次按 ↑ 拿到的就是最近一条命令
	if got[0] != "/market ppt" {
		t.Fatalf("↑ 首条应为最近命令，实际 %q", got[0])
	}
}

// 相邻重复不记录；历史长度有上限。
func TestRecordInputDedupAndCap(t *testing.T) {
	m := &tuiModel{agent: &agent.Agent{}}
	m.recordInput("a")
	m.recordInput("a")
	if len(m.inputHistory) != 1 {
		t.Fatalf("相邻重复应合并，实际 %v", m.inputHistory)
	}
	for i := 0; i < 700; i++ {
		m.recordInput("/cmd" + string(rune('a'+i%26)) + string(rune('0'+i%10)) + string(rune('A'+i%26)))
	}
	if len(m.inputHistory) > 500 {
		t.Fatalf("历史应截断到 500，实际 %d", len(m.inputHistory))
	}
}
