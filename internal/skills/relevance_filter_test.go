// 相关性过滤回归测试（2026-12-10）。
//
// 两个实测 bug 的锁定用例：
//  1. 单 token 技能名在**任何**任务上白拿 +3 分 —— 阈值表达式
//     `overlapCount(...) >= len(nameTokens)*2/3` 在 len==1 时整数除法得 0，
//     条件退化成 `0 >= 0` 恒真。于是 database/Game/joplin/memory/handoff/unslop
//     这类技能把 top-N 名额全部吃掉，真正相关的落到「另有 N 个未列出」。
//  2. 当前项目名没做 slug 化 —— 项目技能名由目录名 slug 而来
//     （/data/codes/My_Project → project-my-project），而 CurrentProject 是
//     filepath.Base(wd) 原名（"My_Project"），直接 EqualFold 永远不等，
//     本项目记忆被当成「别的项目」丢掉。
package skills

import (
	"strings"
	"testing"
)

// TestSingleTokenSkillNameNoFreeScore 单 token 技能名不得因整数除法截断而白拿分。
func TestSingleTokenSkillNameNoFreeScore(t *testing.T) {
	s := &Skill{Name: "database", Description: "读写数据库（PostgreSQL / MySQL / SQLite）"}
	task := "根据最新的提交看看，现在技能是否有根据当前项目过滤"
	strong, desc := s.scoreParts(task, tokenize(task))
	if strong != 0 {
		t.Errorf("无关任务上单 token 技能名不该有强信号，strong=%d desc=%d", strong, desc)
	}

	// 全流程：这些「单词名」技能不得挤进注入列表。
	m := loadTestManager(t)
	mkSkill(t, m.dir, "database", map[string]string{"description": "读写数据库"})
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("加载失败: %v", failed)
	}
	picked, _ := m.Relevant(task, RelevanceOptions{CurrentProject: "mizar"})
	for _, p := range picked {
		if p.Name == "database" {
			t.Errorf("无关任务不该注入 database，got %v", namesOf(picked))
		}
	}
}

// TestMultiTokenNameStillRecalls 修 bug 不能把多 token 名的召回一起干掉：
// project-mizar 的 token（project / mizar 等）多数命中时仍应得 +3。
func TestMultiTokenNameStillRecalls(t *testing.T) {
	s := &Skill{Name: "hmem-go-release-pack"}
	if n := s.Score("hmem go release pack 怎么做", tokenize("hmem go release pack 怎么做")); n < 3 {
		t.Errorf("多 token 名字大部分命中应 ≥3，got %d", n)
	}
}

// TestWeakDescOnlyNotInjected 只有一个泛词的弱信号（1 分）不足以入选。
func TestWeakDescOnlyNotInjected(t *testing.T) {
	m := loadTestManager(t)
	// 描述里全是「项目/代码」这类泛词：任何中文任务都能蹭到 1 分。
	// 描述与任务只共享「项目/的」这类泛字，归一化后得 1 分（实测 joplin 就是这么
	// 被带进来的：desc=1）。门槛是 strong==0 && desc<2 → 排除。
	mkSkill(t, m.dir, "vague-notes", map[string]string{"description": "记录一些项目代码相关的东西"})
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("加载失败: %v", failed)
	}
	picked, _ := m.Relevant("根据最新的提交看看，现在技能是否有根据当前项目过滤", RelevanceOptions{CurrentProject: "mizar"})
	for _, p := range picked {
		if p.Name == "vague-notes" {
			t.Errorf("只靠描述泛词得 1 分的技能不该注入，got %v", namesOf(picked))
		}
	}
}

// TestProjectSkillMatchesSluggedDirName 当前项目名是原始目录名（下划线/大写）时，
// 仍要认出自己项目的技能。
func TestProjectSkillMatchesSluggedDirName(t *testing.T) {
	dir := t.TempDir()
	mkSkill(t, dir, "project-my-project", map[string]string{
		"description": "My_Project 项目笔记", "triggers": "[my-project]",
	})
	mkSkill(t, dir, "project-other", map[string]string{"description": "别的项目"})
	m := NewManager(dir)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("加载失败: %v", failed)
	}

	has := func(picked []Skill, name string) bool {
		for _, s := range picked {
			if s.Name == name {
				return true
			}
		}
		return false
	}

	// 空任务：CurrentProject 是原始目录名 "My_Project"，必须命中 slug 形式的技能名。
	picked, _ := m.Relevant("", RelevanceOptions{CurrentProject: "My_Project"})
	if !has(picked, "project-my-project") {
		t.Errorf("CurrentProject=My_Project 应命中 project-my-project，got %v", namesOf(picked))
	}
	if has(picked, "project-other") {
		t.Errorf("不该注入别的项目技能，got %v", namesOf(picked))
	}

	// 大小写变体同样要命中。
	if !projectSkillAllowed(Skill{Name: "project-my-project"}, "my_project", "") {
		t.Error("CurrentProject=my_project 应命中 project-my-project")
	}

	// 任务文本里写原始目录名（含下划线/大写）也应召回自己的项目技能。
	picked, _ = m.Relevant("帮我改下 My_Project 的配置", RelevanceOptions{CurrentProject: "whatever"})
	if !has(picked, "project-my-project") {
		t.Errorf("任务提到 My_Project 应召回 project-my-project，got %v", namesOf(picked))
	}
}

// TestSlugOf 与 agent.sanitizeSkillSlug 规则一致（小写、非字母数字→单连字符）。
func TestSlugOf(t *testing.T) {
	cases := map[string]string{
		"mizar":        "mizar",
		"My_Project":   "my-project",
		"HMEM-Go":      "hmem-go",
		"a  b":         "a-b",
		"project_v2.1": "project-v2-1",
		"---":          "---", // 全非法字符时回退原串（不做 slug 化到空）
	}
	for in, want := range cases {
		if got := slugOf(in); got != want {
			t.Errorf("slugOf(%q) = %q, want %q", in, got, want)
		}
	}
	// 中文目录名：slug 后为空 → 回退小写原名，保证仍可比较。
	if got := slugOf("项目"); !strings.Contains(got, "项目") {
		t.Errorf("纯中文目录名应回退原名，got %q", got)
	}
}

// TestCurrentProjectSkillAlwaysInjected 当前项目的项目技能是本仓库的背景知识，
// 即使任务文本没提到项目名（"帮我写首诗"）也应注入；其它项目的则不行。
func TestCurrentProjectSkillAlwaysInjected(t *testing.T) {
	m := loadTestManager(t)
	picked, _ := m.Relevant("今天天气不错，帮我写一首关于春天的诗", RelevanceOptions{CurrentProject: "mizar"})
	got := map[string]bool{}
	for _, s := range picked {
		got[s.Name] = true
	}
	if !got["project-mizar"] {
		t.Errorf("当前项目技能应始终在视野里，got %v", namesOf(picked))
	}
	if got["project-feihe"] {
		t.Errorf("别的项目技能不该注入，got %v", namesOf(picked))
	}
	// 换到别的项目目录：注入的应换成那一个。
	picked, _ = m.Relevant("今天天气不错，帮我写一首关于春天的诗", RelevanceOptions{CurrentProject: "feihe"})
	got = map[string]bool{}
	for _, s := range picked {
		got[s.Name] = true
	}
	if !got["project-feihe"] || got["project-mizar"] {
		t.Errorf("CurrentProject=feihe 应只带 feihe，got %v", namesOf(picked))
	}
}
