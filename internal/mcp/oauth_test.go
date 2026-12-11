package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOAuthServer 一个最小的 MCP + OAuth 授权服务器，模拟真实服务端行为：
//   - /mcp 端点：无有效 Bearer 时 401
//   - /.well-known/oauth-protected-resource/mcp（只实现「带 path 后缀」这一条，
//     故意不实现裸路径，用来复现 ONES 的形态）
//   - /.well-known/oauth-authorization-server/mcp、DCR、authorize（自动回跳）、token
type fakeOAuthServer struct {
	srv *httptest.Server
	// mcp401NoMetadata true 时 401 响应不带 resource_metadata 参数（ONES 的真实行为）
	mcp401NoMetadata bool
	// acceptToken 目前被 MCP 端点接受的 access token
	acceptToken atomic.Value
	// issuedCounter 统计 token 端点调用次数
	tokenCalls atomic.Int32
	// refreshSeen 记录收到过的 refresh_token
	refreshSeen atomic.Value
}

func newFakeOAuthServer(t *testing.T) *fakeOAuthServer {
	t.Helper()
	f := &fakeOAuthServer{}
	f.acceptToken.Store("")
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", f.handleMCP)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		base := f.srv.URL
		writeJSON(w, map[string]any{
			"resource":              base + "/mcp",
			"authorization_servers": []string{base + "/mcp"},
		})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/mcp", func(w http.ResponseWriter, r *http.Request) {
		base := f.srv.URL
		writeJSON(w, map[string]any{
			"issuer":                                base + "/mcp",
			"authorization_endpoint":                base + "/mcp/oauth/authorize",
			"token_endpoint":                        base + "/mcp/oauth/token",
			"registration_endpoint":                 base + "/mcp/oauth/register",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})
	mux.HandleFunc("/mcp/oauth/register", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]any{
			"client_id":                  "test-client",
			"token_endpoint_auth_method": "none",
			"redirect_uris":              []string{},
		})
	})
	mux.HandleFunc("/mcp/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("response_type") != "code" {
			http.Error(w, "unsupported response_type", 400)
			return
		}
		if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
			http.Error(w, "PKCE required", 400)
			return
		}
		to, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			http.Error(w, "bad redirect_uri", 400)
			return
		}
		tq := to.Query()
		tq.Set("code", "the-code")
		tq.Set("state", q.Get("state"))
		to.RawQuery = tq.Encode()
		http.Redirect(w, r, to.String(), http.StatusFound)
	})
	mux.HandleFunc("/mcp/oauth/token", f.handleToken)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOAuthServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	want := f.acceptToken.Load().(string)
	if want == "" || auth != "Bearer "+want {
		if f.mcp401NoMetadata {
			// 复现 ONES：只有 realm/error，没有 resource_metadata
			w.Header().Set("WWW-Authenticate", `Bearer realm="OAuth", error="invalid_token", error_description="Missing or invalid access token"`)
		} else {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="OAuth", resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, f.srv.URL))
		}
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]any{"error": "invalid_token"})
		return
	}
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	id := "1"
	if len(req.ID) > 0 {
		id = string(req.ID)
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":%q,"capabilities":{},"serverInfo":{"name":"fake","version":"1"}}}`, id, ProtocolVersion)
}

