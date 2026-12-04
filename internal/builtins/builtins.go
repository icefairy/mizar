// Package builtins 提供 pi 式内置工具（Go 实现，注册为 Agent 可直接调用的工具）。
//
// 与插件导出的 tool_* 同一通道（plugins.Manager），LLM 循环中可直接使用：
//
//	| 工具   | 参数                                            | 说明               |
//	|--------|-------------------------------------------------|--------------------|
//	| bash   | command, timeout(可选)                          | 执行 shell 命令    |
//	| grep   | pattern, path, glob, ignoreCase, literal, context | 内容搜索           |
//	| find   | pattern, path, limit                            | 文件查找（glob）   |
//	| read   | path, offset, limit                             | 读文件             |
//	| write  | path, content                                   | 写文件             |
//	| edit   | path, oldText, newText                          | 精准替换（可多次） |
//	| ls     | path, limit                                     | 列目录             |
//	| upload_file | path, content, encoding(text/base64)        | 从内容创建文件     |
//
// 每个工具 Run(args string) 接收 JSON 参数（与插件 tool_* 一致）。
package builtins

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"mizar/internal/plugins"
	"mizar/internal/shell"
	"mizar/internal/zigboot"
)

// All 返回全部内置工具。skillsDir 为技能目录（skill_manage / skill 用）。
// onPluginFileChanged 可选回调：write/edit 写入插件目录内文件后触发（插件自动热重载，nil = 不启用）；
// 返回值会追加到工具输出（如“✓ 插件已重载”或编译错误），让模型立即感知插件生效与否。
func All(skillsDir string, onPluginFileChanged func(path string) string) []plugins.Tool {
	tools := []plugins.Tool{
		toolBash(),
		toolGrep(),
		toolFind(),
		toolRead(),
		toolWrite(onPluginFileChanged),
		toolUploadFile(),
		toolEdit(onPluginFileChanged),
		toolLS(),
		toolRepoMap(),
		skillManage(skillsDir),
		toolTodo(),
		toolAskUser(),
		toolSkill(skillsDir),
		toolExitPlanMode(),
		toolRespond(),
		toolOpenURL(),
	}
	tools = append(tools, platformTools()...)
	return tools
}

