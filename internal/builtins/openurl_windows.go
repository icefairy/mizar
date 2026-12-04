//go:build windows

package builtins

import "os/exec"

// openInBrowser 用系统默认浏览器打开 URL（rundll32 url.dll,FileProtocolHandler）。
// 不用 `start`：那是 cmd 内建命令，需要绕一层 cmd /c，且引号处理易出错。
func openInBrowser(u string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
