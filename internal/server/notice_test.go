package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestEmitNoticePushesUINotice 验证 EmitNotice 以 ui_notice 事件广播给 WS 客户端，
// 且 payload 携带 text / conversation_id（前端据此渲染底部 toast）。
func TestEmitNoticePushesUINotice(t *testing.T) {
	s := &Server{hub: newHub()}
	up := newWSUpgrader("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.hub.add(newWSClient(c))
		// 保持连接，直到测试结束由客户端关闭
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	u := "ws" + srv.URL[len("http"):]
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// 等客户端注册进 hub（add 在升级后异步执行）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.hub.mu.Lock()
		n := len(s.hub.clients)
		s.hub.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	s.EmitNotice("conv-x", "🧠 已沉淀 技能 project-mizar")

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["event"] != "ui_notice" {
		t.Fatalf("event=%v want ui_notice", m["event"])
	}
	if m["text"] != "🧠 已沉淀 技能 project-mizar" {
		t.Fatalf("text=%v", m["text"])
	}
	if m["conversation_id"] != "conv-x" {
		t.Fatalf("conversation_id=%v want conv-x", m["conversation_id"])
	}
}
