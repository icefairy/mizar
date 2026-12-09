package llm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mizar/internal/agent"
)

// 端到端验证：SummarizeMessages 收到上游 400 时，错误文本必须完整保留响应 body，
// 否则 agent.parseContextLimit 无法解析出 "100000 maximum" 来自愈截断。
// 这是用户现场错误 "prompt is too long: 100001 tokens > 100000 maximum" 的回归。
func TestSummarizeMessages_PreservesUpstreamLimitInError(t *testing.T) {
	body := `{"code":11115,"msg":"prompt is too long: 100001 tokens > 100000 maximum","requestId":"01a25b6a-784d-7955-925d-c7da1f0ba934"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Mizar-Request") != "summarize" {
			t.Errorf("summarize 请求缺少 X-Mizar-Request 头")
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	o := NewOpenAI(srv.URL, "k", "deepseek-flash")
	_, err := o.SummarizeMessages([]agent.Message{{Role: agent.RoleUser, Content: "test"}}, 1000)
	if err == nil {
		t.Fatal("应返回错误")
	}
	s := err.Error()
	if !strings.Contains(s, "100000 maximum") {
		t.Fatalf("错误文本未保留上游真实上限，无法自愈解析: %s", s)
	}
	if !strings.Contains(s, "llm status 400") {
		t.Fatalf("错误文本缺少状态码: %s", s)
	}
}
