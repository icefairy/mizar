package main

// configcmd.go —— /config 命令：统一查看/修改所有运行配置项（表驱动）。
//
// 背景（用户诉求）：以前 /config 只硬编码支持 max_steps / context_window /
// user_agent 三项，其余配置项（thinking_level、skill_evolution、security_redact、
// permission_mode…）只能手改 ~/.mizar/config.json 再重启。现在改为「字段注册表」：
// 每个配置项描述 = 键名 + 别名 + 描述 + 类型 + get（显示当前值）+ apply（改运行态并
// 写回 cfg）。命令本身只负责解析参数、校验类型、统一持久化，加字段只需在 main 的
// 注册表里追加一行。
//
// 设计要点：
//   - provider 相关（base_url/api_key/model/providers/active_provider）不在此管，
//     仍由 /provider、/model、/apikey 专门命令处理（用户明确要求）。
//   - apply 负责「改运行态 + 改 cfg 字段」，命令层统一 Save；需要即时生效的字段在
//     apply 内直接改对应运行对象（client / agent / diag / redact…）。
//   - 可选布尔（*bool）用 on/off/true/false/1/0；default/unset/- 表示清除（nil）。

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"mizar/internal/agent"
	"mizar/internal/config"
)

// cfgField 一个可配置项的描述。apply 返回给用户的提示；err 非空则整体拒绝、不保存。
type cfgField struct {
	key    string   // 主键名（= config.json 的 json 名）
	alias  []string // 别名
	desc   string   // 一句话说明
	typ    string   // string | int | bool | optbool | enum
	enum   []string // enum 允许值
	get    func(cfg *config.Config) string
	apply  func(cfg *config.Config, raw string) (string, error)
	hidden bool // 不在列表里展示（如 deprecated）
}

// newConfigCommand 用字段注册表构造 /config 命令。
func newConfigCommand(fields []cfgField) agent.Command {
	return agent.Command{
		Name: "config",
		Description: "查看/修改所有运行配置（/config 列出 ｜ /config <键> 查看 ｜ " +
			"/config <键> <值> 修改并持久化）。provider 相关请用 /provider /model /apikey",
		Run: func(args string) (string, error) {
			args = strings.TrimSpace(args)
			cfg, err := config.LoadForWrite(config.DefaultPath())
			if err != nil {
				return "", fmt.Errorf("读取配置失败: %v", err)
			}

			// 无参：列出全部字段当前值 + 说明
			if args == "" {
				return renderConfigList(fields, cfg), nil
			}

			// 解析「键 [值...]」：值可以含空格（如 user_color "red"）
			key, raw, hasVal := splitConfigArg(args)
			f := findField(fields, key)
			if f == nil {
				return "", fmt.Errorf("未知配置项 %q。用 /config 查看全部可配置项", key)
			}
			// 只给键：显示该项详情 + 当前值
			if !hasVal {
				return renderConfigDetail(f, cfg), nil
			}

			msg, err := f.apply(cfg, raw)
			if err != nil {
				return "", err
			}
			if err := config.Save(config.DefaultPath(), cfg); err != nil {
				return "", fmt.Errorf("已应用到运行态，但持久化失败: %v", err)
			}
			return fmt.Sprintf("✓ %s\n已持久化到 %s", msg, config.DefaultPath()), nil
		},
	}
}

// splitConfigArg 把 "key rest of value" 拆成 (key, value, hasValue)。
func splitConfigArg(s string) (string, string, bool) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i+1:]), true
	}
	return s, "", false
}

// findField 按键名或别名查找（大小写不敏感）。
func findField(fields []cfgField, key string) *cfgField {
	lk := strings.ToLower(strings.TrimSpace(key))
	for i := range fields {
		if strings.ToLower(fields[i].key) == lk {
			return &fields[i]
		}
		for _, a := range fields[i].alias {
			if strings.ToLower(a) == lk {
				return &fields[i]
			}
		}
	}
	return nil
}

