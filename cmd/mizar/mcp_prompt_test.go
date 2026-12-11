package main

import (
	"strings"
	"testing"

	"mizar/internal/engine"
)

// 没有 MCP server 时不得往系统提示里塞任何东西。
func TestMCPPromptGuideEmpty(t *testing.T) {
	if got := mcpPromptGuide(nil); got != "" {
		t.Fatalf("nil 配置应返回空串，得到 %q", got)
	}
	if got := mcpPromptGuide([]engine.MCPServerConf{}); got != "" {
		t.Fatalf("空配置应返回空串，得到 %q", got)
	}
}

// 有 MCP server 时必须点名 server、说明经 mcp_call 转发、并给出 mcp_tools 兜底。
func TestMCPPromptGuideListsServers(t *testing.T) {
	got := mcpPromptGuide([]engine.MCPServerConf{{Name: "ones"}, {Name: "redis"}})
	for _, want := range []string{"ones, redis", "mcp_call", "mcp_tools"} {
		if !strings.Contains(got, want) {
			t.Errorf("提示缺少 %q:\n%s", want, got)
		}
	}
	// 非记忆类 server 不应出现记忆后端优先级段。
	if strings.Contains(got, "记忆后端优先级") {
		t.Errorf("非记忆类 MCP 不该出现记忆后端段:\n%s", got)
	}
}

// 记忆类 MCP（hmem）必须提醒「本地记忆工具查空 ≠ 没记忆」，且禁止改插件。
func TestMCPPromptGuideMemoryPriority(t *testing.T) {
	got := mcpPromptGuide([]engine.MCPServerConf{{Name: "hmem"}})
	for _, want := range []string{
		"记忆后端优先级",
		"memory_search",
		"mem_search",
		"不要据此断定没有记忆",
		"不要为了查记忆去改插件文件",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("记忆段缺少 %q:\n%s", want, got)
		}
	}
}

// server 名大小写/变体都应识别为记忆类（HMEM、Memory）。
func TestHasMemoryMCP(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"hmem", true},
		{"HMEM", true},
		{"memory", true},
		{"Memory-Server", true},
		{"ones", false},
		{"redis", false},
	}
	for _, c := range cases {
		if got := hasMemoryMCP([]engine.MCPServerConf{{Name: c.name}}); got != c.want {
			t.Errorf("hasMemoryMCP(%q)=%v, want %v", c.name, got, c.want)
		}
	}
}
