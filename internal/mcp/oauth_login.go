package mcp

// 交互式 OAuth 授权流程（授权码 + PKCE）：由 `/mcp auth <name>` 显式触发。
//
// 为什么不放在 mcp_call 里自动做：授权需要用户本人去浏览器点，mcp_call 若在这里
// 挂着等回调，整个工具调用（以及 agent 的主循环）会被卡住数分钟。显式命令更可控：
// 用户看得见「请打开这个地址」，授权完成后 token 落盘，之后 mcp_call 全程无感。

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// AuthFlow 交互式授权参数。
type AuthFlow struct {
	// Server MCP server 名（token 落盘文件名，也是给用户的提示标识）。
	Server string
	// ResourceURL MCP 端点的完整 URL（如 http://host:port/mcp）。
	ResourceURL string
	// ClientID 已知的客户端 ID；留空则复用已保存的，仍没有就走动态注册。
	ClientID string
	// ClientSecret 机密客户端才需要（多数 MCP server 是公共客户端）。
	ClientSecret string
	// Scopes 申请的权限范围；留空则不显式传 scope。
	Scopes []string
	// ClientName 动态注册时展示的名字。
	ClientName string
	// ListenAddr 本地回调监听地址，默认 127.0.0.1:0（随机端口）。
	ListenAddr string
	// Timeout 等待用户完成授权的上限，默认 5 分钟。
	Timeout time.Duration
	// OnAuthURL 必填：拿到授权地址后交给用户（打印/打开浏览器）。
	OnAuthURL func(authURL string)
	// HTTPClient 可注入的 HTTP 客户端（测试用）。
	HTTPClient *http.Client
}

// AuthResult 授权结果（含排障信息）。
type AuthResult struct {
	Tokens        *OAuthTokens
	ResourceMeta  string // 命中的资源元数据地址
	Issuer        string
	RedirectURI   string
	TokenFilePath string
}

const defaultAuthTimeout = 5 * time.Minute

