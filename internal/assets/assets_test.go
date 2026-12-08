package assets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 释放后：文件应存在，且重复释放不覆盖用户改动。
func TestReleaseNoOverwrite(t *testing.T) {
	ext := t.TempDir()
	sk := t.TempDir()
	r1 := Release(ext, sk)
	if len(r1.Written) == 0 {
		t.Fatal("首次释放应写入文件")
	}
	// db.ts 应存在
	if _, err := os.Stat(filepath.Join(ext, "db.ts")); err != nil {
		t.Fatalf("db.ts 未释放: %v", err)
	}
	// 子目录技能
	if _, err := os.Stat(filepath.Join(sk, "handoff", "SKILL.md")); err != nil {
		t.Fatalf("handoff/SKILL.md 未释放: %v", err)
	}
	// 改动一个文件，再次释放不应覆盖
	target := filepath.Join(ext, "db.ts")
	os.WriteFile(target, []byte("// USER EDIT"), 0o644)
	r2 := Release(ext, sk)
	if len(r2.Written) != 0 {
		t.Fatalf("重复释放不应写入（应全部跳过），实际写入 %v", r2.Written)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "// USER EDIT" {
		t.Fatal("用户改动被覆盖了")
	}
	// 删除一个文件，再次释放应补回
	os.Remove(filepath.Join(ext, "db.ts"))
	r3 := Release(ext, sk)
	if len(r3.Written) == 0 {
		t.Fatal("缺失文件应被补回")
	}
}

// skill_market.ts 必须随二进制内嵌，且只导出技能市场的 3 个工具。
// 命名不带厂商前缀（与 WorkBuddy 无关），专家市场非公开接口故不接入。
func TestEmbeddedSkillMarket(t *testing.T) {
	data, err := FS.ReadFile("extensions/skill_market.ts")
	if err != nil {
		t.Fatalf("skill_market.ts 未内嵌: %v", err)
	}
	src := string(data)
	for _, want := range []string{
		"tool_market_skill_search", "tool_market_skill_show", "tool_market_skill_install",
		"command_market", "api.skillhub.cn",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("skill_market.ts 缺少 %q", want)
		}
	}
	// 不应残留专家市场/厂商前缀代码
	for _, unwanted := range []string{"wb_expert", "wb_skill", "expert-marketplace", "expert_center"} {
		if strings.Contains(src, unwanted) {
			t.Fatalf("skill_market.ts 不应包含 %q", unwanted)
		}
	}
	if _, err := FS.ReadFile("extensions/wb_market.ts"); err == nil {
		t.Fatal("旧文件 wb_market.ts 应已删除")
	}
}

// 增量更新语义：用户没动过的文件应随内置版更新（否则修好的内置插件永远
// 送不到老机器），用户改动过的文件必须保留。
func TestReleaseUpdatesUntouchedKeepsUserEdits(t *testing.T) {
	ext := t.TempDir()
	sk := t.TempDir()
	if r := Release(ext, sk); len(r.Written) == 0 {
		t.Fatal("首次释放应写入文件")
	}
	// 模拟「内置版已升级」：把磁盘内容改回旧版并保持清单记录（=用户没动过）
	// 做法：先手动删清单里的记录无法模拟；这里直接把目标文件内容改成一个
	// 与清单不一致的值 —— 属于「用户改过」，应被保留。
	target := filepath.Join(ext, "db.ts")
	orig, _ := os.ReadFile(target)
	os.WriteFile(target, []byte("// USER EDIT"), 0o644)
	r2 := Release(ext, sk)
	if len(r2.Written) != 0 || len(r2.Updated) != 0 {
		t.Fatalf("用户改动的文件不应被覆盖: written=%v updated=%v", r2.Written, r2.Updated)
	}
	if got, _ := os.ReadFile(target); string(got) != "// USER EDIT" {
		t.Fatal("用户改动被覆盖了")
	}

	// 「用户没动过」场景：内容回到清单记录的值（= 上次释放的原样），
	// 清单里的哈希是 orig 的哈希，因此这里恢复 orig 后应被视为未改动，
	// 若内置版与之相同则跳过；强改清单模拟内置升级。
	os.WriteFile(target, orig, 0o644)
	mf := loadManifest(ext)
	mf["db.ts"] = sum([]byte("// OLD INTERNAL VERSION")) // 假装上次释放的是旧版
	saveManifest(ext, mf)
	os.WriteFile(target, []byte("// OLD INTERNAL VERSION"), 0o644)
	r3 := Release(ext, sk)
	found := false
	for _, u := range r3.Updated {
		if u == "extensions/db.ts" {
			found = true
		}
	}
	if !found {
		t.Fatalf("未改动过的文件应被更新为内置版，实际 updated=%v skipped=%v", r3.Updated, r3.Skipped)
	}
	if got, _ := os.ReadFile(target + ".bak"); string(got) != "// OLD INTERNAL VERSION" {
		t.Fatalf("更新前应备份旧内容，bak=%q", got)
	}
	if got, _ := os.ReadFile(target); string(got) != string(orig) {
		t.Fatal("更新后内容应为内置版")
	}
}

// 清单文件必须写在目标目录根下，且不自我递归。
func TestReleaseWritesManifest(t *testing.T) {
	ext := t.TempDir()
	sk := t.TempDir()
	Release(ext, sk)
	for _, d := range []string{ext, sk} {
		if _, err := os.Stat(filepath.Join(d, ".assets-manifest.json")); err != nil {
			t.Fatalf("清单未写入 %s: %v", d, err)
		}
	}
}
