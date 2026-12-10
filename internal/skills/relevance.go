// 技能相关性检索（2026-11-15）。
//
// 问题：RenderIndex 把**全部**技能（名+描述+路径）塞进系统提示。技能少时无所谓，
// 但项目技能会随项目数量线性增长——十个项目就是十条索引，把本该给代码的上下文
// 占掉了，而且真正相关的那个被淹在无关条目里。
//
// 解法（对齐 hermes 的 project > local 优先级 + 按相关性注入思路）：
//   - `always: true` 的技能常驻（少数必须总在视野里的）
//   - 其余按**当前任务文本**打分：任务里出现技能名/触发词/分类即加分
//   - 只注入 top-N（默认 8）+ 一句「还有 N 个技能未列出，可用 skill_search 检索」
//   - 模型需要其它技能时用 `skill_search` 工具按关键词找回（按需加载，不占常驻上下文）
//
// 这样即使有一百个项目技能，系统提示里也永远只有当前最相关的那几条。
package skills

import (
	"fmt"
	"sort"
	"strings"
)

// RelevanceOptions 注入策略参数。
type RelevanceOptions struct {
	// MaxSkills 最多注入多少条（<=0 用默认 8）。
	MaxSkills int
	// ExcludeAlways 显式排除 always:true 的技能（默认包含）。
	// 用「反向开关」而不是 IncludeAlways：bool 零值是 false，若用正向开关，
	// 调用方不传就变成「排除常驻技能」——与直觉相反。
	ExcludeAlways bool
	// CurrentProject 当前项目目录名（WorkDir 的 basename，如 "mizar"）。
	// 项目技能（名字带 project- 前缀，见 background_review.ProjectSkillPrefix）
	// 若与当前项目不符且任务文本没提到该项目名，则只按**强信号**（名字/触发词/
	// 分类）召回——描述里的泛词（"项目/代码/Go"）对任何中文任务都能刷分，
	// 曾把别的项目的项目技能带进新会话，模型读到技能正文就误认工作目录
	// （2026-11-16 实测 bug）。
	CurrentProject string
}

// projectSkillPrefix 项目技能名前缀（与 agent.ProjectSkillPrefix 保持一致）。
const projectSkillPrefix = "project-"

// isProjectSkill 报告某技能是否是项目技能。
func isProjectSkill(s Skill) bool {
	return strings.HasPrefix(s.Name, projectSkillPrefix)
}

// projectKeyword 取项目技能对应的项目关键词（project-hmem-go → hmem-go）。
func projectKeyword(s Skill) string {
	return strings.TrimPrefix(s.Name, projectSkillPrefix)
}

// projectSkillAllowed 项目技能是否允许注入：当前项目匹配，或任务文本提到了它。
//
// 注意：比较**两边都 slug 化**（小写、非字母数字转 '-'）。
// 项目技能名由目录名 slug 化而来（agent.sanitizeSkillSlug：/data/codes/My_Project
// → project-my-project），而 CurrentProject 直接是 filepath.Base(wd) 原名
// （"My_Project"、"HMEM-Go"）。此前用 EqualFold 直接比，含下划线/大写的目录
// 永远匹配不上自己项目的技能 → 本项目记忆被当成「别的项目」丢掉。
func projectSkillAllowed(s Skill, currentProject, taskLower string) bool {
	if projectSkillMatchesCurrent(s, currentProject) {
		return true
	}
	kw := projectKeyword(s)
	if kw == "" {
		return true // 名字只有前缀没法判定，保守放行
	}
	if taskLower == "" {
		return false
	}
	if strings.Contains(taskLower, strings.ToLower(kw)) {
		return true
	}
	// 任务里写的是原始目录名（"帮我改下 My_Project"）而技能名是 slug 形式
	// （project-my-project）：把任务文本也 slug 化后比一次。
	return strings.Contains(slugOf(taskLower), strings.ToLower(kw))
}

// projectSkillMatchesCurrent 报告某项目技能是否就是**当前项目**的技能
// （名字只有前缀、无从判定时返回 false——那属于「不确定」，不算「确定是我」）。
func projectSkillMatchesCurrent(s Skill, currentProject string) bool {
	kw := projectKeyword(s)
	if kw == "" || currentProject == "" {
		return false
	}
	return strings.EqualFold(kw, slugOf(currentProject))
}

// slugOf 把目录名转成技能名片段（小写，非字母数字转连字符），
// 与 agent.sanitizeSkillSlug 保持同一规则——那边生成 project-<slug>，
// 这边用它把 CurrentProject 归一化后比较。skills 包不能反向 import agent，
// 故在此保留一份同规则实现（改动时两边要同步）。
func slugOf(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return strings.ToLower(strings.TrimSpace(s))
	}
	return out
}

const defaultMaxInjectedSkills = 8

