package builtins

import (
	"encoding/json"

	"mizar/internal/plugins"
	"mizar/internal/systask"
)

// TaskbookTools 返回任务书相关工具（只读：任务书、注册状态、运行记录）。
func TaskbookTools(dir string) []plugins.Tool {
	return []plugins.Tool{{
		Name: "task_list",
		Description: "List task books (scheduled agent tasks), whether they are registered in the OS scheduler " +
			"(Linux crontab / Windows schtasks) and their recent runs. Args: {task?: string, limit?: number}. " +
			"With task set, returns that task's run history, latest output and tool trace.",
		Run: func(args string) (string, error) {
			var p struct {
				Task  string `json:"task"`
				Limit int    `json:"limit"`
			}
			_ = json.Unmarshal([]byte(args), &p)
			if p.Task != "" {
				if p.Limit <= 0 {
					p.Limit = 10
				}
				return systask.LogsText(p.Task, p.Limit), nil
			}
			return systask.OverviewText(dir), nil
		},
	}}
}
