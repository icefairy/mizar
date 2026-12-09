package llm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"mizar/internal/agent"
)

// badArgsFromSession 是 2026-12-09 真实坏会话里那条 bash 调用的 args：
// 末尾缺一个 }，是非法 JSON。上游会据此报 400
// 「Assistant tool call function.arguments must be valid JSON」。
const badArgsFromSession = `{"command": "grep -n 'CONTAINERS=' x.sh; echo ===; docker ps | grep -iE 'dsv4f|glm|OhW8i'"`

// TestBadArgsNotEncoded 验证编码层自愈：非法 args 的工具调用（即便有配对结果）
// 不被声明为 tool_calls，从而不会把非法 function.arguments 发给上游触发 400。
// 同时验证其 tool_result 降级为普通 user 文本——历史信息一条不丢。
func TestBadArgsNotEncoded(t *testing.T) {
	if json.Valid([]byte(badArgsFromSession)) {
		t.Fatal("测试前提不成立：badArgsFromSession 竟是合法 JSON")
	}
	msgs := []agent.Message{
		{Role: agent.RoleAssistant, Kind: agent.KindToolCall, ToolName: "bash", ToolArgs: badArgsFromSession,
			Content: `{"action":"tool","args":"` + badArgsFromSession + `","tool":"bash"}`},
		{Role: agent.RoleUser, Kind: agent.KindToolResult, Content: `工具结果: {"tool_name":"bash","error":"bash: args {command} required"}`},
	}
	out := encodeMessages(msgs)
	// 没有任何 tool_calls（坏调用已降级）；也没有任何 function.arguments 含非法串。
	for _, m := range out {
		for _, tc := range m.ToolCalls {
			if strings.Contains(tc.Function.Arguments, "CONTAINERS=") {
				t.Fatalf("非法 args 被透传进 tool_calls.function.arguments: %q", tc.Function.Arguments)
			}
		}
	}
	// tool_result 的信息仍然保留（降级为普通文本，不能整条消失）。
	found := false
	for _, m := range out {
		if m.Role == agent.RoleUser && strings.Contains(fmt.Sprint(m.Content), "args {command} required") {
			found = true
		}
	}
	if !found {
		t.Fatalf("坏调用的 tool_result 信息丢失：%#v", out)
	}
}

// TestBadArgsDoesNotOrphanResult 验证两处共用判定的一致性：
// 同一条坏调用既不算「会收到回应」（pairedCallIDs），也不声明（encodeToolCallMsg），
// 不能出现「配对时算合法、编码时降级」错位导致的孤立 role:tool 或重复文本。
func TestBadArgsDoesNotOrphanResult(t *testing.T) {
	msgs := []agent.Message{
		{Role: agent.RoleAssistant, Kind: agent.KindToolCall, ToolName: "bash", ToolArgs: badArgsFromSession,
			Content: `{"action":"tool","args":"` + badArgsFromSession + `","tool":"bash"}`},
		{Role: agent.RoleUser, Kind: agent.KindToolResult, ToolCallID: "call_x", Content: `工具结果: bad`},
	}
	out := encodeMessages(msgs)
	for _, m := range out {
		if m.Role == "tool" {
			t.Fatalf("坏调用不应产生孤立 role:tool 消息: %#v", m)
		}
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == "bash" {
				t.Fatalf("坏调用不应被声明为 tool_call: %#v", tc)
			}
		}
	}
}

// TestUsableCall 验证 usableCall 判定本身：空名拒绝、非法 args 拒绝、
// 空 args（无参工具）必须放行、合法 args 放行。
func TestUsableCall(t *testing.T) {
	cases := []struct {
		name string
		call agent.ToolCallRef
		want bool
	}{
		{"空名", agent.ToolCallRef{Name: "  ", Args: `{}`}, false},
		{"非法args", agent.ToolCallRef{Name: "bash", Args: badArgsFromSession}, false},
		{"空args无参工具", agent.ToolCallRef{Name: "now", Args: ""}, true},
		{"裸字符串参数插件", agent.ToolCallRef{Name: "echo", Args: "abc"}, true},
		{"合法args", agent.ToolCallRef{Name: "bash", Args: `{"command":"ls"}`}, true},
		{"合法数组args", agent.ToolCallRef{Name: "batch", Args: `[1,2,3]`}, true},
		{"被截断的数组", agent.ToolCallRef{Name: "batch", Args: `[1,2,3`}, false},
		{"空白包裹的合法args", agent.ToolCallRef{Name: "bash", Args: `  {"command":"ls"}  `}, true},
	}
	for _, tt := range cases {
		if got := usableCall(tt.call); got != tt.want {
			t.Errorf("%s: usableCall=%v want %v", tt.name, got, tt.want)
		}
	}
}
