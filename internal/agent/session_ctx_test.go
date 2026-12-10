package agent

import (
	"context"
	"testing"
)

// TestSessionIDFromContext 基础读写。
func TestSessionIDFromContext(t *testing.T) {
	if got := SessionIDFromContext(nil); got != "" {
		t.Errorf("nil ctx 应返回空, got %q", got)
	}
	if got := SessionIDFromContext(context.Background()); got != "" {
		t.Errorf("无值 ctx 应返回空, got %q", got)
	}
	ctx := WithSessionID(context.Background(), "  sess-1  ")
	if got := SessionIDFromContext(ctx); got != "sess-1" {
		t.Errorf("应去掉空白, got %q", got)
	}
	// 空 id 不写值（避免发送空头）
	if got := SessionIDFromContext(WithSessionID(context.Background(), "   ")); got != "" {
		t.Errorf("空 id 不应写入, got %q", got)
	}
}

// TestSessionIDForOutbound 优先级：SessionIDFn → SessionUUID → ConvID。
func TestSessionIDForOutbound(t *testing.T) {
	a := &Agent{}
	if got := a.SessionIDForOutbound(); got != "" {
		t.Errorf("全空应返回空, got %q", got)
	}
	a.ConvID = "web-conv"
	if got := a.SessionIDForOutbound(); got != "web-conv" {
		t.Errorf("应回退 ConvID, got %q", got)
	}
	a.SessionUUID = "file-uuid"
	if got := a.SessionIDForOutbound(); got != "file-uuid" {
		t.Errorf("SessionUUID 优先于 ConvID, got %q", got)
	}
	cur := "forked-uuid"
	a.SessionIDFn = func() string { return cur }
	if got := a.SessionIDForOutbound(); got != "forked-uuid" {
		t.Errorf("SessionIDFn 最优先（/fork 后要跟着变）, got %q", got)
	}
	// /session 切换：函数返回值变，出站头跟着变
	cur = "switched-uuid"
	if got := a.SessionIDForOutbound(); got != "switched-uuid" {
		t.Errorf("动态取值应生效, got %q", got)
	}
}