// Score 计算技能与任务文本的相关度。0 = 不相关。
//
// 打分规则（简单可解释，不引第三方检索库）：
//   - 技能名出现在任务里：+6（最强信号）
//   - 触发词出现在任务里：+4 each
//   - 分类名出现在任务里：+3
//   - 描述里的词与任务词重叠：+1 each（最多 +3）
func (s *Skill) Score(taskLower string, taskTokens map[string]bool) int {
	strong, desc := s.scoreParts(taskLower, taskTokens)
	return strong + desc
}

// scoreParts 把得分拆成「强信号」（名字/触发词/分类）与「弱信号」（描述重叠，
// 已按描述 token 数归一化并截到 0~3）。项目技能的跨项目过滤只认强信号。
func (s *Skill) scoreParts(taskLower string, taskTokens map[string]bool) (strong, desc int) {
	if taskLower == "" {
		return 0, 0
	}
	// ① 技能名直接出现（最强信号）。中文任务里名字也可能是中文，用分词判断更稳。
	name := strings.ToLower(s.Name)
	if name != "" {
		if strings.Contains(taskLower, name) {
			strong += 6
		} else if nameTokens := tokenize(name); len(nameTokens) > 1 &&
			overlapCount(nameTokens, taskTokens)*3 >= len(nameTokens)*2 {
			// 名字的 token 大部分都在任务里（处理「名字是 project-xxx、任务写 xxx」之类）。
			//
			// 两个必需条件，缺一个就会误判：
			//   len(nameTokens) > 1 —— 单 token 名字（database/game/memory/handoff…）
			//     没有任何可比较的结构，只能整词命中；此前用 `n*2/3` 计算阈值，
			//     n=1 时整数除法得 0，条件退化成 `0 >= 0` 恒真 → 这类技能在**任何**
			//     任务上都白拿 +3 分，把 top-N 名额全部吃掉（2026-12-10 实测：
			//     问「技能是否按项目过滤」时 database/Game/joplin/memory/unslop/ohmygame
			//     全部挤进注入列表，真正相关的反而落到「另有 N 个未列出」）。
			//   阈值用乘法表达 —— `ov*3 >= n*2` 等价于「≥2/3 命中」且不会被整除截断。
			strong += 3
		}
	}
	// ② 触发词（次强）。逐个用 token 重叠判断，中文触发词也能命中。
	for _, t := range s.Triggers {
		tl := strings.ToLower(strings.TrimSpace(t))
		if tl == "" {
			continue
		}
		if strings.Contains(taskLower, tl) {
			strong += 4
			continue
		}
		tt := tokenize(tl)
		if len(tt) > 0 && overlapCount(tt, taskTokens)*2 >= len(tt) {
			// 触发词有一半以上 token 命中
			strong += 2
		}
	}
	// ③ 分类
	if s.Category != "" && strings.Contains(taskLower, strings.ToLower(s.Category)) {
		strong += 3
	}
	// ④ 描述重叠（弱信号，**归一化**：按描述 token 数折算，避免长描述靠堆词刷分）
	if len(s.DescTokens) > 0 {
		ov := overlapCount(s.DescTokens, taskTokens)
		if ov > 0 {
			// 重叠率 → 0~3 分（bigram+unigram 会把同一短语重复计数，0.5 已算高度相关）
			ratio := float64(ov) / float64(len(s.DescTokens))
			desc = int(ratio*6 + 0.5)
			if desc > 3 {
				desc = 3
			}
		}
	}
	return strong, desc
}