// renderConfigList 列出全部字段（按键名排序，hidden 的不显示）。
func renderConfigList(fields []cfgField, cfg *config.Config) string {
	visible := make([]cfgField, 0, len(fields))
	for _, f := range fields {
		if !f.hidden {
			visible = append(visible, f)
		}
	}
	sort.Slice(visible, func(i, j int) bool { return visible[i].key < visible[j].key })

	var sb strings.Builder
	sb.WriteString("运行配置（/config <键> 查看详情 ｜ /config <键> <值> 修改）:\n")
	for _, f := range visible {
		val := "?"
		if f.get != nil {
			val = f.get(cfg)
		}
		sb.WriteString(fmt.Sprintf("  %-20s = %-14s %s\n", f.key, val, f.desc))
	}
	sb.WriteString("\n提示: provider 相关（base_url/api_key/model）请用 /provider、/model、/apikey；")
	sb.WriteString("hooks 用 /hooks 或编辑 config.json；MCP 用 /mcp。")
	return sb.String()
}

// renderConfigDetail 单个字段详情。
func renderConfigDetail(f *cfgField, cfg *config.Config) string {
	val := "?"
	if f.get != nil {
		val = f.get(cfg)
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%s  %s\n", f.key, f.desc))
	sb.WriteString(fmt.Sprintf("当前值: %s\n", val))
	sb.WriteString(fmt.Sprintf("类型: %s", typeHint(f)))
	switch f.typ {
	case "enum":
		sb.WriteString("  可选: " + strings.Join(f.enum, " / "))
	case "bool", "optbool":
		sb.WriteString("  可选: on / off")
		if f.typ == "optbool" {
			sb.WriteString("（default/- 清除）")
		}
	}
	sb.WriteString(fmt.Sprintf("\n修改: /config %s <值>", f.key))
	return sb.String()
}

// typeHint 返回类型的友好说明。
func typeHint(f *cfgField) string {
	switch f.typ {
	case "int":
		return "整数"
	case "bool":
		return "布尔"
	case "optbool":
		return "可选布尔"
	case "enum":
		return "枚举"
	default:
		return "字符串"
	}
}

// parseBoolLoose 宽松解析布尔：on/off/true/false/1/0/yes/no。
func parseBoolLoose(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "true", "1", "yes", "y", "enable", "enabled":
		return true, true
	case "off", "false", "0", "no", "n", "disable", "disabled":
		return false, true
	}
	return false, false
}

// isUnsetToken 判断是否「清除」语义（把 *bool 置 nil = 用默认）。
func isUnsetToken(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "default", "unset", "reset", "nil", "-", "auto":
		return true
	}
	return false
}

// apply helpers —— 各类型字段共用的解析与赋值骨架，减少每个字段重复代码。

// setOptBool 解析 raw 并写 *bool 字段（清除语义写 nil）。
func setOptBool(raw string, target **bool) error {
	if isUnsetToken(raw) {
		*target = nil
		return nil
	}
	b, ok := parseBoolLoose(raw)
	if !ok {
		return fmt.Errorf("需要 on/off（或 default 清除）")
	}
	v := b
	*target = &v
	return nil
}

// setBool 解析 raw 并写 bool 字段。
func setBool(raw string, target *bool) error {
	b, ok := parseBoolLoose(raw)
	if !ok {
		return fmt.Errorf("需要 on/off")
	}
	*target = b
	return nil
}

// parseIntStrict 严格解析整数。
func parseIntStrict(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("需要整数，收到 %q", s)
	}
	return n, nil
}

// validEnum 校验枚举值（大小写不敏感），返回小写规范值。
func validEnum(raw string, allowed []string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	for _, a := range allowed {
		if strings.ToLower(a) == v {
			return a, nil
		}
	}
	return "", fmt.Errorf("需为: %s", strings.Join(allowed, " / "))
}

// orDefault 空串返回默认值。
func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// optBoolStr 把 *bool（nil=默认）渲染为显示文本。
func optBoolStr(p *bool, def bool) string {
	on := def
	if p != nil {
		on = *p
	}
	if on {
		return "on"
	}
	return "off"
}

// onOffStr 布尔转「开启/关闭」。
func onOffStr(on bool) string {
	if on {
		return "开启"
	}
	return "关闭"
}
