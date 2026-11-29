package agent

import (
	"strings"
	"testing"
	"time"
)

func newTestRegistry() *CommandRegistry {
	r := NewCommandRegistry()
	r.Register(Command{
		Name: "noop",
		Run:  func(args string) (string, error) { return "args=" + args, nil },
	})
	r.Register(Command{
		Name: "slow",
		Ack:  "收到指令，正在执行…",
		Run:  func(args string) (string, error) { return "done", nil },
	})
	return r
}

// 类路径的 "/" 开头消息不能当命令吞掉（回归："/data/xxx/xxx 看看…" 报未知命令）。
func TestDispatchPathLikePassThrough(t *testing.T) {
	r := newTestRegistry()
	cases := []string{
		"/data/xxx/xxx 这个项目看看有没有远端git更新",
		"/usr/bin/go 的版本是多少",
		"/tmp 目录下有什么",
		"/etc/hosts 改过吗",
	}
	for _, line := range cases {
		if handled, out, err := r.Dispatch(line); handled || out != "" || err != nil {
			t.Errorf("%q 应按普通消息处理，got handled=%v out=%q err=%v", line, handled, out, err)
		}
		if r.LooksLikeCommand(line) {
			t.Errorf("%q 不该被判为命令", line)
		}
	}
}

// 真正的命令照常执行；拼错的命令仍报「未知命令」。
func TestDispatchCommandAndTypo(t *testing.T) {
	r := newTestRegistry()
	if handled, out, err := r.Dispatch("/noop a b"); !handled || err != nil || out != "args=a b" {
		t.Errorf("命令应执行: handled=%v out=%q err=%v", handled, out, err)
	}
	handled, _, err := r.Dispatch("/noopx 参数")
	if !handled || err == nil || !strings.Contains(err.Error(), "未知命令") {
		t.Errorf("拼错的命令应报未知命令: handled=%v err=%v", handled, err)
	}
}

// Ack 只对设了 Ack 的命令返回提示。
func TestCommandAck(t *testing.T) {
	r := newTestRegistry()
	if got := r.Ack("/slow"); got == "" {
		t.Error("slow 命令应有即时提示")
	}
	if got := r.Ack("/noop"); got != "" {
		t.Errorf("未设置 Ack 的命令不该有提示，got %q", got)
	}
	if got := r.Ack("/data/xxx/xxx 看看"); got != "" {
		t.Errorf("路径消息不该触发提示，got %q", got)
	}
}

// 异步入口同样不能把路径消息当命令。
func TestDispatchAsyncPathLike(t *testing.T) {
	r := newTestRegistry()
	res := <-r.DispatchAsync("/data/xxx/xxx 看看", time.Second)
	if res.Handled || res.Err != nil || res.Out != "" {
		t.Errorf("异步入口也应放行路径消息: %+v", res)
	}
}
