package server

import (
	"strings"
	"testing"

	"mizar/internal/agent"
)

// 跨轮历史必须包含工具交换：否则前缀缓存在「上轮工具段」处断裂，每轮只有 system 命中。
func TestConversationInitialRestoresToolExchanges(t *testing.T) {
	c := &conversation{Messages: []convMessage{
		{Role: "user", Content: "看下最新提交"},
		{Role: "assistant", Kind: "tool", Tool: "bash", Args: `{"command":"git log -1"}`,
			Reason: "我查一下提交记录", Result: "abc123 初始化"},
		{Role: "assistant", Content: "最新提交是 abc123"},
	}}

	got := conversationInitial(c)
	if len(got) != 4 {
		t.Fatalf("want 4 msgs (user, tool_call, tool_result, assistant), got %d: %+v", len(got), got)
	}
	if got[0].Role != agent.RoleUser || got[0].Content != "看下最新提交" {
		t.Errorf("msg0 = %+v", got[0])
	}
	if got[1].Kind != agent.KindToolCall || got[1].ToolName != "bash" {
		t.Errorf("msg1 应为工具调用，got %+v", got[1])
	}
	if got[2].Kind != agent.KindToolResult {
		t.Errorf("msg2 应为工具结果，got %+v", got[2])
	}
	if len(got[1].ToolCalls) != 1 {
		t.Fatalf("工具调用应带 1 个 ToolCalls，got %d", len(got[1].ToolCalls))
	}
	// 配对约束：结果必须回应的就是声明的 call id，否则上游 400
	if got[1].ToolCalls[0].ID != got[2].ToolCallID {
		t.Errorf("call id 不配对: call=%q result=%q", got[1].ToolCalls[0].ID, got[2].ToolCallID)
	}
	if !strings.Contains(got[2].Content, "abc123 初始化") {
		t.Errorf("工具结果正文丢失: %q", got[2].Content)
	}
	// 调用动机随 call 消息一起回灌
	if !strings.Contains(got[1].Content, "我查一下提交记录") {
		t.Errorf("reason 未写入 tool_call 消息: %q", got[1].Content)
	}
	if got[3].Role != agent.RoleAssistant || got[3].Content != "最新提交是 abc123" {
		t.Errorf("msg3 = %+v", got[3])
	}
}

// 失败的工具也照样回灌（Err 还原成 error），模型才能看到"试过但失败"。
func TestConversationInitialKeepsToolErrors(t *testing.T) {
	c := &conversation{Messages: []convMessage{
		{Role: "user", Content: "跑个命令"},
		{Role: "assistant", Kind: "tool", Tool: "bash", Args: `{"command":"false"}`,
			Err: "exit status 1"},
	}}
	got := conversationInitial(c)
	if len(got) != 3 {
		t.Fatalf("want 3 msgs, got %d", len(got))
	}
	if !strings.Contains(got[2].Content, "exit status 1") {
		t.Errorf("错误信息丢失: %q", got[2].Content)
	}
}

// 纯正文会话的行为保持不变（无工具过程时不多出任何消息）。
func TestConversationInitialPlainText(t *testing.T) {
	c := &conversation{Messages: []convMessage{
		{Role: "user", Content: "你好"},
		{Role: "assistant", Content: "你好，有什么可以帮你"},
	}}
	got := conversationInitial(c)
	if len(got) != 2 {
		t.Fatalf("want 2 msgs, got %d: %+v", len(got), got)
	}
	if got[0].Kind != "" || got[1].Kind != "" {
		t.Errorf("正文消息不应带 Kind: %+v", got)
	}
	if conversationInitial(nil) != nil {
		t.Errorf("nil conversation 应返回 nil")
	}
}

// 忠实重建：落盘的 CallID/Reply 必须原样复用，重建结果要与当初发给上游的字节完全一致，
// 否则 tool_calls[].id / assistant content 一变，前缀缓存从工具段起整段失效。
func TestConversationInitialReusesStoredCallIDAndReply(t *testing.T) {
	const reply = "我查一下提交记录\n```json\n{\"action\":\"tool\",\"tool\":\"bash\",\"args\":{\"command\":\"git log -1\"}}\n```"
	c := &conversation{Messages: []convMessage{
		{Role: "user", Content: "看下提交"},
		{Role: "assistant", Kind: "tool", Tool: "bash", Args: `{"command":"git log -1"}`,
			CallID: "call_42", Reply: reply, Reason: "我查一下提交记录", Result: "abc123"},
	}}

	got := conversationInitial(c)
	if len(got) != 3 {
		t.Fatalf("want 3 msgs, got %d", len(got))
	}
	if got[1].ToolCalls[0].ID != "call_42" || got[2].ToolCallID != "call_42" {
		t.Errorf("未复用落盘 call id: call=%q result=%q",
			got[1].ToolCalls[0].ID, got[2].ToolCallID)
	}
	if got[1].Content != reply {
		t.Errorf("assistant content 应与当初发出的一致\n got: %q\nwant: %q", got[1].Content, reply)
	}

	// 确定性：同一份历史多次恢复必须逐字节相同（前缀缓存的前提）
	again := conversationInitial(c)
	if again[1].Content != got[1].Content || again[1].ToolCalls[0].ID != got[1].ToolCalls[0].ID {
		t.Errorf("重建结果不确定：%+v vs %+v", got[1], again[1])
	}
}

// 旧会话没有 CallID（字段为空）时退回现生成，但配对仍然一致、不 panic。
func TestConversationInitialGeneratesCallIDForLegacy(t *testing.T) {
	c := &conversation{Messages: []convMessage{
		{Role: "user", Content: "看下提交"},
		{Role: "assistant", Kind: "tool", Tool: "bash", Args: `{}`, Result: "ok"},
	}}
	got := conversationInitial(c)
	if got[1].ToolCalls[0].ID == "" {
		t.Fatal("缺 CallID 时应生成一个")
	}
	if got[1].ToolCalls[0].ID != got[2].ToolCallID {
		t.Errorf("生成后仍须配对: %q vs %q", got[1].ToolCalls[0].ID, got[2].ToolCallID)
	}
}
