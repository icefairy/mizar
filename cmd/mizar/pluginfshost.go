// pluginfshost.go — 插件宿主函数的跨平台细节（文件写入 / 环境变量）。
//
// 为什么单独拆出来：这两个实现都藏着 Windows 语义坑，而且被 /market、memory、
// db、image_vision 等内置插件共同依赖，改错了影响面很大，需要单测覆盖：
//
//   - pluginFSWrite：插件普遍假定 fs_write 会建父目录。Windows 首次运行
//     ~/.mizar/memory、~/.mizar/skills 都不存在，直接 os.WriteFile 会失败
//     （memory 插件的 mem_stats 曾因此报 unable to open database file）。
//   - pluginEnv：Windows 进程通常只有 USERPROFILE 没有 HOME。插件若用
//     env("HOME") 定位 ~/.mizar，会拿到空串并回退成 "/root"，再被拼成
//     <当前盘>:\root\...（实测用户在 D: 盘下建出了 D:\root\.mizar），
//     且后续 shell 操作按 POSIX 语法调用 PowerShell 全部失败。
package main

import (
	"os"
	"path/filepath"
)

// pluginFSWrite 写文件，并自动创建父目录。
func pluginFSWrite(p, c string) error {
	if d := filepath.Dir(p); d != "" && d != "." && d != string(filepath.Separator) {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(p, []byte(c), 0o644)
}

// pluginEnv 读环境变量；对 HOME 做跨平台兜底。
//
// 回退顺序：环境变量本身 → USERPROFILE → os.UserHomeDir()。
// 只对 HOME 生效，其它变量保持原样语义（不发明值），避免插件逻辑受干扰。
func pluginEnv(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	if name == "HOME" {
		if v := os.Getenv("USERPROFILE"); v != "" {
			return v
		}
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
	}
	return ""
}
