package agent

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"mizar/internal/engine"
	"mizar/internal/plugins"
)

// auxCounter 线程安全的辅助模型计数器（复盘在 goroutine 里跑）。
type auxCounter struct {
	mu    sync.Mutex
	calls int
}

func (c *auxCounter) Chat(msgs []Message) (string, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return `{"action":"none"}`, nil
}

func (c *auxCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// TestBgReviewOnlyAtTurnEnd 回归（2026-12-10）：后台复盘只应在「整轮结束」时触发一次。
//
// 此前的 bug：判定挂在循环内的「工具步尾部」，一次提问要跑几十个工具步，
// 于是轮次计数器被当步数用 —— 任务刚开始几步就弹「🧠 已沉淀 技能 xxx」。
// 本测试用 5 个工具步 + 1 个 reply 的脚本，断言复盘只被发起 1 次（不是 5 次）。
func TestBgReviewOnlyAtTurnEnd(t *testing.T) {
	dir, _ := os.MkdirTemp("", "mizar-bgrev-*")
	os.WriteFile(filepath.Join(dir, "echo.ts"), []byte(
		`export function tool_echo(args: string): string { return "OK:" + args; }`), 0o644)
	pm := plugins.NewManager(dir, &engine.HostFuncs{Log: func(string) {}})
	if _, failed := pm.LoadAll(); len(failed) > 0 {
		t.Fatalf("插件加载失败: %v", failed)
	}
	// 5 步工具（参数各不相同，避开 RepeatGuard 的重复调用提醒）+ 1 步 reply
	llm := &mockLLM{replies: []string{
		`{"action":"tool","tool":"echo","args":"a"}`,
		`{"action":"tool","tool":"echo","args":"b"}`,
		`{"action":"tool","tool":"echo","args":"c"}`,
		`{"action":"tool","tool":"echo","args":"d"}`,
		`{"action":"tool","tool":"echo","args":"e"}`,
		`{"action":"reply","text":"完成了"}`,
	}}
	a := New(llm, pm)
	aux := &auxCounter{}
	a.BgReview = NewBackgroundReview(BackgroundReviewConfig{
		MinTurnsBetweenReviews: 1, // 轮次阈值拉到最低：任何「按步触发」都会立刻暴露
		AuxLLM:                 aux,
	})
	a.ReviewSignals = newReviewSignalsTracker(1)

	if got, err := a.Run("跑五个工具再回答"); err != nil || got != "完成了" {
		t.Fatalf("run: got=%q err=%v", got, err)
	}
	waitFor(t, 3*time.Second, func() bool { return aux.count() > 0 })
	// 等一小会，确认不会再多发（若按工具步触发，这里会是 6 次）
	time.Sleep(300 * time.Millisecond)
	if n := aux.count(); n != 1 {
		t.Fatalf("复盘应只在整轮结束时发起 1 次，实际 %d 次", n)
	}
}

// TestBgReviewNotFiredOnError 出错的轮次不触发复盘（没有可复盘的成果）。
func TestBgReviewNotFiredOnError(t *testing.T) {
	dir, _ := os.MkdirTemp("", "mizar-bgrev-err-*")
	os.WriteFile(filepath.Join(dir, "echo.ts"), []byte(
		`export function tool_echo(args: string): string { return "OK"; }`), 0o644)
	pm := plugins.NewManager(dir, &engine.HostFuncs{Log: func(string) {}})
	if _, failed := pm.LoadAll(); len(failed) > 0 {
		t.Fatalf("插件加载失败: %v", failed)
	}
	llm := &mockLLM{replies: []string{`不是合法控制 JSON`}}
	a := New(llm, pm)
	a.MaxSteps = 2
	aux := &auxCounter{}
	a.BgReview = NewBackgroundReview(BackgroundReviewConfig{
		MinTurnsBetweenReviews: 1,
		AuxLLM:                 aux,
	})
	a.ReviewSignals = newReviewSignalsTracker(1)

	if _, err := a.Run("x"); err == nil {
		t.Fatal("预期失败")
	}
	time.Sleep(200 * time.Millisecond)
	if n := aux.count(); n != 0 {
		t.Fatalf("失败轮次不应触发复盘，实际 %d 次", n)
	}
}
