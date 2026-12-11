//go:build !windows

package builtins

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// isWSL 判断当前是否跑在 WSL 里（WSL1/WSL2 的 /proc/version 都带 microsoft）。
func isWSL() bool {
	b, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	s := strings.ToLower(string(b))
	return strings.Contains(s, "microsoft") || strings.Contains(s, "wsl")
}

// openInBrowser 用系统默认浏览器打开 URL。
//
// Linux: xdg-open（失败回退常见浏览器）；macOS: open；WSL: powershell Start-Process。
//
// 为什么 WSL 要特殊处理：WSL 里 xdg-open 在很多发行版上没有 WSL 分支，没装
// wslview/WSLg 时直接失败；即便成功，中间那层脚本会把 URL 拼进 shell 命令行，
// URL 里的 `&` 会被当成命令分隔符，查询串从第一个 `&` 处被截断。OAuth 授权地址
// 参数多（client_id/code_challenge/response_type…），截断后服务端只收到前半段，
// 于是报出与真正原因无关的错误，例如 CloudBase 的
// `Unsupported response_type. Only "code" is supported.`。直接交给
// powershell.exe 的 Start-Process 用单引号字面量传参，全程不经过 shell 拼接。
func openInBrowser(u string) error {
	type candidate struct {
		name string
		args []string
	}
	var candidates []candidate
	switch {
	case runtime.GOOS == "darwin":
		candidates = []candidate{{"open", []string{u}}, {"xdg-open", []string{u}}}
	case isWSL():
		// PowerShell 单引号字面量：URL 内的单引号需翻倍转义。
		quoted := "'" + strings.ReplaceAll(u, "'", "''") + "'"
		candidates = []candidate{
			{"powershell.exe", []string{"-NoProfile", "-NonInteractive", "-Command", "Start-Process " + quoted}},
			{"wslview", []string{u}},
			{"xdg-open", []string{u}},
		}
	default:
		candidates = []candidate{{"xdg-open", []string{u}}, {"open", []string{u}}}
	}

	var lastErr error
	for _, c := range candidates {
		if _, err := exec.LookPath(c.name); err != nil {
			lastErr = err
			continue
		}
		cmd := exec.Command(c.name, c.args...)
		// 不等待浏览器退出（浏览器可能长时间驻留）：Start 后即返回。
		if err := cmd.Start(); err != nil {
			lastErr = err
			continue
		}
		go func(c *exec.Cmd) { _ = c.Wait() }(cmd)
		return nil
	}
	if lastErr == nil {
		lastErr = exec.ErrNotFound
	}
	return lastErr
}
