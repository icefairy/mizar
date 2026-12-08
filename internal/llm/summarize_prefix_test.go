package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mizar/internal/agent"
)

// P1（2026-12-08）：摘要请求原先是「固定短 system + 一整条序列化对话文本」，
// 与正常请求结构完全不同 → 前缀 0 命中。修法：用与正常请求相同的编码路径
// （system 原样 + 历史原序），末尾追加压缩指令。本测试锁定新结构。
func TestSummarizeMessagesReusesRequestPrefix(t *testing.T) {
	var captured []chatMsg
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []chatMsg `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("bad json: %v", err)
		}
		captured = req.Messages
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"SUMMARY"}}]}`)
	}))
	defer srv.Close()

	c := NewOpenAI(srv.URL+"/v1", "k", "m")
	systemContent := "你是主提示词 system，几十 KB 的那个"
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: systemContent},
		{Role: agent.RoleUser, Content: "历史问题一"},
		{Role: agent.RoleAssistant, Content: "历史回复一"},
		{Role: agent.RoleUser, Content: "历史问题二"},
		{Role: agent.RoleAssistant, Content: "历史回复二"},
	}
	if _, err := c.SummarizeMessages(msgs, 100); err != nil {
		t.Fatalf("SummarizeMessages: %v", err)
	}

	// 结构：system(原样) + 4 条历史 + 末尾 1 条压缩指令 = 6 条
	if len(captured) < 2 {
		t.Fatalf("请求消息数 = %d，太少", len(captured))
	}
	if captured[0].Role != "system" {
		t.Errorf("第 0 条 role = %s，应为 system", captured[0].Role)
	}
	firstContent, _ := captured[0].Content.(string)
	if firstContent != systemContent {
		t.Errorf("system 内容被改写: got %q want %q", firstContent, systemContent)
	}
	// 历史原序保留（逐条比对，这是能命中缓存的前提）
	wantHistory := []string{"历史问题一", "历史回复一", "历史问题二", "历史回复二"}
	if len(captured)-2 < len(wantHistory) {
		t.Fatalf("历史条数不足: got %d want %d", len(captured)-2, len(wantHistory))
	}
	for i, want := range wantHistory {
		got, _ := captured[i+1].Content.(string)
		if got != want {
			t.Errorf("历史第 %d 条 = %q，应为 %q（前缀不复用了）", i, got, want)
		}
	}
	// 最后一条是压缩指令，携带序列化正文（工具单行化 + 文件追踪）
	last := captured[len(captured)-1]
	if last.Role != "user" {
		t.Errorf("末条 role = %s，应为 user（压缩指令）", last.Role)
	}
	lastContent, _ := last.Content.(string)
	if !strings.Contains(lastContent, "conversation summarizer") || !strings.Contains(lastContent, "--- conversation ---") {
		t.Errorf("末条不是压缩指令+序列化正文: %q", lastContent)
	}
}

// 反向验证：若压缩请求退回旧结构（固定短 system + 单条大 user），上面的 system 原样
// 断言与历史逐条断言必然失败。这里再显式确认 system 不是旧的 summarizer 短句。
func TestSummarizeMessagesSystemIsNotSummarizerBoilerplate(t *testing.T) {
	var captured []chatMsg
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []chatMsg `json:"messages"`
		}
		json.Unmarshal(body, &req)
		captured = req.Messages
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"S"}}]}`)
	}))
	defer srv.Close()

	c := NewOpenAI(srv.URL+"/v1", "k", "m")
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: "MAIN-SYSTEM"},
		{Role: agent.RoleUser, Content: "q"},
	}
	c.SummarizeMessages(msgs, 50)
	first, _ := captured[0].Content.(string)
	if strings.Contains(first, "You are a conversation summarizer") {
		t.Errorf("system 仍是旧的 summarizer 样板句，缓存前缀未复用: %q", first)
	}
	if first != "MAIN-SYSTEM" {
		t.Errorf("system = %q，应为原样 MAIN-SYSTEM", first)
	}
}
