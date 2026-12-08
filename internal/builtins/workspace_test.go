package builtins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolvePathBoundary(t *testing.T) {
	// cwd 为空：CLI/TUI 行为不变，原样返回
	if p, err := resolvePath("", "../whatever"); err != nil || p != "../whatever" {
		t.Fatalf("empty cwd should pass through: %q %v", p, err)
	}
	base := filepath.Join(t.TempDir(), "convA")
	got, err := resolvePath(base, "a.txt")
	if err != nil || got != filepath.Join(base, "a.txt") {
		t.Fatalf("relative join: %q %v", got, err)
	}
	// 绝对路径落在 cwd 内允许
	if _, err := resolvePath(base, filepath.Join(base, "sub", "b.txt")); err != nil {
		t.Fatalf("inside absolute should be allowed: %v", err)
	}
	// 相对路径可以带 .. 跳出 cwd（不再强制隔离）
	if got, err := resolvePath(base, "../escape.txt"); err != nil || got != filepath.Join(filepath.Dir(base), "escape.txt") {
		t.Fatalf("relative .. should resolve outside cwd: %q %v", got, err)
	}
	// 绝对路径可以指向 cwd 之外（如项目目录、/etc）
	for _, outside := range []string{"/etc/passwd", filepath.Join(filepath.Dir(base), "x")} {
		if got, err := resolvePath(base, outside); err != nil || got != filepath.Clean(outside) {
			t.Fatalf("absolute outside cwd should pass through: %q %v", got, err)
		}
	}
	// 解析时应顺手建好工作空间目录
	if fi, err := os.Stat(base); err != nil || !fi.IsDir() {
		t.Fatalf("workspace dir not created: %v", err)
	}
}

func TestFileToolsHonorCwd(t *testing.T) {
	var writeTool, readTool = findTool(t, "write"), findTool(t, "read")
	convA := filepath.Join(t.TempDir(), "A")
	convB := filepath.Join(t.TempDir(), "B")

	if _, err := writeTool.RunInDir(convA, `{"path":"note.txt","content":"from A"}`); err != nil {
		t.Fatalf("write in A: %v", err)
	}
	out, err := readTool.RunInDir(convA, `{"path":"note.txt"}`)
	if err != nil || !strings.Contains(out, "from A") {
		t.Fatalf("read in A: %q %v", out, err)
	}
	// 同一个相对文件名在 B 会话仍按 B 的 cwd 解析，看不到 A 的文件
	if _, err := readTool.RunInDir(convB, `{"path":"note.txt"}`); err == nil {
		t.Fatal("read in B should not see A's file")
	}
	// 绝对路径可以读到 cwd 之外的文件（内置文件工具不限制在 cwd 内）
	if err := os.WriteFile(filepath.Join(filepath.Dir(convA), "outside.txt"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = readTool.RunInDir(convA, `{"path":"`+filepath.Join(filepath.Dir(convA), "outside.txt")+`"}`)
	if err != nil || !strings.Contains(out, "outside") {
		t.Fatalf("absolute path outside cwd should be readable: %q %v", out, err)
	}
	// Run（cwd 空）保持老行为：在进程 cwd 下解析
	if _, err := resolvePath("", "note.txt"); err != nil {
		t.Fatal(err)
	}
}

func findTool(t *testing.T, name string) pluginTool {
	t.Helper()
	for _, tl := range All("", nil) {
		if tl.Name == name {
			return pluginTool{Run: tl.Run, RunInDir: tl.RunInDir}
		}
	}
	t.Fatalf("tool %q not found", name)
	return pluginTool{}
}

type pluginTool struct {
	Run      func(string) (string, error)
	RunInDir func(string, string) (string, error)
}
