package builtins

import (
	"os"
	"path/filepath"
)

// resolvePath 把模型/用户给的路径锚到本次调用的工作目录。
//
// cwd 为空 → 原样返回，CLI/TUI/RPC 行为完全不变。
// 相对路径 → filepath.Join(cwd, p)，让模型的相对路径落在会话工作目录里。
// 绝对路径 → 原样清洗后返回：**不做 cwd 越界限制**，模型可以读项目目录、
// /tmp 等 cwd 之外的文件（内置文件工具不应被锁死在 cwd 内）。
func resolvePath(cwd, p string) (string, error) {
	if cwd == "" {
		return p, nil
	}
	if p == "" {
		p = "."
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	base := filepath.Clean(cwd)
	// 工作空间目录可能尚未创建（用户还没上传过文件）。这里顺手建好，
	// 让模型的 ls/read 得到「空目录」而不是 ENOENT，也保证 bash 的 cmd.Dir 可用。
	_ = os.MkdirAll(base, 0o755)
	return filepath.Clean(filepath.Join(base, p)), nil
}

// dualRun 从一份实现生成 Tool.Run（cwd==""，老行为）与 Tool.RunInDir（带 cwd）。
// 这样内置工具只有一处正体，CLI/TUI 走 Run、Web 走 RunInDir，不会逻辑漂移。
func dualRun(fn func(cwd, args string) (string, error)) (func(args string) (string, error), func(cwd, args string) (string, error)) {
	return func(args string) (string, error) { return fn("", args) },
		func(cwd, args string) (string, error) { return fn(cwd, args) }
}
