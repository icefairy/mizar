package main

// 技能提示段「两条路径必须渲染同一段」的回归测试。
//
// 背景（2026-12-10 实测 bug）：index 模式的启动路径用 RenderRelevant("")（只列
// 常驻技能 + 当前项目技能，762 字符），而重载路径 renderSkillsPrompt 用 RenderIndex()
// （全部技能索引，14005 字符，18.4 倍），且不过 CurrentProject 过滤——把 15 个
// 「其它项目」的 project-* 技能也塞了进去。任一次技能沉淀 / /skills disable|enable /
// /config skill_inject_mode 都会走重载路径，于是提示段一秒膨胀 18 倍，
// 既吃掉上下文，又重演 2026-11-16 那个「模型读到别的项目技能就误认工作目录」的 bug。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mizar/internal/skills"
)

// writeSkill 在根目录下写一个技能：rel 为相对路径（如 "foo/SKILL.md"）。
func writeSkill(t *testing.T, root, rel, name, desc string, extra string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + name + "\ndescription: " + desc + "\n" + extra + "---\n\n正文\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// buildSkillManager 造一个包含「当前项目 + 其它项目 + 常驻」三类技能的 Manager。
func buildSkillManager(t *testing.T) *skills.Manager {
	t.Helper()
	root := t.TempDir()
	writeSkill(t, root, "anysearch/SKILL.md", "anysearch", "联网检索", "always: true\n")
	writeSkill(t, root, "database/SKILL.md", "database", "读写数据库", "")
	writeSkill(t, root, "project-mizar/SKILL.md", "project-mizar", "mizar 项目笔记", "")
	writeSkill(t, root, "project-hmem-go/SKILL.md", "project-hmem-go", "hmem-go 项目笔记（别的项目）", "")
	writeSkill(t, root, "project-feihe/SKILL.md", "project-feihe", "feihe 项目笔记（别的项目）", "")
	m := skills.NewManager(root)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("LoadAll 失败: %v", failed)
	}
	return m
}

// TestRenderSkillsPromptIndexMatchesStartup 锁定核心不变量：
// index 模式下 renderSkillsPrompt 必须与启动路径 RenderRelevant("", opt) 逐字节相同。
func TestRenderSkillsPromptIndexMatchesStartup(t *testing.T) {
	m := buildSkillManager(t)
	opt := skills.RelevanceOptions{CurrentProject: "mizar"}

	startup := m.RenderRelevant("", opt)          // main() 启动路径
	reload := renderSkillsPrompt(m, "index", opt) // 重载路径

	if startup != reload {
		t.Fatalf("启动路径与重载路径渲染不一致（会随重载放大提示段）\n启动 %d 字符:\n%s\n重载 %d 字符:\n%s",
			len(startup), startup, len(reload), reload)
	}
}

// TestRenderSkillsPromptIndexExcludesOtherProjects 重载路径不得泄漏其它项目技能。
func TestRenderSkillsPromptIndexExcludesOtherProjects(t *testing.T) {
	m := buildSkillManager(t)
	opt := skills.RelevanceOptions{CurrentProject: "mizar"}
	got := renderSkillsPrompt(m, "index", opt)

	if strings.Contains(got, "project-hmem-go") || strings.Contains(got, "project-feihe") {
		t.Fatalf("index 模式重载路径泄漏了其它项目技能:\n%s", got)
	}
	if !strings.Contains(got, "project-mizar") {
		t.Fatalf("index 模式应保留当前项目技能 project-mizar:\n%s", got)
	}
	if !strings.Contains(got, "anysearch") {
		t.Fatalf("index 模式应保留常驻技能 anysearch:\n%s", got)
	}
}

// TestRenderSkillsPromptIndexNotFullIndex 确认不再退化成「全量索引」。
// 非当前项目、非常驻的普通技能（database）在开局段里不该出现。
func TestRenderSkillsPromptIndexNotFullIndex(t *testing.T) {
	m := buildSkillManager(t)
	opt := skills.RelevanceOptions{CurrentProject: "mizar"}
	reload := renderSkillsPrompt(m, "index", opt)
	full := m.RenderIndex()

	if len(reload) >= len(full) {
		t.Fatalf("index 重载段(%d) 不应 ≥ 全量索引(%d)，说明又退回 RenderIndex 了", len(reload), len(full))
	}
	if strings.Contains(reload, "database") {
		t.Fatalf("非当前项目/非常驻的 database 不该出现在开局段:\n%s", reload)
	}
}

// TestRenderSkillsPromptFullUnchanged full 模式仍全量正文（不受本次修复影响）。
func TestRenderSkillsPromptFullUnchanged(t *testing.T) {
	m := buildSkillManager(t)
	opt := skills.RelevanceOptions{CurrentProject: "mizar"}
	if got, want := renderSkillsPrompt(m, "full", opt), m.RenderAll(); got != want {
		t.Fatalf("full 模式应等于 RenderAll()")
	}
}
