package mcp

// 交互式 OAuth 授权流程（授权码 + PKCE）：由 `/mcp auth <name>` 显式触发。
//
// 为什么不放在 mcp_call 里自动做：授权需要用户本人去浏览器点，mcp_call 若在这里
// 挂着等回调，整个工具调用（以及 agent 的主循环）会被卡住数分钟。显式命令更可控：
// 用户看得见「请打开这个地址」，授权完成后 token 落盘，之后 mcp_call 全程无感。
//
// 流程被拆成两半，为了支持「手动授权码」这一兜底路径：
//
//	PrepareAuthorization  → 发现 / client_id / PKCE / 授权地址（不需要等用户）
//	CompleteAuthorization → 拿 code 换 token 并落盘
//
// 服务端授权页不可用时（例如 ONES 的授权页依赖团队下拉等复杂交互，CLI 用户点不
// 动），用户可以用 `--manual` 只做 Prepare，自己在浏览器里想办法拿到 code（控制台
// 调一次接口也行），再用 `--code` 做 Complete。两边通过 pending 文件交接。

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
	// ListenAddr 自动模式下本地回调监听地址，默认 127.0.0.1:0（随机端口）。
	ListenAddr string
	// RedirectURI 手动模式下的回调地址（自动模式由监听端口算出）。留空用默认值。
	RedirectURI string
	// Timeout 自动模式等待用户完成授权的上限，默认 5 分钟。
	Timeout time.Duration
	// OnAuthURL 自动模式必填：拿到授权地址后交给用户（打印/打开浏览器）。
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

