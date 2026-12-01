//go:build windows

package systask

import (
	"encoding/csv"
	"fmt"
	"strings"
)

// NewBackend 返回当前平台的系统调度器后端。
func NewBackend() Backend { return &schtasksBackend{run: RunCommand} }

// Supported 当前平台是否支持注册系统级定时任务。
func Supported() bool { return true }

const schtasksFolder = "Mizar"

type schtasksBackend struct {
	run func(name string, args ...string) (string, error)
}

func (b *schtasksBackend) Name() string { return "schtasks (Windows)" }

func winTaskName(name string) string { return schtasksFolder + "\\" + name }

func (b *schtasksBackend) Register(name string, spec Spec, command string) error {
	schedArgs, err := spec.WindowsScheduleArgs()
	if err != nil {
		return err
	}
	args := []string{"/Create", "/TN", winTaskName(name), "/TR", command}
	args = append(args, schedArgs...)
	args = append(args, "/F")
	if out, err := b.run("schtasks", args...); err != nil {
		return fmt.Errorf("创建计划任务失败: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

func (b *schtasksBackend) Remove(name string) error {
	out, err := b.run("schtasks", "/Delete", "/TN", winTaskName(name), "/F")
	if err != nil {
		low := strings.ToLower(out)
		if strings.Contains(low, "cannot find") || strings.Contains(low, "找不到") {
			return nil
		}
		return fmt.Errorf("删除计划任务失败: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

func (b *schtasksBackend) List() ([]Entry, error) {
	out, err := b.run("schtasks", "/Query", "/FO", "CSV", "/NH")
	if err != nil {
		return nil, fmt.Errorf("查询计划任务失败: %v", err)
	}
	reader := csv.NewReader(strings.NewReader(out))
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("解析 schtasks 输出失败: %w", err)
	}
	var entries []Entry
	prefix := "\\" + schtasksFolder + "\\"
	for _, rec := range records {
		if len(rec) < 2 {
			continue
		}
		tn := strings.TrimSpace(rec[0])
		if !strings.HasPrefix(strings.ToLower(tn), strings.ToLower(prefix)) {
			continue
		}
		entries = append(entries, Entry{
			Name:     tn[len(prefix):],
			Schedule: strings.TrimSpace(rec[1]),
			Detail:   strings.Join(rec, " | "),
		})
	}
	return entries, nil
}
