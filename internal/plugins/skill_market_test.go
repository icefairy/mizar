package plugins

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mizar/internal/engine"
)

// hostWithHTTP 返回带 HTTP/FS/Shell 宿主函数的 HostFuncs（供 skill_market.ts 测试）。
// HOME 指向临时目录，避免污染真实 ~/.mizar/skills。
func hostWithHTTP(t *testing.T, home string) *engine.HostFuncs {
	t.Helper()
	return &engine.HostFuncs{
		Log: func(string) {},
		FSRead: func(p string) (string, error) {
			b, err := os.ReadFile(p)
			return string(b), err
		},
		FSWrite: func(p, c string) error {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			return os.WriteFile(p, []byte(c), 0o644)
		},
		ShellExec: func(cmd string) (string, error) {
			out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
			return string(out), err
		},
		Env: func(k string) string {
			if k == "HOME" || k == "MIZAR_HOME" {
				return home
			}
			return ""
		},
	}
}

// 内置 skill_market.ts：应注册 3 个工具 + 1 个 /market 命令；
// 命令帮助文本（无参数）不联网，可离线断言。
func TestSkillMarketPluginRegisters(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	if err != nil {
		t.Skipf("skill_market.ts 不存在: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skill_market.ts"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dir, hostWithHTTP(t, home))
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	for _, name := range []string{"market_skill_search", "market_skill_show", "market_skill_install"} {
		if _, ok := m.Get(name); !ok {
			t.Fatalf("工具 %s 未注册", name)
		}
	}
	cmd, ok := m.GetCommand("market")
	if !ok {
		t.Fatal("命令 /market 未注册")
	}
	out, err := cmd.Run("")
	if err != nil {
		t.Fatalf("/market 失败: %v", err)
	}
	for _, want := range []string{"云技能市场", "/market install", "/market hot"} {
		if !strings.Contains(out, want) {
			t.Fatalf("/market 帮助缺少 %q:\n%s", want, out)
		}
	}
}

// 用假 SkillHub 服务端跑通「搜索 → 编号 → 安装」链路（不依赖真实网络）。
func TestSkillMarketSearchAndInstall(t *testing.T) {
	const slug = "demo-skill"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/search"):
			w.Write([]byte(`{"results":[{"slug":"demo-skill","displayName":"演示技能","downloads":123,"description":"测试用技能","category":"dev"}]}`))
		case r.URL.Path == "/api/v1/skills/"+slug+"/files":
			w.Write([]byte(`{"files":[{"path":"SKILL.md"},{"path":"references/x.md"},{"path":"assets/a.txt"}]}`))
		case r.URL.Path == "/api/v1/skills/"+slug+"/file":
			w.Write([]byte("# demo skill body"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	home := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	if err != nil {
		t.Skipf("skill_market.ts 不存在: %v", err)
	}
	// 把写死的 https://api.skillhub.cn 换成测试服务端地址
	patched := strings.ReplaceAll(string(src), `"https://api.skillhub.cn"`, `"`+srv.URL+`"`)
	os.WriteFile(filepath.Join(dir, "skill_market.ts"), []byte(patched), 0o644)

	// http_request 用真实 HTTP 客户端访问测试服务端
	host := hostWithHTTP(t, home)
	host.HTTPRequest = func(method, url, body, headersJSON string) (string, error) {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if rerr != nil {
				break
			}
		}
		return string(buf), nil
	}
	m := NewManager(dir, host)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}

	cmd, _ := m.GetCommand("market")
	out, err := cmd.Run("demo")
	if err != nil {
		t.Fatalf("搜索失败: %v", err)
	}
	if !strings.Contains(out, "[1] 演示技能") || !strings.Contains(out, "/market install") {
		t.Fatalf("搜索结果不对:\n%s", out)
	}

	out, err = cmd.Run("install 1")
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if !strings.Contains(out, "成功 3 个") {
		t.Fatalf("安装输出不对:\n%s", out)
	}
	// 落地检查：含子目录
	for _, rel := range []string{"demo-skill/SKILL.md", "demo-skill/references/x.md", "demo-skill/assets/a.txt"} {
		p := filepath.Join(home, ".mizar", "skills", rel)
		if b, err := os.ReadFile(p); err != nil {
			t.Fatalf("文件未落地 %s: %v", p, err)
		} else if !strings.Contains(string(b), "demo skill body") {
			t.Fatalf("文件内容不对 %s", p)
		}
	}
}

// 命令元注解 @timeout / @ack 应被解析到 Command 上（否则插件命令会被 TUI 的
// 5s 默认超时打断，长耗时命令也没有即时反馈）。
func TestSkillMarketCommandMeta(t *testing.T) {
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	if err != nil {
		t.Skipf("skill_market.ts 不存在: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "skill_market.ts"), src, 0o644)
	m := NewManager(dir, hostWithHTTP(t, t.TempDir()))
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	cmd, ok := m.GetCommand("market")
	if !ok {
		t.Fatal("/market 未注册")
	}
	// 批量安装可能装十几个技能，超时须足够宽（当前声明 300s）
	if cmd.Timeout != 300*time.Second {
		t.Fatalf("Timeout 应为 300s，实际 %v", cmd.Timeout)
	}
	if !strings.Contains(cmd.Ack, "技能市场") {
		t.Fatalf("Ack 未解析: %q", cmd.Ack)
	}
	// 插件命令默认超时应为 60s（不是 TUI 的 5s），否则网络型命令必超时
	if defaultPluginCmdTimeout != 60*time.Second {
		t.Fatalf("默认超时应为 60s，实际 %v", defaultPluginCmdTimeout)
	}
}

// /market install 支持一次装多个（编号可空格或逗号分隔），任一个失败不影响其他。
func TestSkillMarketInstallMultiple(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/search"):
			w.Write([]byte(`{"results":[
				{"slug":"skill-a","displayName":"技能A","downloads":10,"description":"a"},
				{"slug":"skill-b","displayName":"技能B","downloads":9,"description":"b"},
				{"slug":"skill-c","displayName":"技能C","downloads":8,"description":"c"}]}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Write([]byte(`{"files":[{"path":"SKILL.md"}]}`))
		case strings.HasSuffix(r.URL.Path, "/file"):
			w.Write([]byte("# body"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	home := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	if err != nil {
		t.Skipf("skill_market.ts 不存在: %v", err)
	}
	patched := strings.ReplaceAll(string(src), `"https://api.skillhub.cn"`, `"`+srv.URL+`"`)
	os.WriteFile(filepath.Join(dir, "skill_market.ts"), []byte(patched), 0o644)

	host := hostWithHTTP(t, home)
	host.HTTPRequest = func(method, url, body, headersJSON string) (string, error) {
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if rerr != nil {
				break
			}
		}
		return string(buf), nil
	}
	m := NewManager(dir, host)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	cmd, _ := m.GetCommand("market")
	if out, err := cmd.Run("测试"); err != nil {
		t.Fatalf("搜索失败: %v", err)
	} else if !strings.Contains(out, "[3] 技能C") {
		t.Fatalf("搜索结果条目不全:\n%s", out)
	}

	// 空格分隔多个
	out, err := cmd.Run("install 1 3")
	if err != nil {
		t.Fatalf("批量安装失败: %v", err)
	}
	if !strings.Contains(out, "成功 2 个") {
		t.Fatalf("批量安装统计不对:\n%s", out)
	}
	for _, name := range []string{"skill-a", "skill-c"} {
		if _, err := os.Stat(filepath.Join(home, ".mizar", "skills", name, "SKILL.md")); err != nil {
			t.Fatalf("%s 未落地: %v", name, err)
		}
	}
	// 逗号分隔单个
	if _, err := cmd.Run("install 2"); err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".mizar", "skills", "skill-b", "SKILL.md")); err != nil {
		t.Fatalf("skill-b 未落地: %v", err)
	}
}

// 逗号分隔与 --dir / 旧式目录名 的解析
func TestSkillMarketInstallArgForms(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/search"):
			w.Write([]byte(`{"results":[{"slug":"s-a","displayName":"A"},{"slug":"s-b","displayName":"B"}]}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Write([]byte(`{"files":[{"path":"SKILL.md"}]}`))
		case strings.HasSuffix(r.URL.Path, "/file"):
			w.Write([]byte("# body"))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	home := t.TempDir()
	src, _ := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	patched := strings.ReplaceAll(string(src), `"https://api.skillhub.cn"`, `"`+srv.URL+`"`)
	os.WriteFile(filepath.Join(dir, "skill_market.ts"), []byte(patched), 0o644)

	host := hostWithHTTP(t, home)
	host.HTTPRequest = func(method, url, body, headersJSON string) (string, error) {
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if rerr != nil {
				break
			}
		}
		return string(buf), nil
	}
	m := NewManager(dir, host)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	cmd, _ := m.GetCommand("market")
	cmd.Run("x") // 建立编号缓存

	// 逗号分隔批量
	if out, _ := cmd.Run("install 1,2"); !strings.Contains(out, "成功 2 个") {
		t.Fatalf("逗号批量失败:\n%s", out)
	}
	// --dir 自定义目录（先删掉 s-a 以便重装）
	os.RemoveAll(filepath.Join(home, ".mizar", "skills", "s-a"))
	out, _ := cmd.Run("install 1 --dir my-custom")
	if !strings.Contains(out, "my-custom") {
		t.Fatalf("--dir 未生效:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, ".mizar", "skills", "my-custom", "SKILL.md")); err != nil {
		t.Fatalf("my-custom 未落地: %v", err)
	}
	// --dir 配多目标应被拒绝
	if out, _ := cmd.Run("install 1 2 --dir xx"); !strings.Contains(out, "--dir 只适用于单个目标") {
		t.Fatalf("多目标 + --dir 应报错:\n%s", out)
	}
}

// windowsLikeHost 模拟 Windows 宿主：没有 HOME（只有 USERPROFILE），
// shell_exec 一律失败（PowerShell 不认 mkdir -p / stat -c / cat）。
// 这是 /market 报 "GoError: exit status 1" 的真实环境。
func windowsLikeHost(t *testing.T, home string) *engine.HostFuncs {
	t.Helper()
	shellCalls := 0
	_ = shellCalls
	h := &engine.HostFuncs{
		Log: func(string) {},
		FSRead: func(p string) (string, error) {
			b, err := os.ReadFile(p)
			return string(b), err
		},
		// 宿主修复后的语义：fs_write 自动建父目录
		FSWrite: func(p, c string) error {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			return os.WriteFile(p, []byte(c), 0o644)
		},
		// 关键：任何 shell 调用都失败（模拟 PowerShell 下 POSIX 语法必失败）
		ShellExec: func(cmd string) (string, error) {
			return "", fmt.Errorf("exit status 1")
		},
		Env: func(k string) string {
			switch k {
			case "USERPROFILE":
				return home
			case "MIZAR_HOME", "HOME":
				return "" // Windows 上 HOME 通常不存在
			}
			return ""
		},
	}
	return h
}

// /market 在「Windows 语义」宿主上必须完全可用：不依赖 shell、家目录走
// USERPROFILE、目录由 fs_write 自动创建。回归自用户实测的 exit status 1。
func TestSkillMarketWorksOnWindowsLikeHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/search"):
			w.Write([]byte(`{"results":[{"slug":"cocos-dev","displayName":"Cocos","downloads":5,"description":"cocos 技能"}]}`))
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Write([]byte(`{"files":[{"path":"SKILL.md"},{"path":"references/a.md"}]}`))
		case strings.HasSuffix(r.URL.Path, "/file"):
			w.Write([]byte("# body"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	home := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	if err != nil {
		t.Skipf("skill_market.ts 不存在: %v", err)
	}
	patched := strings.ReplaceAll(string(src), `"https://api.skillhub.cn"`, `"`+srv.URL+`"`)
	if err := os.WriteFile(filepath.Join(dir, "skill_market.ts"), []byte(patched), 0o644); err != nil {
		t.Fatal(err)
	}

	host := windowsLikeHost(t, home)
	host.HTTPRequest = func(method, url, body, headersJSON string) (string, error) {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(buf)
			sb.Write(buf[:n])
			if rerr != nil {
				break
			}
		}
		return sb.String(), nil
	}

	m := NewManager(dir, host)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	cmd, ok := m.GetCommand("market")
	if !ok {
		t.Fatal("/market 未注册")
	}

	// 1) 搜索：绝不能因 shell 失败抛错
	out, err := cmd.Run("cocos")
	if err != nil {
		t.Fatalf("搜索在 Windows 语义宿主上失败: %v\n%s", err, out)
	}
	if !strings.Contains(out, "[1] Cocos") {
		t.Fatalf("搜索结果不对:\n%s", out)
	}
	if strings.Contains(out, "缓存写入失败") {
		t.Fatalf("搜索缓存应可写入:\n%s", out)
	}

	// 2) 编号缓存可用（说明 last-search.json 落在了 USERPROFILE 下）
	cache := filepath.Join(home, ".mizar", "skill-market", "last-search.json")
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("编号缓存未写到 USERPROFILE: %v", err)
	}

	// 3) 安装：文件应落地到 $USERPROFILE/.mizar/skills/cocos-dev
	out, err = cmd.Run("install 1")
	if err != nil {
		t.Fatalf("安装在 Windows 语义宿主上失败: %v\n%s", err, out)
	}
	if !strings.Contains(out, "成功 2 个") {
		t.Fatalf("安装输出不对:\n%s", out)
	}
	for _, rel := range []string{"cocos-dev/SKILL.md", "cocos-dev/references/a.md"} {
		p := filepath.Join(home, ".mizar", "skills", rel)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("文件未落地 %s: %v", p, err)
		}
	}
}

// 家目录兜底：MIZAR_HOME/HOME/USERPROFILE 全为空时也不能落到 /root，
// 否则会在 Windows 上写出 <当前盘>:\root\.mizar。
func TestSkillMarketNoRootFallback(t *testing.T) {
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "assets", "extensions", "skill_market.ts"))
	if err != nil {
		t.Skipf("skill_market.ts 不存在: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skill_market.ts"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	host := &engine.HostFuncs{
		Log:       func(string) {},
		Env:       func(string) string { return "" },
		ShellExec: func(string) (string, error) { return "", fmt.Errorf("boom") },
	}
	m := NewManager(dir, host)
	if _, failed := m.LoadAll(); len(failed) > 0 {
		t.Fatalf("load failed: %v", failed)
	}
	if got := src; strings.Contains(string(got), `return h || "/root"`) {
		t.Fatal("skill_market.ts 仍硬编码 /root 兜底")
	}
	// stat -c / cat 这类「读文件/取大小」的 POSIX 依赖必须彻底消失
	lines := strings.Split(string(src), "\n")
	for _, ln := range lines {
		code := strings.TrimSpace(ln)
		if strings.HasPrefix(code, "//") || strings.HasPrefix(code, "*") {
			continue
		}
		if strings.Contains(code, `"stat -c `) || strings.Contains(code, `"cat "`) {
			t.Fatalf("skill_market.ts 仍依赖 POSIX shell 读文件: %s", code)
		}
	}
	// 任何 shell_exec 调用都必须紧邻 try（失败不能冒到命令层），
	// 否则 Windows/PowerShell 上的失败会重现 exit status 1。
	for i, ln := range lines {
		if !strings.Contains(ln, "shell_exec(") || strings.Contains(ln, "declare const") {
			continue
		}
		lo := i - 3
		if lo < 0 {
			lo = 0
		}
		if !strings.Contains(strings.Join(lines[lo:i+1], "\n"), "try {") {
			t.Fatalf("shell_exec 调用未被 try 包裹（第 %d 行）: %s", i+1, strings.TrimSpace(ln))
		}
	}
}