// AuthPrep 授权中间状态。自动模式下只在内存里用；手动模式下会落盘，
// 让 `--code` 那一次进程能接着用同一个 PKCE verifier / client_id。
type AuthPrep struct {
	Server        string    `json:"server"`
	ResourceURL   string    `json:"resource_url"`
	Resource      string    `json:"resource"`
	Issuer        string    `json:"issuer"`
	AuthEndpoint  string    `json:"authorization_endpoint"`
	TokenEndpoint string    `json:"token_endpoint"`
	RegEndpoint   string    `json:"registration_endpoint,omitempty"`
	ClientID      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret,omitempty"`
	AuthMethod    string    `json:"token_endpoint_auth_method,omitempty"`
	Scopes        []string  `json:"scopes,omitempty"`
	RedirectURI   string    `json:"redirect_uri"`
	Verifier      string    `json:"code_verifier"`
	State         string    `json:"state"`
	AuthURL       string    `json:"authorize_url"`
	ResourceMeta  string    `json:"resource_metadata_url,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

const (
	defaultAuthTimeout = 5 * time.Minute
	// manualRedirectURI 手动模式默认回调地址：不启本地服务，浏览器跳过去会打不开，
	// 但地址栏里带着 code，用户复制整段粘回 `--code` 即可。
	manualRedirectURI = "http://localhost:14550/callback"
	// pendingAuthTTL pending 文件过期时间（授权码本身寿命通常只有几分钟）。
	pendingAuthTTL = 30 * time.Minute
	// fixedCallbackAddr/URI 自动模式优先用的固定回调端口：与历史注册过的
	// client 保持一致，端口占用时自动退回随机端口。
	fixedCallbackAddr = "localhost:14550"
	fixedCallbackURI  = "http://localhost:14550/callback"
)

// Authorize 跑完整自动授权：发现 → 注册 → PKCE → 本地回调服务 → 换 token → 落盘。
//
// 回调服务监听本地端口（优先 14550 这个固定端口，被占用才用随机端口）：固定端口能
// 复用上次动态注册的 client（DCR 出来的 client 绑定 redirect_uri），少一次注册；
// 随机端口保证永远能起来。授权成功后顺手做一次自检（initialize + tools/list）。
func Authorize(ctx context.Context, f AuthFlow) (*AuthResult, error) {
	if f.OnAuthURL == nil {
		return nil, fmt.Errorf("Authorize: OnAuthURL 不能为空（需要把授权地址交给用户）")
	}
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = defaultAuthTimeout
	}

	ln, redirectURI, err := listenCallback(f.ListenAddr)
	if err != nil {
		return nil, err
	}
	f.RedirectURI = redirectURI

	prep, err := PrepareAuthorization(ctx, f)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	// 先把 PKCE 状态落盘：万一回调没等到，用户还能直接 `/mcp auth <name> --code ...`
	// 救回来，不必从头再走一遍 --manual。
	pendingPath, perr := prep.Save()

	resCh := make(chan callbackResult, 1)
	srv := &http.Server{Handler: callbackHandler(resCh)}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	f.OnAuthURL(prep.AuthURL)

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cb callbackResult
	select {
	case cb = <-resCh:
	case <-waitCtx.Done():
		return nil, fmt.Errorf("等待授权回调超时（%s）：没收到 %s 的回跳请求。\n"+
			"  若浏览器里其实已经点了同意，把它的回调地址（带 code 的那段 URL）粘回来即可：\n"+
			"    /mcp auth %s --code '<粘贴回调URL>'\n"+
			"  （PKCE 状态已保存%s，不必重新走授权）",
			timeout, prep.RedirectURI, f.Server, pendingHint(pendingPath, perr))
	}
	if cb.errMsg != "" {
		return nil, fmt.Errorf("授权被拒绝或失败: %s\n"+
			"  若这是服务端授权页（而非 OAuth 端点）返回的错误，多为其页面交互限制所致；\n"+
			"  可在页面里完成授权后把回调 URL 粘回来：/mcp auth %s --code '<粘贴回调URL>'",
			cb.errMsg, f.Server)
	}
	if cb.state != prep.State {
		return nil, fmt.Errorf("授权回调 state 不匹配（防 CSRF 校验失败）")
	}
	if cb.code == "" {
		return nil, fmt.Errorf("授权回调未带 code")
	}
	return CompleteAuthorization(ctx, prep, cb.code)
}

// listenCallback 起本地回调服务：优先固定端口（便于复用已注册的 redirect_uri），
// 占用则退回随机端口。返回监听器和与之对应的 redirect_uri。
func listenCallback(explicitAddr string) (net.Listener, string, error) {
	if explicitAddr != "" {
		ln, err := net.Listen("tcp", explicitAddr)
		if err != nil {
			return nil, "", fmt.Errorf("启动本地回调服务 %s: %w", explicitAddr, err)
		}
		return ln, redirectURIFor(explicitAddr, ln), nil
	}
	// 先试固定端口：和已注册 client 的 redirect_uri 保持一致，避免重新 DCR。
	if ln, err := net.Listen("tcp", fixedCallbackAddr); err == nil {
		return ln, fixedCallbackURI, nil
	}
	const fallback = "127.0.0.1:0"
	ln, err := net.Listen("tcp", fallback)
	if err != nil {
		return nil, "", fmt.Errorf("启动本地回调服务: %w", err)
	}
	return ln, redirectURIFor(fallback, ln), nil
}

// redirectURIFor 由监听地址推出 redirect_uri（主机名沿用请求的写法）。
func redirectURIFor(addr string, ln net.Listener) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.HasSuffix(addr, ":0") {
		host = "127.0.0.1"
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	return fmt.Sprintf("http://%s:%s/callback", host, portStr)
}

func pendingHint(path string, err error) string {
	if err != nil || path == "" {
		return ""
	}
	return "（" + path + "）"
}

// PrepareAuthorization 只做授权前准备：发现元数据 → 取 client_id → 生成 PKCE → 拼地址。
// 不监听端口、不等待用户，因此可以落盘后由另一个进程/另一次命令接着完成。
func PrepareAuthorization(ctx context.Context, f AuthFlow) (*AuthPrep, error) {
	if strings.TrimSpace(f.Server) == "" {
		return nil, fmt.Errorf("Authorize: server 名不能为空")
	}
	if strings.TrimSpace(f.ResourceURL) == "" {
		return nil, fmt.Errorf("Authorize: resourceURL 不能为空")
	}
	hc := f.HTTPClient
	if hc == nil {
		hc = defaultOAuthClient()
	}
	clientName := f.ClientName
	if clientName == "" {
		clientName = "Mizar"
	}
	redirectURI := strings.TrimSpace(f.RedirectURI)
	if redirectURI == "" {
		redirectURI = manualRedirectURI
	}

	// 1) 发现：先探 401 线索，再走 RFC 9728 有序 fallback 取资源元数据。
	challenge := ProbeAuthChallenge(ctx, f.ResourceURL, hc)
	prm, prmURL, err := DiscoverResource(ctx, f.ResourceURL, challenge, hc)
	if err != nil {
		return nil, err
	}
	if len(prm.AuthorizationServers) == 0 {
		return nil, fmt.Errorf("资源元数据没给出 authorization_servers（%s）", prmURL)
	}
	issuer := prm.AuthorizationServers[0]
	asMeta, err := DiscoverAuthServer(ctx, issuer, hc)
	if err != nil {
		return nil, err
	}
	if asMeta.AuthorizationEndpoint == "" || asMeta.TokenEndpoint == "" {
		return nil, fmt.Errorf("授权服务器元数据缺 authorization_endpoint / token_endpoint（issuer=%s）", issuer)
	}

	// 2) client_id：显式配置 > 上次授权保存的 > 动态注册。
	clientID, clientSecret, authMethod := f.ClientID, f.ClientSecret, "none"
	if clientID == "" {
		if old, lerr := LoadOAuthTokens(f.Server); lerr == nil && old.ClientID != "" &&
			old.TokenEndpoint == asMeta.TokenEndpoint {
			// 只有回调地址与上次注册的一致才复用 client_id：动态注册的 client 通常
			// 绑定固定 redirect_uri，端口一变就会被服务端拒绝，重新注册更省事。
			if old.RedirectURI == "" || old.RedirectURI == redirectURI {
				clientID, clientSecret, authMethod = old.ClientID, old.ClientSecret, old.TokenEndpointAuthMethod
			}
		}
	}
	if clientID == "" {
		if asMeta.RegistrationEndpoint == "" {
			return nil, fmt.Errorf("服务端既没有预置 client_id，也不支持动态注册（registration_endpoint 为空）；" +
				"请在配置里手填 oauth.client_id")
		}
		clientID, clientSecret, authMethod, err = RegisterClient(ctx, asMeta.RegistrationEndpoint, clientName, redirectURI, f.Scopes, hc)
		if err != nil {
			return nil, err
		}
	}
	if clientSecret != "" && (authMethod == "" || authMethod == "none") {
		authMethod = "client_secret_post"
	}

	// 3) PKCE + state。
	verifier, err := newCodeVerifier()
	if err != nil {
		return nil, err
	}
	state, err := newState()
	if err != nil {
		return nil, err
	}
	scopes := f.Scopes
	authURL, err := buildAuthorizeURL(asMeta.AuthorizationEndpoint, url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {codeChallengeS256(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}, prm.Resource, scopes)
	if err != nil {
		return nil, err
	}

	return &AuthPrep{
		Server:        f.Server,
		ResourceURL:   f.ResourceURL,
		Resource:      prm.Resource,
		Issuer:        asMeta.Issuer,
		AuthEndpoint:  asMeta.AuthorizationEndpoint,
		TokenEndpoint: asMeta.TokenEndpoint,
		RegEndpoint:   asMeta.RegistrationEndpoint,
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		AuthMethod:    authMethod,
		Scopes:        scopes,
		RedirectURI:   redirectURI,
		Verifier:      verifier,
		State:         state,
		AuthURL:       authURL,
		ResourceMeta:  prmURL,
		CreatedAt:     time.Now(),
	}, nil
}

// CompleteAuthorization 用授权码换 token 并落盘，同时清理 pending 文件。
func CompleteAuthorization(ctx context.Context, p *AuthPrep, code string) (*AuthResult, error) {
	if p == nil {
		return nil, fmt.Errorf("CompleteAuthorization: prep 不能为空")
	}
	raw := code
	code = ExtractAuthCode(code)
	if code == "" {
		if e := ExtractAuthError(raw); e != "" {
			return nil, fmt.Errorf("粘贴的内容是错误回调而不是授权码：%s\n"+
				"  这类错误通常来自服务端授权页（而非标准 OAuth 端点），多为页面交互限制所致；\n"+
				"  建议改用 /mcp auth %s --manual 走手动模式", e, p.Server)
		}
		return nil, fmt.Errorf("授权码为空（可粘贴回调 URL 或裸 code）")
	}
	hc := defaultOAuthClient()
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", p.RedirectURI)
	if p.ClientID != "" {
		form.Set("client_id", p.ClientID)
	}
	form.Set("code_verifier", p.Verifier)
	if p.ClientSecret != "" {
		form.Set("client_secret", p.ClientSecret)
	}
	tr, err := postTokenForm(ctx, hc, p.TokenEndpoint, form)
	if err != nil {
		return nil, fmt.Errorf("用授权码换 token 失败: %w", err)
	}
	tokens := &OAuthTokens{
		Server:                  p.Server,
		Resource:                p.Resource,
		Issuer:                  p.Issuer,
		AuthorizationEndpoint:   p.AuthEndpoint,
		TokenEndpoint:           p.TokenEndpoint,
		RegistrationEndpoint:    p.RegEndpoint,
		ClientID:                p.ClientID,
		ClientSecret:            p.ClientSecret,
		TokenEndpointAuthMethod: p.AuthMethod,
		Scopes:                  p.Scopes,
		RedirectURI:             p.RedirectURI,
		AccessToken:             tr.AccessToken,
		RefreshToken:            tr.RefreshToken,
		TokenType:               tr.TokenType,
		ExpiresAt:               expiryFromNow(tr.ExpiresIn),
	}
	path, err := SaveOAuthTokens(tokens)
	if err != nil {
		return nil, fmt.Errorf("token 换到了但落盘失败: %w", err)
	}
	_ = DeletePendingAuth(p.Server)
	return &AuthResult{
		Tokens:        tokens,
		ResourceMeta:  p.ResourceMeta,
		Issuer:        p.Issuer,
		RedirectURI:   p.RedirectURI,
		TokenFilePath: path,
	}, nil
}

// ExtractAuthCode 从用户粘贴的内容里提取授权码。
// 支持三种形态：裸 code、完整回调 URL（含 ?code=）、"code=xxx&state=yyy" 形式的 query。
func ExtractAuthCode(input string) string {
	s := strings.TrimSpace(input)
	s = strings.Trim(s, "'\"<>")
	if s == "" {
		return ""
	}
	// 完整 URL：取 query 里的 code
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			if c := u.Query().Get("code"); c != "" {
				return c
			}
			// 是 URL 但没有 code（比如 ?error=unsupported_response_type），不能当 code 用
			return ""
		}
	}
	// 带 code= 的 query 片段
	if strings.Contains(s, "code=") {
		if vs, err := url.ParseQuery(s); err == nil {
			if c := vs.Get("code"); c != "" {
				return c
			}
		}
		// 兜底：手工截取
		if i := strings.Index(s, "code="); i >= 0 {
			rest := s[i+len("code="):]
			if j := strings.IndexAny(rest, "&# \n\t"); j >= 0 {
				rest = rest[:j]
			}
			return rest
		}
	}
	return s
}

// ExtractAuthState 从粘贴内容里提取 state（有就用来做防呆校验）。
func ExtractAuthState(input string) string {
	s := strings.TrimSpace(input)
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			return u.Query().Get("state")
		}
	}
	if strings.Contains(s, "state=") {
		if vs, err := url.ParseQuery(s); err == nil {
			return vs.Get("state")
		}
	}
	return ""
}

// PendingAuthPath 手动模式 pending 文件路径。
func PendingAuthPath(server string) string {
	return filepath.Join(OAuthTokenDir(), sanitizeFileName(server)+".pending.json")
}

// Save 把授权中间状态落盘（0600），供后续 `--code` 复用同一个 PKCE verifier。
func (p *AuthPrep) Save() (string, error) {
	dir := OAuthTokenDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建 OAuth 目录 %s: %w", dir, err)
	}
	path := PendingAuthPath(p.Server)
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", fmt.Errorf("写入 %s: %w", path, err)
	}
	return path, nil
}

// LoadPendingAuth 读取手动模式的 pending 状态。
func LoadPendingAuth(server string) (*AuthPrep, error) {
	path := PendingAuthPath(server)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("没有 %s 的待完成授权记录（%s）；请先执行 /mcp auth %s --manual", server, path, server)
		}
		return nil, err
	}
	var p AuthPrep
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	if !p.CreatedAt.IsZero() && time.Since(p.CreatedAt) > pendingAuthTTL {
		return nil, fmt.Errorf("待完成授权已过期（生成于 %s，超过 %s）；请重新执行 /mcp auth %s --manual",
			p.CreatedAt.Format(time.RFC3339), pendingAuthTTL, server)
	}
	return &p, nil
}

// DeletePendingAuth 删除 pending 文件（不存在时静默）。
func DeletePendingAuth(server string) error {
	err := os.Remove(PendingAuthPath(server))
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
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

// ExtractAuthError 从粘贴的回调内容里提取 error（若有），用于给出可读的失败原因。
func ExtractAuthError(input string) string {
	s := strings.TrimSpace(input)
	s = strings.Trim(s, "'\"<>")
	if s == "" || !strings.Contains(s, "error=") {
		return ""
	}
	vals, err := url.ParseQuery(s)
	if err != nil {
		vals, _ = url.ParseQuery(s[strings.Index(s, "error="):])
	}
	e := vals.Get("error")
	if e == "" {
		return ""
	}
	if d := vals.Get("error_description"); d != "" {
		e += ": " + d
	}
	return e
}

// LatestPendingAuth 返回最近一次留下的 pending 授权状态。
// 用于 `/mcp auth --code <code>` 省略 server 名的场景（用户刚跑完一轮授权，
// 不想再回忆是哪个 server）。
func LatestPendingAuth() (*AuthPrep, error) {
	dir := OAuthTokenDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("没有待完成的授权（读不到 %s: %v）", dir, err)
	}
	var latest *AuthPrep
	suffix := ".pending.json"
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var p AuthPrep
		if err := json.Unmarshal(b, &p); err != nil {
			continue
		}
		if !p.CreatedAt.IsZero() && time.Since(p.CreatedAt) > pendingAuthTTL {
			continue
		}
		if latest == nil || p.CreatedAt.After(latest.CreatedAt) {
			cp := p
			latest = &cp
		}
	}
	if latest == nil {
		return nil, fmt.Errorf("没有未过期的待完成授权；请先执行 /mcp auth <name>")
	}
	return latest, nil
}
