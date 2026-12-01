package systask

import (
	"fmt"
	"strings"
)

// RegisterTask 把任务书注册进当前平台的系统调度器。
func RegisterTask(tb *TaskBook, exe string) error {
	if !Supported() {
		return fmt.Errorf("当前平台不支持系统级定时任务")
	}
	if !tb.Enabled {
		return fmt.Errorf("任务书 %s 已禁用（frontmatter enabled: false），先启用再注册", tb.Name)
	}
	return NewBackend().Register(tb.Name, tb.Spec, commandFor(tb, exe))
}

// UnregisterTask 从系统调度器删除任务（不存在不报错）。
func UnregisterTask(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("任务名 %q 非法", name)
	}
	return NewBackend().Remove(name)
}

// CommandPreview 返回将写入调度器的命令行（便于人工确认）。
func CommandPreview(tb *TaskBook, exe string) string {
	return commandFor(tb, exe)
}

// OverviewText 生成任务书 + 注册状态 + 最近运行的总览文本。
func OverviewText(dir string) string {
	var sb strings.Builder
	sb.WriteString("任务书目录: " + dir + "\n\n")
	books, loadErr := LoadDir(dir)
	reg := map[string]bool{}
	backendErr := ""
	if Supported() {
		if es, err := NewBackend().List(); err != nil {
			backendErr = err.Error()
		} else {
			for _, e := range es {
				reg[e.Name] = true
			}
		}
	} else {
		backendErr = "当前平台不支持系统级定时任务"
	}
	sb.WriteString(RenderOverview(books, reg))
	sb.WriteString("\n")
	if loadErr != nil {
		sb.WriteString("\n解析失败:\n" + loadErr.Error() + "\n")
	}
	if backendErr != "" {
		sb.WriteString("\n⚠ 无法读取系统调度器状态: " + backendErr + "\n")
	}
	runs, _ := ListRuns("", 15)
	sb.WriteString("\n最近运行（最多 15 条）:\n")
	sb.WriteString(RenderRuns(runs))
	return sb.String()
}

// LogsText 返回某任务的运行记录文本。
func LogsText(task string, limit int) string {
	runs, err := ListRuns(task, limit)
	if err != nil {
		return "读取运行记录失败: " + err.Error()
	}
	if len(runs) == 0 {
		return fmt.Sprintf("（任务 %s 暂无运行记录）", task)
	}
	var sb strings.Builder
	sb.WriteString(RenderRuns(runs))
	for _, r := range runs[:1] {
		sb.WriteString("\n最近一次输出:\n")
		sb.WriteString(r.Reply)
		sb.WriteString("\n")
		if len(r.Trace) > 0 {
			sb.WriteString("\n过程（工具调用）:\n")
			for _, t := range r.Trace {
				fmt.Fprintf(&sb, "  [%s] %s %s\n", t.At, t.Tool, truncate(t.Args, 200))
				if t.Error != "" {
					sb.WriteString("      错误: " + truncate(t.Error, 300) + "\n")
				} else if t.Result != "" {
					sb.WriteString("      " + truncate(t.Result, 300) + "\n")
				}
			}
		}
	}
	return sb.String()
}
