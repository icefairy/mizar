package main

// README 顶部版本号与 docs/changelog.md 的同步守卫。
//
// 背景：版本号的唯一真源是 main.go 的 `var version`，Makefile 与各接口都自动派生；
// 但 README 顶部的「当前版本」和 Version 徽章、以及 changelog 的版本标题是手写的，
// 发版时极易漏改——文档上看到的版本就和实际二进制对不上。
// 这个测试把「漏改」变成构建期失败，不依赖人记性。

import (
	"os"
	"strings"
	"testing"
)

// TestReadmeVersionInSync README 必须声明当前版本，且与 main.go 的 version 一致。
func TestReadmeVersionInSync(t *testing.T) {
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatalf("读 README.md: %v", err)
	}
	md := string(raw)
	// 只看文件开头部分，避免正文里提到旧版本号造成误判
	head := md
	if len(head) > 2000 {
		head = head[:2000]
	}
	if !strings.Contains(head, "当前版本：`"+version+"`") {
		t.Fatalf("README 顶部应含「当前版本：`%s`」（main.go 的 version）", version)
	}
	if !strings.Contains(head, "version-"+version+"-blue") {
		t.Fatalf("README 顶部的 Version 徽章应指向 %s", version)
	}
}

// TestChangelogHasCurrentVersion changelog 顶部应有当前版本的段落标题。
func TestChangelogHasCurrentVersion(t *testing.T) {
	raw, err := os.ReadFile("../../docs/changelog.md")
	if err != nil {
		t.Fatalf("读 docs/changelog.md: %v", err)
	}
	md := string(raw)
	head := md
	if len(head) > 4000 {
		head = head[:4000]
	}
	if !strings.Contains(head, "## ["+version+"]") {
		t.Fatalf("changelog 顶部应有「## [%s] — 日期」段落（当前版本发布说明）", version)
	}
}
