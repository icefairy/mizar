//go:build linux

package systask

import (
	"fmt"
	"os"
	"strings"
)

// NewBackend 返回当前平台的系统调度器后端。
func NewBackend() Backend { return &cronBackend{run: RunCommand} }

// Supported 当前平台是否支持注册系统级定时任务。
func Supported() bool { return true }

type cronBackend struct {
	run func(name string, args ...string) (string, error)
}

func (b *cronBackend) Name() string { return "crontab (Linux)" }

func (b *cronBackend) read() (string, error) {
	out, err := b.run("crontab", "-l")
	if err != nil {
		low := strings.ToLower(out)
		if strings.Contains(low, "no crontab") {
			return "", nil
		}
		return "", fmt.Errorf("读取 crontab 失败: %v: %s", err, strings.TrimSpace(out))
	}
	return out, nil
}

func (b *cronBackend) write(raw string) error {
	f, err := os.CreateTemp("", "mizar-crontab-*.txt")
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.WriteString(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if out, err := b.run("crontab", path); err != nil {
		return fmt.Errorf("写入 crontab 失败: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

func (b *cronBackend) List() ([]Entry, error) {
	raw, err := b.read()
	if err != nil {
		return nil, err
	}
	return parseCronBlocks(raw), nil
}

func (b *cronBackend) Register(name string, spec Spec, command string) error {
	raw, err := b.read()
	if err != nil {
		return err
	}
	raw = upsertCronBlock(raw, name, spec.CronExpr(), command)
	return b.write(raw)
}

func (b *cronBackend) Remove(name string) error {
	raw, err := b.read()
	if err != nil {
		return err
	}
	next, changed := removeCronBlock(raw, name)
	if !changed {
		return nil
	}
	return b.write(next)
}

const (
	cronBegin = "# >>> mizar-task:"
	cronEnd   = "# <<< mizar-task:"
)

func upsertCronBlock(current, name, expr, command string) string {
	current, _ = removeCronBlock(current, name)
	if current != "" && !strings.HasSuffix(current, "\n") {
		current += "\n"
	}
	var sb strings.Builder
	sb.WriteString(current)
	fmt.Fprintf(&sb, "%s%s >>>\n", cronBegin, name)
	// crontab 中 % 有特殊含义（换行），必须转义。
	fmt.Fprintf(&sb, "%s %s\n", expr, strings.ReplaceAll(command, "%", "\\%"))
	fmt.Fprintf(&sb, "%s%s <<<\n", cronEnd, name)
	return sb.String()
}

// removeCronBlock 删除指定任务的标记块；返回新内容与是否发生删除。
func removeCronBlock(current, name string) (string, bool) {
	begin := cronBegin + name + " >>>"
	end := cronEnd + name + " <<<"
	lines := strings.Split(current, "\n")
	var out []string
	changed := false
	inBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == begin {
			inBlock = true
			changed = true
			continue
		}
		if inBlock && trimmed == end {
			inBlock = false
			continue
		}
		if inBlock {
			continue
		}
		out = append(out, line)
	}
	res := strings.Join(out, "\n")
	// 清理尾部多余空行，避免每次更新累积。
	res = strings.TrimRight(res, "\n")
	if res != "" {
		res += "\n"
	}
	return res, changed
}

// parseCronBlocks 解析本程序写入的标记块。
func parseCronBlocks(raw string) []Entry {
	lines := strings.Split(raw, "\n")
	var out []Entry
	inBlock := false
	var name string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, cronBegin) && strings.HasSuffix(trimmed, ">>>") {
			name = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, cronBegin), ">>>"))
			inBlock = true
			continue
		}
		if strings.HasPrefix(trimmed, cronEnd) {
			inBlock = false
			continue
		}
		if !inBlock || trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		e := Entry{Name: name, Detail: trimmed}
		if len(fields) >= 5 {
			e.Schedule = strings.Join(fields[:5], " ")
			e.Command = strings.Join(fields[5:], " ")
		} else {
			e.Command = trimmed
		}
		out = append(out, e)
	}
	return out
}
