package systask

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Entry 系统调度器中的一条已注册任务。
type Entry struct {
	Name     string
	Schedule string
	Command  string
	Detail   string
}

// Backend 系统调度器后端（Linux: crontab；Windows: schtasks）。
type Backend interface {
	// Name 后端名称（展示用）。
	Name() string
	// List 列出由 mizar 注册的任务。
	List() ([]Entry, error)
	// Register 注册/覆盖一条任务，command 为要执行的完整命令行。
	Register(name string, spec Spec, command string) error
	// Remove 删除一条任务（不存在时不应报错）。
	Remove(name string) error
}

// ExecutablePath 返回当前二进制的绝对路径（注册到系统调度器时使用）。
func ExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(exe)
}

// commandFor 生成调度器要执行的命令行。
// Linux 由 shell 解析，Windows 直接 CreateProcess（引号规则不同）。
func commandFor(tb *TaskBook, exe string) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("\"%s\" -taskbook \"%s\"", exe, tb.Path)
	}
	logDir := filepath.Join(RunsDir(), tb.Name)
	_ = os.MkdirAll(logDir, 0o755)
	logPath := filepath.Join(logDir, "scheduler.log")
	prefix := ""
	if tb.Workdir != "" {
		prefix = "cd " + shellQuote(tb.Workdir) + " && "
	}
	return fmt.Sprintf("%s%s -taskbook %s >> %s 2>&1", prefix, shellQuote(exe), shellQuote(tb.Path), shellQuote(logPath))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// RunCommand 执行外部命令并返回合并输出（测试可替换）。
var RunCommand = func(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}
