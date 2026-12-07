package agent

import "testing"

// TestTuneForWindowEnlargesKeepOnLargeWindow 是本轮 P0 的核心回归测试：
// 用户配 1M 窗口时，keep 必须从默认 2 万放大到 15% 窗口（150k），
// 否则压缩后前缀砍回 2 万，cache 段长不起来、命中率卡在 96% 档。
func TestTuneForWindowEnlargesKeepOnLargeWindow(t *testing.T) {
	c := DefaultCompactor(func([]Message) (string, error) { return "s", nil })
	if c.KeepRecentTokens != 20000 {
		t.Fatalf("默认 keep 应为 20000，实为 %d", c.KeepRecentTokens)
	}
	c.TuneForWindow(1_000_000)
	if c.ContextWindow != 1_000_000 {
		t.Errorf("ContextWindow = %d, want 1000000", c.ContextWindow)
	}
	if want := 150_000; c.KeepRecentTokens != want {
		t.Errorf("1M 窗口 keep = %d, want %d（15%% 窗口，养长缓存前缀）", c.KeepRecentTokens, want)
	}
	// 放大后仍满足上限约束：keep <= window/3
	if c.KeepRecentTokens > c.ContextWindow/3 {
		t.Errorf("keep %d 超过窗口 1/3 (%d)", c.KeepRecentTokens, c.ContextWindow/3)
	}
}

// TestTuneForWindowKeepsDefaultOn128K: 128k 默认窗口下 15%=19200 < 默认 20000，
// 不应触发放大也不应缩小——老用户的默认行为零回归。
func TestTuneForWindowKeepsDefaultOn128K(t *testing.T) {
	c := DefaultCompactor(func([]Message) (string, error) { return "s", nil })
	c.TuneForWindow(128000)
	if c.KeepRecentTokens != 20000 {
		t.Errorf("128k 窗口 keep 应保持 20000，实为 %d", c.KeepRecentTokens)
	}
	if c.ReserveTokens != 16384 {
		t.Errorf("128k 窗口 reserve 应保持 16384，实为 %d", c.ReserveTokens)
	}
}

// TestTuneForWindowShrinksOnSmallWindow: 小窗口仍要缩小，保证压缩后确实降到
// 阈值以下（这是原有逻辑，不能被放大改动破坏）。
func TestTuneForWindowShrinksOnSmallWindow(t *testing.T) {
	c := DefaultCompactor(func([]Message) (string, error) { return "s", nil })
	c.TuneForWindow(6000) // keep 20000 > 6000/3=2000 → 缩到 2000
	if c.KeepRecentTokens != 2000 {
		t.Errorf("6k 窗口 keep = %d, want 2000（窗口 1/3）", c.KeepRecentTokens)
	}
	if c.ReserveTokens != 1200 { // 16384 > 6000/5=1200 → 缩到 1200
		t.Errorf("6k 窗口 reserve = %d, want 1200（窗口 1/5）", c.ReserveTokens)
	}
	// 极小窗口 keep 有 500 下限兜底，避免压缩后仍超阈值反复触发
	c.TuneForWindow(1000)
	if c.KeepRecentTokens != 500 {
		t.Errorf("1k 窗口 keep = %d, want 500（下限兜底）", c.KeepRecentTokens)
	}
}

// TestTuneForWindowIdempotent: 同一窗口反复调用结果不变（配置重载场景，
// 不能每次重载都把 keep 又放大一截）。
func TestTuneForWindowIdempotent(t *testing.T) {
	c := DefaultCompactor(func([]Message) (string, error) { return "s", nil })
	c.TuneForWindow(1_000_000)
	first := c.KeepRecentTokens
	for i := 0; i < 5; i++ {
		c.TuneForWindow(1_000_000)
	}
	if c.KeepRecentTokens != first {
		t.Errorf("重复调用后 keep 从 %d 变成 %d，非幂等", first, c.KeepRecentTokens)
	}
}

// TestTuneForWindowInvalid: 非法窗口（<=0）不改动任何配置。
func TestTuneForWindowInvalid(t *testing.T) {
	c := DefaultCompactor(func([]Message) (string, error) { return "s", nil })
	before := *c
	c.TuneForWindow(0)
	c.TuneForWindow(-1)
	if c.KeepRecentTokens != before.KeepRecentTokens || c.ContextWindow != before.ContextWindow || c.ReserveTokens != before.ReserveTokens {
		t.Errorf("非法窗口改动了配置: %+v → %+v", before, *c)
	}
}

// TestTuneForWindowNil: nil 接收者不 panic（防御性，与 ShouldCompact 一致）。
func TestTuneForWindowNil(t *testing.T) {
	var c *Compactor
	c.TuneForWindow(1_000_000) // 不 panic 即可
}