// toolBash 执行 shell 命令（对齐 pi 的 bash 工具：timeout 可选，无默认超时）。
// 需要限制执行时间时，由模型自行传 timeout 或在命令前加 `timeout` 命令。
func toolBash() plugins.Tool {
	run, runInDir := dualRun(func(cwd, args string) (string, error) {
		var p struct {
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		}
		if err := json.Unmarshal([]byte(args), &p); err != nil || p.Command == "" {
			return "", fmt.Errorf("bash: args {command} required")
		}
		// 跨平台 shell 选择：Unix bash/sh，Windows PowerShell(pwsh/5.1)→cmd。
		// pi-lens-ignore: go-command-injection (bash tool is designed to execute shell commands)
		cmd := shell.Command(p.Command)
		// per-call 工作目录：Web 会话按 <workspace>/<convID> 执行；cwd 为空保持进程 cwd。
		if cwd != "" {
			if err := os.MkdirAll(cwd, 0o755); err == nil {
				cmd.Dir = cwd
			}
		}
		// 内嵌 Zig 工具链：已释放时把其目录前置到子进程 PATH，
		// 让 `zig build-exe ...` 直接可用，不必每次写绝对路径。
		cmd.Env = zigboot.Env(os.Environ())
		// 设置进程组：超时 kill 时杀掉整个进程树（含子进程），防孤儿化（平台抽象）
		setupProcessGroup(cmd)
		// 增量输出：边跑边回调给 UI（对齐 pi 0.73.0）；回调为 nil 时退化为纯累计
		out := newStreamWriter(bashStreamFn(), bashStreamMinInterval)
		cmd.Stdout = out
		cmd.Stderr = out
		if err := cmd.Start(); err != nil {
			return "", err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		// 命令结束（无论成败/超时）后 Flush 尾部输出，保证最后一段不丢
		defer out.Flush()
		if p.Timeout > 0 {
			select {
			case err := <-done:
				if err != nil {
					return out.String(), err
				}
			case <-time.After(time.Duration(p.Timeout) * time.Second):
				_ = killProcessTree(cmd)
				return out.String(), fmt.Errorf("bash: timeout after %ds", p.Timeout)
			}
		} else {
			// 默认 60s 超时，防止命令无限阻塞
			select {
			case err := <-done:
				if err != nil {
					return out.String(), err
				}
			case <-time.After(60 * time.Second):
				_ = killProcessTree(cmd)
				return out.String(), fmt.Errorf("bash: timeout after 60s (default)")
			}
		}
		// PowerShell 会把重定向到管道的错误流序列化成 CLIXML，先清理成纯文本。
		full := shell.CleanOutput(out.String())
		// 输出截断（对齐 pi truncateHead）：50KB / 2000 行双限，保留头部（bash 输出按时间顺序看头部最有意义）
		truncated, show, truncBy, totalLines, totalBytes := truncateOutput(full)
		if truncated {
			path, werr := dumpToTemp(full)
			if werr != nil {
				return fmt.Sprintf("truncated (%s): showing %d of %d lines / %d of %d bytes (temp dump failed: %v)",
					truncBy, show, totalLines, bashMaxBytes, totalBytes, werr), nil
			}
			warn := fmt.Sprintf("truncated (%s): showing %d of %d lines / %d of %d bytes. Full output: %s",
				truncBy, show, totalLines, bashMaxBytes, totalBytes, path)
			return warn, nil
		}
		return strings.TrimSpace(full), nil
	})
	return plugins.Tool{Name: "bash", Description: bashToolDescription(), Run: run, RunInDir: runInDir}
}

// bashToolDescription 工具描述。
//
// 注意：具体用哪个 shell 会随平台自动探测、也可能被 /shell 手动切换改变，
// 所以这里只给通用说明 + 指向系统提示的「命令行环境」一节（那一节每次
// SystemPrompt 重建都会按 shell.Current() 重新生成，切换后调用 ReloadTools
// 即刷新）。不要在这里硬编码 PowerShell/bash 语法——切换后会变成错误提示。
func bashToolDescription() string {
	return "Execute a shell command on the host. Args: {command: string, timeout?: number(seconds)}. " +
		"Returns combined stdout+stderr. Default 60s timeout; pass timeout to override if the command may run longer. " +
		"Use it only when an external program must be run — file read/write/edit/grep/find/ls have built-in cross-platform tools " +
		"that behave identically on Windows/Linux/Android and should be preferred. " +
		"Syntax depends on the current shell (bash/sh/ash/mksh on Unix; PowerShell or cmd on Windows) — " +
		"see the 命令行环境 section of the system prompt for the active one and for known environment limits (missing awk, no /tmp, etc); " +
		"the user can change it with /shell."
}

// truncateOutput 截断 bash 输出，保留头部（对齐 pi truncateHead）。
// 返回 (truncated, shownLines, reason, totalLines, totalBytes)。
// reason = "lines" | "bytes" | "both"。
func truncateOutput(content string) (bool, int, string, int, int) {
	lines := strings.Split(content, "\n")
	if strings.HasSuffix(content, "\n") && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	totalLines := len(lines)
	totalBytes := len(content)
	if totalLines <= readMaxLines && totalBytes <= bashMaxBytes {
		return false, totalLines, "", totalLines, totalBytes
	}
	var sb strings.Builder
	byteUsed := 0
	shown := 0
	for i, line := range lines {
		lineBytes := len(line) + 1 // +1 for \n
		if byteUsed+lineBytes > bashMaxBytes && i > 0 {
			break
		}
		sb.WriteString(line)
		if i < len(lines)-1 {
			sb.WriteByte('\n')
		}
		byteUsed += lineBytes
		shown++
		if shown >= readMaxLines {
			break
		}
	}
	var truncBy string
	if shown >= readMaxLines && byteUsed > bashMaxBytes {
		truncBy = "both"
	} else if shown >= readMaxLines {
		truncBy = "lines"
	} else {
		truncBy = "bytes"
	}
	return true, shown, truncBy, totalLines, totalBytes
}