func (f *fakeOAuthServer) handleToken(w http.ResponseWriter, r *http.Request) {
	f.tokenCalls.Add(1)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		if r.Form.Get("code") != "the-code" {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		if r.Form.Get("code_verifier") == "" {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": "invalid_request", "error_description": "code_verifier required"})
			return
		}
		f.acceptToken.Store("tok-1")
		writeJSON(w, map[string]any{
			"access_token":  "tok-1",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": "rt-1",
		})
	case "refresh_token":
		rt := r.Form.Get("refresh_token")
		f.refreshSeen.Store(rt)
		if rt != "rt-1" {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": "invalid_grant"})
			return
		}
		f.acceptToken.Store("tok-2")
		writeJSON(w, map[string]any{
			"access_token":  "tok-2",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": "rt-2",
		})
	default:
		w.WriteHeader(400)
		writeJSON(w, map[string]any{"error": "unsupported_grant_type"})
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ---------------------------------------------------------------------------

// TestResourceMetadataFallbackWithoutChallenge 复现 ONES 形态：401 不带
// resource_metadata，且裸路径 404，只有「带 path 后缀」那条能用。
func TestResourceMetadataFallbackWithoutChallenge(t *testing.T) {
	f := newFakeOAuthServer(t)
	f.mcp401NoMetadata = true

	ctx := context.Background()
	challenge := ProbeAuthChallenge(ctx, f.srv.URL+"/mcp", nil)
	if strings.Contains(challenge, "resource_metadata") {
		t.Fatalf("测试前提不成立：challenge 不该带 resource_metadata，实际 %q", challenge)
	}
	meta, hitURL, err := DiscoverResource(ctx, f.srv.URL+"/mcp", challenge, nil)
	if err != nil {
		t.Fatalf("fallback 发现失败: %v", err)
	}
	if len(meta.AuthorizationServers) != 1 || meta.AuthorizationServers[0] != f.srv.URL+"/mcp" {
		t.Fatalf("authorization_servers 不对: %+v", meta.AuthorizationServers)
	}
	want := f.srv.URL + "/.well-known/oauth-protected-resource/mcp"
	if hitURL != want {
		t.Fatalf("应命中带 path 后缀的地址 %s，实际 %s", want, hitURL)
	}
}

// TestResourceMetadataURLsOrder 校验候选顺序符合 MCP 规范（先带 path，再裸路径）。
func TestResourceMetadataURLsOrder(t *testing.T) {
	got := ResourceMetadataURLs("http://h:30011/mcp")
	if len(got) < 2 {
		t.Fatalf("候选太少: %v", got)
	}
	if got[0] != "http://h:30011/.well-known/oauth-protected-resource/mcp" {
		t.Fatalf("第一条应为带 path 后缀，实际 %s", got[0])
	}
	if got[1] != "http://h:30011/.well-known/oauth-protected-resource" {
		t.Fatalf("第二条应为裸路径，实际 %s", got[1])
	}
}

// TestChallengeParam 解析 WWW-Authenticate 里的参数。
func TestChallengeParam(t *testing.T) {
	c := `Bearer realm="OAuth", resource_metadata="http://h/.well-known/oauth-protected-resource/mcp", error="invalid_token"`
	if got := challengeParam(c, "resource_metadata"); got != "http://h/.well-known/oauth-protected-resource/mcp" {
		t.Fatalf("resource_metadata 解析错误: %q", got)
	}
	if got := challengeParam(`Bearer error="invalid_token"`, "resource_metadata"); got != "" {
		t.Fatalf("不该解析出值: %q", got)
	}
	// 不应误命中后缀相同的键
	if got := challengeParam(`Bearer other_resource_metadata="x"`, "resource_metadata"); got != "" {
		t.Fatalf("误命中 other_resource_metadata: %q", got)
	}
}

// TestAuthorizeEndToEnd 完整授权流程：发现 → DCR → PKCE → 回调 → 换 token → 落盘。
func TestAuthorizeEndToEnd(t *testing.T) {
	t.Setenv("MIZAR_OAUTH_DIR", t.TempDir())
	f := newFakeOAuthServer(t)
	f.mcp401NoMetadata = true

	var seenAuthURL string
	res, err := Authorize(context.Background(), AuthFlow{
		Server:      "fake",
		ResourceURL: f.srv.URL + "/mcp",
		Timeout:     20 * time.Second,
		OnAuthURL: func(u string) {
			seenAuthURL = u
			// 模拟用户在浏览器里完成授权：跟随 302 回到本地回调。
			go func() {
				resp, gerr := (&http.Client{Timeout: 10 * time.Second}).Get(u)
				if gerr == nil {
					resp.Body.Close()
				}
			}()
		},
	})
	if err != nil {
		t.Fatalf("Authorize 失败: %v", err)
	}
	if !strings.Contains(seenAuthURL, "code_challenge_method=S256") {
		t.Fatalf("授权地址缺 PKCE: %s", seenAuthURL)
	}
	if !strings.Contains(seenAuthURL, "resource=") {
		t.Fatalf("授权地址缺 RFC 8707 的 resource 参数: %s", seenAuthURL)
	}
	if res.Tokens.AccessToken != "tok-1" || res.Tokens.RefreshToken != "rt-1" {
		t.Fatalf("token 不对: %+v", res.Tokens)
	}
	if res.Tokens.ClientID != "test-client" {
		t.Fatalf("client_id 应来自 DCR: %q", res.Tokens.ClientID)
	}
	// 落盘可再读回
	back, err := LoadOAuthTokens("fake")
	if err != nil {
		t.Fatalf("token 未落盘: %v", err)
	}
	if back.AccessToken != "tok-1" {
		t.Fatalf("落盘内容不对: %+v", back)
	}
	// 授权后能正常握手
	tr := NewHTTPTransport(f.srv.URL+"/mcp", 5*time.Second)
	ts, err := NewOAuthTokenSource("fake")
	if err != nil {
		t.Fatalf("NewOAuthTokenSource: %v", err)
	}
	tr.SetTokenSource(ts)
	client := NewClient("fake", "mizar", "test")
	if err := client.Initialize(context.Background(), tr); err != nil {
		t.Fatalf("带 token 握手应成功: %v", err)
	}
}

// TestTokenSourceRefreshesWhenExpired access_token 过期时 Token() 应自动 refresh。
func TestTokenSourceRefreshesWhenExpired(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MIZAR_OAUTH_DIR", dir)
	f := newFakeOAuthServer(t)

	if _, err := SaveOAuthTokens(&OAuthTokens{
		Server:        "fake",
		TokenEndpoint: f.srv.URL + "/mcp/oauth/token",
		ClientID:      "test-client",
		AccessToken:   "tok-1",
		RefreshToken:  "rt-1",
		ExpiresAt:     time.Now().Add(-time.Minute), // 已过期
	}); err != nil {
		t.Fatalf("SaveOAuthTokens: %v", err)
	}
	ts, err := NewOAuthTokenSource("fake")
	if err != nil {
		t.Fatalf("NewOAuthTokenSource: %v", err)
	}
	tok, err := ts.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "tok-2" {
		t.Fatalf("过期后应刷新到 tok-2，实际 %q", tok)
	}
	if got := f.refreshSeen.Load(); got != "rt-1" {
		t.Fatalf("刷新应带上旧 refresh_token，实际 %v", got)
	}
	// 刷新后轮换的新 refresh_token 要写回
	back, err := LoadOAuthTokens("fake")
	if err != nil {
		t.Fatalf("LoadOAuthTokens: %v", err)
	}
	if back.RefreshToken != "rt-2" {
		t.Fatalf("refresh_token 应轮换为 rt-2，实际 %q", back.RefreshToken)
	}
}

// TestHTTPTransportRetriesAfter401Refresh 服务端不认当前 token 时，
// 传输层应刷新一次并自动重试，而不是直接把 401 抛给用户。
func TestHTTPTransportRetriesAfter401Refresh(t *testing.T) {
	t.Setenv("MIZAR_OAUTH_DIR", t.TempDir())
	f := newFakeOAuthServer(t)
	f.acceptToken.Store("tok-2") // 服务端只认刷新后的新 token

	if _, err := SaveOAuthTokens(&OAuthTokens{
		Server:        "fake",
		TokenEndpoint: f.srv.URL + "/mcp/oauth/token",
		ClientID:      "test-client",
		AccessToken:   "tok-1",                   // 本地认为有效
		RefreshToken:  "rt-1",                    //
		ExpiresAt:     time.Now().Add(time.Hour), // 未过期 → 不会提前刷新
	}); err != nil {
		t.Fatalf("SaveOAuthTokens: %v", err)
	}
	ts, err := NewOAuthTokenSource("fake")
	if err != nil {
		t.Fatalf("NewOAuthTokenSource: %v", err)
	}
	tr := NewHTTPTransport(f.srv.URL+"/mcp", 5*time.Second)
	tr.SetTokenSource(ts)
	client := NewClient("fake", "mizar", "test")
	if err := client.Initialize(context.Background(), tr); err != nil {
		t.Fatalf("401 后应自动刷新并重试成功，实际: %v", err)
	}
	if n := f.tokenCalls.Load(); n < 1 {
		t.Fatalf("应调用过 token 端点刷新，实际 %d 次", n)
	}
}

// TestNoTokenSourceKeepsAuthError 没配 OAuth 时行为不变：401 → AuthError 带线索。
func TestNoTokenSourceKeepsAuthError(t *testing.T) {
	f := newFakeOAuthServer(t)
	f.mcp401NoMetadata = false
	tr := NewHTTPTransport(f.srv.URL+"/mcp", 5*time.Second)
	client := NewClient("fake", "mizar", "test")
	err := client.Initialize(context.Background(), tr)
	if err == nil {
		t.Fatal("应返回 401 错误")
	}
	var ae *AuthError
	if !asAuthError(err, &ae) {
		t.Fatalf("应为 AuthError，实际 %T: %v", err, err)
	}
	if ae.AuthURL() == "" {
		t.Fatalf("应从 WWW-Authenticate 提取到元数据地址，实际 %+v", ae)
	}
}

func asAuthError(err error, target **AuthError) bool {
	for err != nil {
		if ae, ok := err.(*AuthError); ok {
			*target = ae
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// TestManualAuthorizationFlow 手动模式：Prepare 给出授权地址并落盘 PKCE，
// 用户在浏览器里拿到 code 后由 Complete 换 token。
func TestManualAuthorizationFlow(t *testing.T) {
	t.Setenv("MIZAR_OAUTH_DIR", t.TempDir())
	f := newFakeOAuthServer(t)
	f.mcp401NoMetadata = true

	prep, err := PrepareAuthorization(context.Background(), AuthFlow{
		Server:      "fake",
		ResourceURL: f.srv.URL + "/mcp",
		RedirectURI: "http://127.0.0.1:14550/callback",
	})
	if err != nil {
		t.Fatalf("PrepareAuthorization: %v", err)
	}
	if prep.Verifier == "" || prep.State == "" || prep.ClientID == "" {
		t.Fatalf("prep 字段不完整: %+v", prep)
	}
	if _, err := prep.Save(); err != nil {
		t.Fatalf("prep.Save: %v", err)
	}
	// 重新读回（模拟另一个进程）
	back, err := LoadPendingAuth("fake")
	if err != nil {
		t.Fatalf("LoadPendingAuth: %v", err)
	}
	if back.Verifier != prep.Verifier {
		t.Fatalf("verifier 没持久化住: %q vs %q", back.Verifier, prep.Verifier)
	}

	// 模拟用户在浏览器里走完授权页：不跟随跳转，只取 Location 里的 code。
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := noFollow.Get(prep.AuthURL)
	if err != nil {
		t.Fatalf("请求授权地址失败: %v", err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if loc == "" {
		t.Fatalf("授权端点没有回跳 Location（status=%d）", resp.StatusCode)
	}
	// 用户把整段回调 URL 粘回来
	if got := ExtractAuthCode(loc); got != "the-code" {
		t.Fatalf("从回调 URL 提取 code 失败: %q → %q", loc, got)
	}
	res, err := CompleteAuthorization(context.Background(), back, loc)
	if err != nil {
		t.Fatalf("CompleteAuthorization: %v", err)
	}
	if res.Tokens.AccessToken != "tok-1" {
		t.Fatalf("token 不对: %+v", res.Tokens)
	}
	// 完成后 pending 应被清理
	if _, err := LoadPendingAuth("fake"); err == nil {
		t.Fatal("Complete 之后 pending 文件应已删除")
	}
}

// TestExtractAuthCode 支持裸 code / 完整 URL / query 片段三种粘贴形态。
func TestExtractAuthCode(t *testing.T) {
	cases := []struct{ in, want string }{
		{"abc123", "abc123"},
		{"  'abc123' ", "abc123"},
		{"http://127.0.0.1:14550/callback?code=xyz&state=s1", "xyz"},
		{"http://127.0.0.1:1/calQ?error=unsupported_response_type", ""},
		{"code=xyz&state=s1", "xyz"},
		{"", ""},
	}
	for _, c := range cases {
		if got := ExtractAuthCode(c.in); got != c.want {
			t.Errorf("ExtractAuthCode(%q)=%q want %q", c.in, got, c.want)
		}
	}
	if got := ExtractAuthState("http://127.0.0.1:14550/callback?code=xyz&state=s1"); got != "s1" {
		t.Errorf("ExtractAuthState=%q want s1", got)
	}
}

// TestPendingAuthExpiry 超过 TTL 的 pending 应被拒绝并提示重跑。
func TestPendingAuthExpiry(t *testing.T) {
	t.Setenv("MIZAR_OAUTH_DIR", t.TempDir())
	p := &AuthPrep{Server: "fake", Verifier: "v", State: "s", CreatedAt: time.Now().Add(-2 * pendingAuthTTL)}
	if _, err := p.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := LoadPendingAuth("fake"); err == nil {
		t.Fatal("过期的 pending 应报错")
	} else if !strings.Contains(err.Error(), "--manual") {
		t.Fatalf("错误信息应提示重跑 --manual，实际: %v", err)
	}
}

// TestClientIDReuseRequiresSameRedirectURI 动态注册的 client 绑定 redirect_uri，
// 回调地址变了必须重新注册，否则授权必然失败。
func TestClientIDReuseRequiresSameRedirectURI(t *testing.T) {
	t.Setenv("MIZAR_OAUTH_DIR", t.TempDir())
	f := newFakeOAuthServer(t)
	f.mcp401NoMetadata = true
	ctx := context.Background()

	if _, err := SaveOAuthTokens(&OAuthTokens{
		Server:        "fake",
		TokenEndpoint: f.srv.URL + "/mcp/oauth/token",
		ClientID:      "old-client",
		RedirectURI:   "http://localhost:14550/callback",
		AccessToken:   "tok-1",
		ExpiresAt:     time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveOAuthTokens: %v", err)
	}

	// 回调地址一致 → 复用
	p1, err := PrepareAuthorization(ctx, AuthFlow{
		Server: "fake", ResourceURL: f.srv.URL + "/mcp",
		RedirectURI: "http://localhost:14550/callback",
	})
	if err != nil {
		t.Fatalf("PrepareAuthorization: %v", err)
	}
	if p1.ClientID != "old-client" {
		t.Fatalf("redirect_uri 一致时应复用 client_id，实际 %q", p1.ClientID)
	}

	// 回调地址变了 → 重新注册
	p2, err := PrepareAuthorization(ctx, AuthFlow{
		Server: "fake", ResourceURL: f.srv.URL + "/mcp",
		RedirectURI: "http://127.0.0.1:45057/callback",
	})
	if err != nil {
		t.Fatalf("PrepareAuthorization: %v", err)
	}
	if p2.ClientID == "old-client" {
		t.Fatal("redirect_uri 变化后不应复用旧 client_id（会绑定失败）")
	}
	if p2.ClientID != "test-client" {
		t.Fatalf("应走动态注册拿到新 client_id，实际 %q", p2.ClientID)
	}
}
