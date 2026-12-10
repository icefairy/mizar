package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"mizar/internal/agent"
)

// TestOutboundSessionHeader 回归（2026-12-10）：agent 循环路径必须把会话 id
// 作为 x-session-id 发给网关，网关才能按会话做账号亲和（否则 codebuddy 十账号
// 轮转下前缀缓存按实例隔离，长会话命中率在 99% ↔ 45% 之间锯齿）。
func TestOutboundSessionHeader(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Session-Id")
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	c := NewOpenAI(srv.URL+"/v1", "", "test-model")
	msgs := []agent.Message{{Role: "user", Content: "hi"}}

	// ① ctx 带会话 id → 发头
	ctx := agent.WithSessionID(context.Background(), "9a50294a-6856-474f-ba57-2df80401f901")
	if _, err := c.ChatWithToolsStreamCtx(ctx, msgs, nil, nil); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got != "9a50294a-6856-474f-ba57-2df80401f901" {
		t.Fatalf("流式路径应带 x-session-id, got %q", got)
	}

	// ② 换一个会话 id → 头跟着换（证明是按 ctx 走的，不是进程级残留）
	got = ""
	ctx2 := agent.WithSessionID(context.Background(), "another-conv")
	if _, err := c.ChatWithToolsStreamCtx(ctx2, msgs, nil, nil); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got != "another-conv" {
		t.Fatalf("第二个会话应带自己的 id（多会话不串台）, got %q", got)
	}

	// ③ 无会话 id → 不发头（网关回退内容派生，行为与升级前一致）
	got = "sentinel"
	if _, err := c.ChatWithToolsStreamCtx(context.Background(), msgs, nil, nil); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got != "" {
		t.Fatalf("无会话 id 时不应发头, got %q", got)
	}
}

// TestOutboundSessionHeaderNonStream 非流式路径（ChatWithToolsCtx）同样带头。
func TestOutboundSessionHeaderNonStream(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Session-Id")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	c := NewOpenAI(srv.URL+"/v1", "", "test-model")
	ctx := agent.WithSessionID(context.Background(), "sess-xyz")
	if _, err := c.ChatWithToolsCtx(ctx, []agent.Message{{Role: "user", Content: "hi"}}, nil); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if got != "sess-xyz" {
		t.Fatalf("非流式路径应带 x-session-id, got %q", got)
	}
}
