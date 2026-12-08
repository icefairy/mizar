package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mizar/internal/engine"
)

// 内置 memory.ts 插件：应注册全部 mem_* 工具与 /mem 命令。
func TestMemoryPluginLoads(t *testing.T) {
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "memory.ts"))
	if err != nil {
		t.Skipf("memory.ts 不存在: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.ts"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dir, &engine.HostFuncs{Log: func(string) {}})
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	for _, name := range []string{
		"mem_write", "mem_search", "mem_list", "mem_get", "mem_delete",
		"mem_stats", "mem_clear",
	} {
		if _, ok := m.Get(name); !ok {
			t.Errorf("工具 %s 未注册", name)
		}
	}
}

// Windows 语义宿主（只有 USERPROFILE、无 HOME，父目录不存在）下，
// memory 插件必须能建库并读写 —— 回归用户实测的
// mem_stats 报 "unable to open database file"。
func TestMemoryPluginWorksOnWindowsLikeHost(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "memory.ts"))
	if err != nil {
		t.Skipf("memory.ts 不存在: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.ts"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	host := &engine.HostFuncs{
		Log: func(string) {},
		Env: func(k string) string {
			if k == "USERPROFILE" {
				return home
			}
			return "" // Windows 上 HOME/MIZAR_HOME 通常不存在
		},
		// 修复后的宿主语义：fs_write 自动建父目录
		FSWrite: func(p, c string) error {
			if e := os.MkdirAll(filepath.Dir(p), 0o755); e != nil {
				return e
			}
			return os.WriteFile(p, []byte(c), 0o644)
		},
		DBQuery:     func(driver, dsn, sql string) (string, error) { return engine.DBQueryFn(driver, dsn, sql) },
		DBExecBatch: engine.DBExecBatchFn,
		DBClose:     engine.DBCloseFn,
	}
	m := NewManager(dir, host)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}

	write, ok := m.Get("mem_write")
	if !ok {
		t.Fatal("mem_write 未注册")
	}
	if out, err := write.Run(`{"content":"windows 可用性验证"}`); err != nil {
		t.Fatalf("mem_write 失败（库建不出来？）: %v\n%s", err, out)
	} else if strings.Contains(out, "unable to open database file") {
		t.Fatalf("mem_write 报库打不开:\n%s", out)
	}
	// 库应落在 $USERPROFILE/.mizar/memory/mem.db
	db := filepath.Join(home, ".mizar", "memory", "mem.db")
	if _, err := os.Stat(db); err != nil {
		t.Fatalf("mem.db 未落在 USERPROFILE 下: %v", err)
	}
	stat, ok := m.Get("mem_stats")
	if !ok {
		t.Fatal("mem_stats 未注册")
	}
	if out, err := stat.Run(`{}`); err != nil {
		t.Fatalf("mem_stats 失败: %v", err)
	} else if strings.Contains(out, "unable to open") {
		t.Fatalf("mem_stats 报错:\n%s", out)
	}
}
