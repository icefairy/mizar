//go:build !linux && !windows

package systask

import "fmt"

// NewBackend 返回当前平台的系统调度器后端（不支持时返回占位实现）。
func NewBackend() Backend { return unsupportedBackend{} }

// Supported 当前平台是否支持注册系统级定时任务。
func Supported() bool { return false }

type unsupportedBackend struct{}

func (unsupportedBackend) Name() string { return "不支持的系统" }

func (unsupportedBackend) List() ([]Entry, error) {
	return nil, fmt.Errorf("当前平台不支持系统级定时任务（仅 Linux crontab / Windows schtasks）")
}

func (unsupportedBackend) Register(string, Spec, string) error {
	return fmt.Errorf("当前平台不支持系统级定时任务（仅 Linux crontab / Windows schtasks）")
}

func (unsupportedBackend) Remove(string) error { return nil }
