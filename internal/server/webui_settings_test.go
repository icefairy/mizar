package server

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"mizar/internal/config"
)

// getJSON 带 cookie 发 GET。
func getJSON(t *testing.T, url string, cookies []*http.Cookie) resp {
	t.Helper()
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer r.Body.Close()
	body, _ := io.ReadAll(r.Body)
	return resp{code: r.StatusCode, body: string(body)}
}

// TestSettingsModelPersistsToConfig 模型改动必须落到 config.json（TUI 与 WebUI
// 共用的唯一真源），否则重启或切到 TUI 就丢了。
func TestSettingsModelPersistsToConfig(t *testing.T) {
	_, ts, cookies := newProviderTestServer(t)
	r := postJSON(t, ts.URL+"/web/api/settings", map[string]any{"model": "glm-5.3-flash"}, cookies)
	if r.code != http.StatusOK {
		t.Fatalf("POST settings: %d %s", r.code, r.body)
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Model != "glm-5.3-flash" {
		t.Fatalf("config.json model = %q, want glm-5.3-flash", cfg.Model)
	}
	// 其它字段不得被这次局部提交清空
	if cfg.BaseURL == "" || cfg.APIKey == "" {
		t.Fatalf("局部保存不应清空 base_url/api_key: %+v", cfg)
	}
}

// TestSettingsGetModelFromRuntime GET /web/api/settings 的 model 取运行时真值，
// 不能被 webstore 里的旧模型带偏（与 TUI 保持一致）。
func TestSettingsGetModelFromRuntime(t *testing.T) {
	srv, ts, cookies := newProviderTestServer(t)
	stale := srv.web.store.getSettings()
	stale.Model = "stale-model"
	srv.web.store.saveSettings(stale)

	r := getJSON(t, ts.URL+"/web/api/settings", cookies)
	if r.code != http.StatusOK {
		t.Fatalf("GET settings: %d %s", r.code, r.body)
	}
	var body struct {
		Settings webSettings `json:"settings"`
		Model    string      `json:"model"`
	}
	if err := json.Unmarshal([]byte(r.body), &body); err != nil {
		t.Fatalf("bad json: %v (%s)", err, r.body)
	}
	want := srv.agent.Model()
	if body.Settings.Model != want || body.Model != want {
		t.Fatalf("settings.model=%q model=%q, want %q", body.Settings.Model, body.Model, want)
	}
}

// TestApplyStoredSettingsKeepsConfigModel 启动时应用持久化设置不得用 webstore
// 里的旧模型覆盖 config.json 的模型。
func TestApplyStoredSettingsKeepsConfigModel(t *testing.T) {
	srv, _, _ := newProviderTestServer(t)
	before := srv.agent.Model()
	stale := srv.web.store.getSettings()
	stale.Model = "stale-model"
	srv.web.store.saveSettings(stale)
	srv.ApplyStoredSettings()
	if got := srv.agent.Model(); got != before {
		t.Fatalf("ApplyStoredSettings 改动了模型: %q -> %q", before, got)
	}
}

// TestSettingsPostReturnsMerged 局部提交（如顶部快捷选模型）时，响应必须回吐
// 合并后的完整设置，否则前端 curSettings 被覆盖成只剩 model，下次保存会把
// 温度/历史条数等参数悄悄清空。
func TestSettingsPostReturnsMerged(t *testing.T) {
	_, ts, cookies := newProviderTestServer(t)
	full := map[string]any{"model": "m1", "max_history": 37, "temperature": 0.3, "system": "sys-prompt"}
	if r := postJSON(t, ts.URL+"/web/api/settings", full, cookies); r.code != http.StatusOK {
		t.Fatalf("POST full: %d %s", r.code, r.body)
	}
	r := postJSON(t, ts.URL+"/web/api/settings", map[string]any{"model": "m2"}, cookies)
	if r.code != http.StatusOK {
		t.Fatalf("POST partial: %d %s", r.code, r.body)
	}
	var body struct {
		Settings webSettings `json:"settings"`
	}
	if err := json.Unmarshal([]byte(r.body), &body); err != nil {
		t.Fatalf("bad json: %v (%s)", err, r.body)
	}
	if body.Settings.MaxHistory != 37 || body.Settings.System != "sys-prompt" {
		t.Fatalf("局部提交后其余设置被清空: %+v", body.Settings)
	}
	if body.Settings.Temperature == nil || *body.Settings.Temperature != 0.3 {
		t.Fatalf("temperature 丢失: %+v", body.Settings.Temperature)
	}
}
