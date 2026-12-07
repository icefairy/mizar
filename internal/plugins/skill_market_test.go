package plugins

import (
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
