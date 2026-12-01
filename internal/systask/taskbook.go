// Package systask 实现「任务书 + 系统级定时任务」。
//
// 任务书是带 frontmatter 的 Markdown 文件：frontmatter 描述调度规则，
// 正文是交给 Agent 执行的任务内容。注册后由操作系统调度器负责触发
// （Linux: 用户 crontab；Windows: 计划任务 schtasks），mizar 只负责
// 在每次运行时记录过程与结果，供内置任务列表查看。
package systask

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"mizar/internal/config"
)

// TaskBook 一份任务书。
type TaskBook struct {
	Name     string
	Schedule string
	Workdir  string
	Model    string
	Enabled  bool
	Prompt   string
	Path     string
	Spec     Spec
}

var nameRe = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")

// TaskbooksDir 返回默认任务书目录（~/.mizar/taskbooks）。
func TaskbooksDir() string { return filepath.Join(config.ConfigDir(), "taskbooks") }

// RunsDir 返回运行记录根目录（~/.mizar/taskruns）。
func RunsDir() string { return filepath.Join(config.ConfigDir(), "taskruns") }

// ParseTaskBook 解析任务书内容。path 仅用于推导默认名称与留档。
func ParseTaskBook(path string, data []byte) (*TaskBook, error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	meta, body, err := splitFrontmatter(text)
	if err != nil {
		return nil, err
	}
	tb := &TaskBook{
		Enabled: true,
		Prompt:  strings.TrimSpace(body),
		Path:    path,
	}
	for k, v := range meta {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "name":
			tb.Name = strings.TrimSpace(v)
		case "schedule":
			tb.Schedule = strings.TrimSpace(v)
		case "workdir", "work_dir":
			tb.Workdir = strings.TrimSpace(v)
		case "model":
			tb.Model = strings.TrimSpace(v)
		case "enabled":
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "false", "no", "off", "0":
				tb.Enabled = false
			}
		}
	}
	if tb.Name == "" {
		base := filepath.Base(path)
		tb.Name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if !nameRe.MatchString(tb.Name) {
		return nil, fmt.Errorf("任务书 %s: 名称 %q 非法（只允许字母数字与 . _ -，最长 64）", path, tb.Name)
	}
	if tb.Prompt == "" {
		return nil, fmt.Errorf("任务书 %s: 正文（任务内容）为空", path)
	}
	if tb.Schedule == "" {
		return nil, fmt.Errorf("任务书 %s: frontmatter 缺少 schedule", path)
	}
	spec, err := ParseSpec(tb.Schedule)
	if err != nil {
		return nil, fmt.Errorf("任务书 %s: %w", path, err)
	}
	tb.Spec = spec
	if tb.Workdir != "" {
		tb.Workdir = expandHome(tb.Workdir)
	}
	return tb, nil
}

// LoadTaskBook 读取并解析单个任务书文件。
func LoadTaskBook(path string) (*TaskBook, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseTaskBook(path, data)
}

// LoadDir 读取目录下全部 *.md 任务书（不含子目录）。
// 单个文件损坏不会中断，错误一并返回供展示。
func LoadDir(dir string) ([]*TaskBook, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var books []*TaskBook
	var errs []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		tb, err := LoadTaskBook(filepath.Join(dir, e.Name()))
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		books = append(books, tb)
	}
	sort.Slice(books, func(i, j int) bool { return books[i].Name < books[j].Name })
	if len(errs) > 0 {
		return books, fmt.Errorf("%s", strings.Join(errs, "\n"))
	}
	return books, nil
}

// Resolve 按名称或路径定位任务书。ref 含路径分隔符或 .md 后缀时按路径处理。
func Resolve(dir, ref string) (*TaskBook, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("任务书名称不能为空")
	}
	if strings.ContainsAny(ref, "/\\") || strings.HasSuffix(strings.ToLower(ref), ".md") {
		return LoadTaskBook(expandHome(ref))
	}
	tb, err := LoadTaskBook(filepath.Join(dir, ref+".md"))
	if err == nil {
		return tb, nil
	}
	// 回退：目录内 name 字段匹配（文件名可以与名称不同）。
	books, _ := LoadDir(dir)
	for _, b := range books {
		if b.Name == ref {
			return b, nil
		}
	}
	return nil, fmt.Errorf("未找到任务书 %q（目录 %s）", ref, dir)
}

// splitFrontmatter 拆分 YAML 风格 frontmatter（仅支持 key: value 平铺写法）。
func splitFrontmatter(text string) (map[string]string, string, error) {
	meta := map[string]string{}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return meta, text, nil
	}
	rest := text[4:]
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return nil, "", fmt.Errorf("frontmatter 未闭合（缺少结束的 ---）")
	}
	head := rest[:idx]
	body := rest[idx+4:]
	body = strings.TrimPrefix(body, "\n")
	for _, line := range strings.Split(head, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if i := strings.Index(v, " #"); i >= 0 && !strings.HasPrefix(v, "\"") {
			v = strings.TrimSpace(v[:i])
		}
		v = strings.Trim(v, "\"'")
		meta[strings.TrimSpace(k)] = v
	}
	return meta, body, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
