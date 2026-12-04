//go:build !windows

package builtins

import (
	"os/exec"
	"runtime"
)

// openInBrowser 用系统默认浏览器打开 URL。
// Linux: xdg-open（失败回退常见浏览器）；macOS: open。
func openInBrowser(u string) error {
	candidates := [][]string{{"xdg-open", u}, {"open", u}}
	if runtime.GOOS == "darwin" {
		candidates = [][]string{{"open", u}, {"xdg-open", u}}
	}
	var lastErr error
	for _, c := range candidates {
		if _, err := exec.LookPath(c[0]); err != nil {
			lastErr = err
			continue
		}
		cmd := exec.Command(c[0], c[1:]...)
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