// Authorize 跑完整授权流程：发现 → 注册 → PKCE 授权 → 换 token → 落盘。
func Authorize(ctx context.Context, f AuthFlow) (*AuthResult, error) {
	if strings.TrimSpace(f.Server) == "" {
		return nil, fmt.Errorf("Authorize: server 名不能为空")
	}
	if strings.TrimSpace(f.ResourceURL) == "" {
		return nil, fmt.Errorf("Authorize: resourceURL 不能为空")
	}
	if f.OnAuthURL == nil {
		return nil, fmt.Errorf("Authorize: OnAuthURL 不能为空（需要把授权地址交给用户）")
	}
	hc := f.HTTPClient
	if hc == nil {
		hc = defaultOAuthClient()
	}
	clientName := f.ClientName
	if clientName == "" {
		clientName = "Mizar"
	}
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = defaultAuthTimeout
	}

	// 1) 发现：先探 401 线索，再走 RFC 9728 有序 fallback 取资源元数据。
	challenge := ProbeAuthChallenge(ctx, f.ResourceURL, hc)
	prm, prmURL, err := DiscoverResource(ctx, f.ResourceURL, challenge, hc)
	if err != nil {
		return nil, err
	}
	issuer := prm.AuthorizationServers[0]
	asMeta, err := DiscoverAuthServer(ctx, issuer, hc)
	if err != nil {
		return nil, err
	}

	// 2) 起本地回调 server（授权码回跳到这里）。
	listenAddr := f.ListenAddr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("启动本地回调服务 %s: %w", listenAddr, err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	// 3) client_id：显式配置 > 上次授权保存的 > 动态注册。
	clientID, clientSecret, authMethod := f.ClientID, f.ClientSecret, "none"
	if clientID == "" && asMeta.RegistrationEndpoint != "" {
		if old, lerr := LoadOAuthTokens(f.Server); lerr == nil && old.ClientID != "" &&
			old.TokenEndpoint == asMeta.TokenEndpoint {
			clientID, clientSecret, authMethod = old.ClientID, old.ClientSecret, old.TokenEndpointAuthMethod
		}
	}
	if clientID == "" {
		clientID, clientSecret, authMethod, err = RegisterClient(ctx, asMeta.RegistrationEndpoint, clientName, redirectURI, f.Scopes, hc)
		if err != nil {
			return nil, err
		}
	}
	if clientSecret != "" && authMethod == "" {
		authMethod = "client_secret_post"
	}

	// 4) PKCE + state。
	verifier, err := newCodeVerifier()
	if err != nil {
		return nil, err
	}
	state, err := newState()
	if err != nil {
		return nil, err
	}

	authURL, err := buildAuthorizeURL(asMeta.AuthorizationEndpoint, url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {codeChallengeS256(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}, prm.Resource, f.Scopes)
	if err != nil {
		return nil, err
	}

	// 5) 等回调。
	resCh := make(chan callbackResult, 1)
	srv := &http.Server{Handler: callbackHandler(resCh)}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	f.OnAuthURL(authURL)

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cb callbackResult
	select {
	case cb = <-resCh:
	case <-waitCtx.Done():
		return nil, fmt.Errorf("等待授权回调超时（%s）：没收到 %s 的回跳请求。可能是授权页未完成、或回调端口被拦", timeout, redirectURI)
	}
	if cb.errMsg != "" {
		return nil, fmt.Errorf("授权被拒绝或失败: %s", cb.errMsg)
	}
	if cb.state != state {
		return nil, fmt.Errorf("授权回调 state 不匹配（防 CSRF 校验失败）")
	}
	if cb.code == "" {
		return nil, fmt.Errorf("授权回调未带 code")
	}

	// 6) 换 token 并落盘。
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", cb.code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	tr, err := postTokenForm(ctx, hc, asMeta.TokenEndpoint, form)
	if err != nil {
		return nil, fmt.Errorf("用授权码换 token 失败: %w", err)
	}
	tokens := &OAuthTokens{
		Server:                  f.Server,
		Resource:                prm.Resource,
		Issuer:                  asMeta.Issuer,
		AuthorizationEndpoint:   asMeta.AuthorizationEndpoint,
		TokenEndpoint:           asMeta.TokenEndpoint,
		RegistrationEndpoint:    asMeta.RegistrationEndpoint,
		ClientID:                clientID,
		ClientSecret:            clientSecret,
		TokenEndpointAuthMethod: authMethod,
		Scopes:                  f.Scopes,
		AccessToken:             tr.AccessToken,
		RefreshToken:            tr.RefreshToken,
		TokenType:               tr.TokenType,
		ExpiresAt:               expiryFromNow(tr.ExpiresIn),
	}
	path, err := SaveOAuthTokens(tokens)
	if err != nil {
		return nil, fmt.Errorf("token 换到了但落盘失败: %w", err)
	}
	return &AuthResult{
		Tokens:        tokens,
		ResourceMeta:  prmURL,
		Issuer:        asMeta.Issuer,
		RedirectURI:   redirectURI,
		TokenFilePath: path,
	}, nil
}

// buildAuthorizeURL 拼授权地址（保留已有 query，便于服务端带私有参数）。
func buildAuthorizeURL(endpoint string, params url.Values, resource string, scopes []string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("authorization_endpoint 非法: %w", err)
	}
	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			q.Set(k, v)
		}
	}
	// RFC 8707：MCP 规范建议带上目标资源，限制 token 的受众。
	if resource != "" {
		q.Set("resource", resource)
	}
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// callbackResult 本地回调收到的一次请求结果。
type callbackResult struct {
	code   string
	state  string
	errMsg string
}

// callbackHandler 只处理一次授权回调：收到结果后立即回一个可关闭的提示页。
func callbackHandler(resCh chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		res := callbackResult{code: q.Get("code"), state: q.Get("state")}
		if e := q.Get("error"); e != "" {
			res.errMsg = e
			if d := q.Get("error_description"); d != "" {
				res.errMsg += ": " + d
			}
		}
		select {
		case resCh <- res:
		default: // 已有结果（用户刷新了回调页），忽略后续。
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		msg := "授权完成，可以关闭此页面回到 Mizar。"
		if res.errMsg != "" {
			msg = "授权失败：" + res.errMsg + "，可以关闭此页面回到 Mizar 查看详情。"
		}
		_, _ = w.Write([]byte("<!doctype html><meta charset=\"utf-8\"><title>Mizar MCP 授权</title>" +
			"<body style=\"font-family:system-ui;max-width:36rem;margin:4rem auto;line-height:1.7\">" +
			"<h2>Mizar MCP 授权</h2><p>" + msg + "</p></body>"))
	})
	return mux
}