// Relevant 按任务文本挑选要注入的技能。
//
// 返回 (注入列表, 未列出的数量)。task 为空时只返回常驻技能与当前项目技能
// （会话刚启动时还不知道要做什么，按名字序取前 N 会引入无关条目并和本轮重复）。
func (m *Manager) Relevant(task string, opt RelevanceOptions) ([]Skill, int) {
	all := m.All()
	if len(all) == 0 {
		return nil, 0
	}
	maxN := opt.MaxSkills
	if maxN <= 0 {
		maxN = defaultMaxInjectedSkills
	}
	taskLower := strings.ToLower(strings.TrimSpace(task))
	// 中文无空格，必须用 CJK 分词（unigram+bigram），否则整句只有一个 token，
	// 任何描述词都命中不了 → 该召回的技能全漏（实测过）。
	tokens := tokenize(taskLower)

	// always-on 优先占位。
	// 注意：RelevanceOptions 零值时 IncludeAlways=false（bool 零值），但「默认包含」
	// 才是符合直觉的语义——所以调用方不传时按包含处理，显式要排除请用
	// RelevanceOptions{ExcludeAlways: true}。
	var picked []Skill
	var rest []Skill
	for _, s := range all {
		if s.AlwaysOn && !opt.ExcludeAlways {
			picked = append(picked, s)
			continue
		}
		rest = append(rest, s)
	}

	if taskLower == "" {
		// 无任务文本（会话首条消息之前）：只注入**常驻技能**（always:true）与
		// **当前项目**的项目技能，不按名字序补足 N 条。
		// 旧行为按名字序取前 N，结果每次开局都是字母表最靠前的几条，既与任务
		// 无关，又和本轮按相关性注入的那段重复（两段之间不去重）。
		// 项目技能只在当前项目匹配时注入：它是「在某项目干过活之后自动生成的
		// 归纳」，会话开在哪个项目就该恢复哪个项目的记忆；其它项目的塞进来只会
		// 让模型误认工作目录。其余技能等有任务文本后按相关性召回，或用
		// skill_search 检索。
		remaining := maxN - len(picked)
		if remaining < 0 {
			remaining = 0
		}
		shown := 0
		for i := 0; i < len(rest) && shown < remaining; i++ {
			if !isProjectSkill(rest[i]) || !projectSkillAllowed(rest[i], opt.CurrentProject, "") {
				continue
			}
			picked = append(picked, rest[i])
			shown++
		}
		return picked, len(rest) - shown
	}

	// 有任务文本：按相关度排序，高于阈值才注入。
	// 其它项目的项目技能不参与打分——泛词描述（"项目/代码/Go"）几乎对任何
	// 中文任务都能刷出重叠分。
	type scored struct {
		s Skill
		n int
	}
	var cands []scored
	for _, s := range rest {
		strong, desc := s.scoreParts(taskLower, tokens)
		mine := isProjectSkill(s) && projectSkillMatchesCurrent(s, opt.CurrentProject)
		if isProjectSkill(s) && !mine && !projectSkillAllowed(s, opt.CurrentProject, taskLower) {
			// 别的项目的项目技能：描述泛词不可信，只认强信号（名字/触发词/分类）
			if strong == 0 {
				continue
			}
		}
		// 入选门槛（2026-12-10 收紧）：光「命中一个泛字」不算相关。
		// 描述弱信号是按重叠率归一化的 0~3 分，中文任务里「需要/任务/使用」这类
		// 词几乎无处不在，任何技能都能蹭到 1 分——这些条目一旦占满 top-N，
		// 就把真正相关的挤到「另有 N 个未列出」。要求：强信号命中，或弱信号
		// 至少 2 分（≈ 描述里 1/3 以上的词命中）。
		//
		// **当前项目**的项目技能是唯一例外：它就是「你正在干活的这个仓库」的笔记
		// （构建/发布/约定），对其中任何任务都算背景知识，不该因为任务文本没提到
		// 项目名而被挡掉。它按低分排在真正的强命中之后，只占一个名额。
		if !mine && strong == 0 && desc < 2 {
			continue
		}
		cands = append(cands, scored{s: s, n: strong + desc})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].n != cands[j].n {
			return cands[i].n > cands[j].n
		}
		return cands[i].s.Name < cands[j].s.Name
	})
	remaining := maxN - len(picked)
	if remaining < 0 {
		remaining = 0
	}
	for i := 0; i < len(cands) && i < remaining; i++ {
		picked = append(picked, cands[i].s)
	}
	hidden := len(rest) - min(len(cands), remaining)
	return picked, hidden
}

// Search 按关键词检索技能（供 skill_search 工具用）。
// 返回按相关度排序的结果，limit<=0 时默认 10。
func (m *Manager) Search(query string, limit int) []Skill {
	if limit <= 0 {
		limit = 10
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	tokens := tokenize(q)
	type scored struct {
		s Skill
		n int
	}
	var cands []scored
	for _, s := range m.All() {
		n := s.Score(q, tokens)
		if n == 0 && q != "" && strings.Contains(s.SearchText, q) {
			n = 2 // 子串兜底
		}
		if n > 0 {
			cands = append(cands, scored{s: s, n: n})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].n != cands[j].n {
			return cands[i].n > cands[j].n
		}
		return cands[i].s.Name < cands[j].s.Name
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]Skill, len(cands))
	for i, c := range cands {
		out[i] = c.s
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// RenderRelevant 渲染按相关性挑选后的技能索引段。
//
// 与 RenderIndex 的区别：只列 top-N 相关技能 + 一行「还有 N 个可用 skill_search 检索」。
// task 为空时只列常驻技能（always:true）与当前项目技能——会话刚起步还没任务文本，
// 按名字序猜「相关的」只会塞进无关条目。
func (m *Manager) RenderRelevant(task string, opt RelevanceOptions) string {
	picked, hidden := m.Relevant(task, opt)
	if len(picked) == 0 && hidden == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n## 可用技能\n")
	sb.WriteString("下面是与当前任务最相关的技能。任务匹配其描述时，用 read 工具读取路径对应的文件加载完整指令；")
	sb.WriteString("需要其它技能时用 `skill_search {\"query\": \"关键词\"}` 检索（全部技能：`/skills`）。\n")
	for _, sk := range picked {
		sb.WriteString("- ")
		if sk.Category != "" {
			sb.WriteString("[" + sk.Category + "] ")
		}
		sb.WriteString(sk.RenderIndex())
		sb.WriteString("\n")
	}
	if hidden > 0 {
		sb.WriteString(fmt.Sprintf("- …另有 %d 个技能未列出（用 `skill_search` 按关键词检索，或 `skill` 工具按名加载）\n", hidden))
	}
	return sb.String()
}
