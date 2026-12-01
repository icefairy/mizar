package systask

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// TraceItem 一次工具调用的过程记录。
type TraceItem struct {
	At     string `json:"at,omitempty"`
	Tool   string `json:"tool"`
	Args   string `json:"args,omitempty"`
	Reason string `json:"reason,omitempty"`
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Run 一次任务书执行记录。
type Run struct {
	ID         string      `json:"id"`
	Task       string      `json:"task"`
	StartedAt  time.Time   `json:"started_at"`
	FinishedAt time.Time   `json:"finished_at,omitempty"`
	Status     string      `json:"status"`
	Error      string      `json:"error,omitempty"`
	SessionID  string      `json:"session_id,omitempty"`
	Reply      string      `json:"reply,omitempty"`
	Trace      []TraceItem `json:"trace,omitempty"`
}

const (
	StatusRunning = "running"
	StatusOK      = "ok"
	StatusError   = "error"
)

// BeginRun 创建一个 running 状态的运行记录。
func BeginRun(task, sessionID string) (*Run, error) {
	if !nameRe.MatchString(task) {
		return nil, fmt.Errorf("任务名 %q 非法", task)
	}
	now := time.Now()
	r := &Run{
		ID:        now.Format("20060102-150405.000"),
		Task:      task,
		StartedAt: now,
		Status:    StatusRunning,
		SessionID: sessionID,
	}
	if err := saveRun(r); err != nil {
		return nil, err
	}
	return r, nil
}

// FinishRun 落盘最终状态、回答与过程记录。
func FinishRun(r *Run, reply string, trace []TraceItem, runErr error) error {
	if r == nil {
		return nil
	}
	r.FinishedAt = time.Now()
	r.Reply = truncate(reply, 64*1024)
	for i := range trace {
		trace[i].Args = truncate(trace[i].Args, 2000)
		trace[i].Result = truncate(trace[i].Result, 8000)
		trace[i].Error = truncate(trace[i].Error, 2000)
	}
	r.Trace = trace
	if runErr != nil {
		r.Status = StatusError
		r.Error = runErr.Error()
	} else {
		r.Status = StatusOK
	}
	return saveRun(r)
}

// ListRuns 返回某任务的运行记录（新的在前）。task 为空表示全部任务。
func ListRuns(task string, limit int) ([]Run, error) {
	root := RunsDir()
	var dirs []string
	if task != "" {
		dirs = []string{filepath.Join(root, task)}
	} else {
		es, err := os.ReadDir(root)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}
		for _, e := range es {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(root, e.Name()))
			}
		}
	}
	var runs []Run
	for _, d := range dirs {
		files, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(d, f.Name()))
			if err != nil {
				continue
			}
			var r Run
			if json.Unmarshal(data, &r) == nil {
				runs = append(runs, r)
			}
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].StartedAt.After(runs[j].StartedAt) })
	if limit > 0 && len(runs) > limit {
		runs = runs[:limit]
	}
	return runs, nil
}

// LatestRun 返回某任务最近一次运行记录（可能为 nil）。
func LatestRun(task string) *Run {
	rs, err := ListRuns(task, 1)
	if err != nil || len(rs) == 0 {
		return nil
	}
	return &rs[0]
}

func saveRun(r *Run) error {
	dir := filepath.Join(RunsDir(), r.Task)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, r.ID+".json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RenderRuns 渲染运行记录列表。
func RenderRuns(rs []Run) string {
	if len(rs) == 0 {
		return "（暂无运行记录）"
	}
	var sb strings.Builder
	for _, r := range rs {
		sb.WriteString(fmt.Sprintf("  %s  %-10s %s  %s\n",
			r.StartedAt.Format("2006-01-02 15:04"),
			r.Task, statusMark(r), duration(r)))
		if r.Error != "" {
			sb.WriteString("      " + truncate(r.Error, 160) + "\n")
		}
	}
	return sb.String()
}

// RenderOverview 渲染任务书 + 最近一次运行的总览。
func RenderOverview(books []*TaskBook, registered map[string]bool) string {
	if len(books) == 0 {
		return "（暂无任务书。在 ~/.mizar/taskbooks/ 下新建 .md 文件即可）"
	}
	var sb strings.Builder
	for _, b := range books {
		state := "未注册"
		if registered != nil && registered[b.Name] {
			state = "已注册"
		}
		enabled := ""
		if !b.Enabled {
			enabled = " (disabled)"
		}
		sb.WriteString(fmt.Sprintf("  %-16s %-18s %-8s%s\n", b.Name, b.Spec.String(), state, enabled))
		if r := LatestRun(b.Name); r != nil {
			sb.WriteString(fmt.Sprintf("      最近: %s %s %s\n",
				r.StartedAt.Format("2006-01-02 15:04"), statusMark(*r), duration(*r)))
		}
	}
	return sb.String()
}

func statusMark(r Run) string {
	switch r.Status {
	case StatusOK:
		return "成功"
	case StatusError:
		return "失败"
	case StatusRunning:
		return "运行中"
	}
	return r.Status
}

func duration(r Run) string {
	if r.FinishedAt.IsZero() {
		return "-"
	}
	d := r.FinishedAt.Sub(r.StartedAt)
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n…（已截断）"
}
