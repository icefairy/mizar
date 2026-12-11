package mcp

// 本文件实现 MCP 客户端侧的 OAuth 2.1（授权码 + PKCE）能力：
//
//	401 线索 → RFC 9728 资源元数据（有序 fallback）→ RFC 8414 授权服务器元数据
//	→ 动态客户端注册 (DCR) → PKCE S256 授权 → 换 token → 落盘 → 过期自动 refresh
//
// 为什么需要：MCP 规范把 HTTP 服务端的鉴权推荐为 OAuth，但「拿 token」这一步
// 需要用户本人点一次授权。此前 mcp.json 只能写死静态 headers，等于要求用户每
// 到 access_token 过期就人工换一次并改配置；ONES 这类 24h 过期的服务根本没法用。
//
// 设计取舍：
//   - 不引入第三方 OAuth 库，标准库够用（go.mod 不变）；
//   - token 刷新放在传输层（请求前 + 401 后各一次），业务调用方无感知；
//   - 交互式授权不放在 mcp_call 里（否则工具调用要挂着等用户在浏览器点），
//     而是显式命令 `/mcp auth <name>` 触发，见 oauth_login.go。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrOAuthNotAuthorized 尚未完成 OAuth 授权（没有 token 文件）。
var ErrOAuthNotAuthorized = errors.New("尚未完成 OAuth 授权")

// ProtocolVersion 等常量在 mcp.go 中定义，此处复用。

// ---------------------------------------------------------------------------
// 元数据发现
// ---------------------------------------------------------------------------

// ProtectedResourceMeta RFC 9728 资源元数据。
type ProtectedResourceMeta struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// AuthServerMeta RFC 8414 授权服务器元数据（只取用得到的字段）。
type AuthServerMeta struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

// ResourceMetadataURLs 按 MCP 规范（2025-06-18）的有序 fallback 规则列出候选地址。
//
// 顺序很重要，且两条都要实现：规范先试「{origin}/.well-known/oauth-protected-resource{path}」，
// 再试「{origin}/.well-known/oauth-protected-resource」。
// 实测 ONES 只有第一条返回 200、第二条 404 —— 少实现一条就会误判成「服务端不支持 OAuth」。
func ResourceMetadataURLs(resourceURL string) []string {
	u, err := url.Parse(resourceURL)
	if err != nil || u.Host == "" {
		return nil
	}
	origin := u.Scheme + "://" + u.Host
	p := strings.TrimSuffix(u.EscapedPath(), "/")
	var out []string
	if p != "" {
		out = append(out, origin+"/.well-known/oauth-protected-resource"+p)
	}
	out = append(out, origin+"/.well-known/oauth-protected-resource")
	// 规范附录的替代写法：直接在资源 URL 后追加。
	if base := strings.TrimSuffix(resourceURL, "/"); base != "" {
		out = append(out, base+"/.well-known/oauth-protected-resource")
	}
	return dedupeStrings(out)
}

// AuthServerMetadataURLs 列出授权服务器元数据候选地址（RFC 8414 与 OIDC 两种命名）。
func AuthServerMetadataURLs(issuer string) []string {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return nil
	}
	origin := u.Scheme + "://" + u.Host
	p := strings.TrimSuffix(u.EscapedPath(), "/")
	base := strings.TrimSuffix(issuer, "/")
	var out []string
	if p != "" {
		out = append(out, origin+"/.well-known/oauth-authorization-server"+p)
	}
	out = append(out, base+"/.well-known/oauth-authorization-server")
	if p != "" {
		out = append(out, origin+"/.well-known/openid-configuration"+p)
	}
	out = append(out, base+"/.well-known/openid-configuration")
	return dedupeStrings(out)
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// DiscoverResource 取 RFC 9728 资源元数据。
// challenge 为 401 的 WWW-Authenticate 头（可空）：里面若带 resource_metadata="..."
// 就优先用它，否则按有序 fallback 逐个试。返回命中的地址便于排障。
func DiscoverResource(ctx context.Context, resourceURL, challenge string, hc *http.Client) (*ProtectedResourceMeta, string, error) {
	if hc == nil {
		hc = defaultOAuthClient()
	}
	candidates := []string{}
	if u := challengeParam(challenge, "resource_metadata"); u != "" {
		candidates = append(candidates, u)
	}
	candidates = append(candidates, ResourceMetadataURLs(resourceURL)...)

	var firstErr error
	for _, cu := range candidates {
		var meta ProtectedResourceMeta
		if err := getJSON(ctx, hc, cu, &meta); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", cu, err)
			}
			continue
		}
		if len(meta.AuthorizationServers) == 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: 元数据缺少 authorization_servers", cu)
			}
			continue
		}
		if meta.Resource == "" {
			meta.Resource = resourceURL
		}
		return &meta, cu, nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("没有可用的资源元数据地址")
	}
	return nil, "", fmt.Errorf("获取资源元数据失败（%s）: %w", resourceURL, firstErr)
}

// DiscoverAuthServer 取 RFC 8414 授权服务器元数据。
func DiscoverAuthServer(ctx context.Context, issuer string, hc *http.Client) (*AuthServerMeta, error) {
	if hc == nil {
		hc = defaultOAuthClient()
	}
	var firstErr error
	for _, cu := range AuthServerMetadataURLs(issuer) {
		var meta AuthServerMeta
		if err := getJSON(ctx, hc, cu, &meta); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", cu, err)
			}
			continue
		}
		if meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: 缺少 authorization_endpoint / token_endpoint", cu)
			}
			continue
		}
		if meta.Issuer == "" {
			meta.Issuer = issuer
		}
		return &meta, nil
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("没有可用的授权服务器元数据地址")
	}
	return nil, fmt.Errorf("获取授权服务器元数据失败（%s）: %w", issuer, firstErr)
}

// ProbeAuthChallenge 向 MCP 端点发一个 initialize 探测 401 的 WWW-Authenticate 头。
// 探测失败不算错：没有线索时 DiscoverResource 会走 fallback。
func ProbeAuthChallenge(ctx context.Context, resourceURL string, hc *http.Client) string {
	if hc == nil {
		hc = defaultOAuthClient()
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{}}`, MethodInitialize)
	req, err := http.NewRequestWithContext(ctx, "POST", resourceURL, strings.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.Header.Get("WWW-Authenticate")
	}
	return ""
}

// challengeParam 从 WWW-Authenticate 头里取某个参数的裸值（去引号）。
func challengeParam(challenge, key string) string {
	if challenge == "" || key == "" {
		return ""
	}
	lower := strings.ToLower(challenge)
	k := strings.ToLower(key)
	idx := 0
	for {
		i := strings.Index(lower[idx:], k)
		if i < 0 {
			return ""
		}
		i += idx
		rest := strings.TrimLeft(challenge[i+len(k):], " \t")
		// 必须紧跟 '='，且前面是分隔符（避免 resource_metadata 命中 other_resource_metadata）
		if strings.HasPrefix(rest, "=") && (i == 0 || !isIdentChar(challenge[i-1])) {
			v := strings.TrimLeft(rest[1:], " \t")
			if strings.HasPrefix(v, `"`) {
				if j := strings.Index(v[1:], `"`); j >= 0 {
					return v[1 : 1+j]
				}
				return strings.TrimPrefix(v, `"`)
			}
			j := strings.IndexAny(v, ", \t")
			if j < 0 {
				return v
			}
			return v[:j]
		}
		idx = i + len(k)
	}
}

func isIdentChar(b byte) bool {
	return b == '-' || b == '_' || b == '.' ||
		(b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ---------------------------------------------------------------------------
// 动态客户端注册 (RFC 7591)
// ---------------------------------------------------------------------------

// RegisterClient 走 DCR 拿 client_id（公共客户端，token_endpoint_auth_method=none）。
func RegisterClient(ctx context.Context, regEndpoint, clientName, redirectURI string, scopes []string, hc *http.Client) (clientID, clientSecret, authMethod string, err error) {
	if hc == nil {
		hc = defaultOAuthClient()
	}
	if regEndpoint == "" {
		return "", "", "", fmt.Errorf("授权服务器未提供 registration_endpoint，请在该 server 的 mcp.json 里手工填写 oauth.client_id")
	}
	payload := map[string]any{
		"client_name":                clientName,
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if len(scopes) > 0 {
		payload["scope"] = strings.Join(scopes, " ")
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, "POST", regEndpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("动态客户端注册: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", "", fmt.Errorf("动态客户端注册失败: http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var out struct {
		ClientID                string `json:"client_id"`
		ClientSecret            string `json:"client_secret"`
		TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", "", fmt.Errorf("解析注册响应: %w (body: %s)", err, truncate(string(raw), 200))
	}
	if out.ClientID == "" {
		return "", "", "", fmt.Errorf("注册响应缺少 client_id")
	}
	if out.TokenEndpointAuthMethod == "" {
		out.TokenEndpointAuthMethod = "none"
	}
	return out.ClientID, out.ClientSecret, out.TokenEndpointAuthMethod, nil
}

// ---------------------------------------------------------------------------
// PKCE
// ---------------------------------------------------------------------------

// newCodeVerifier 生成 PKCE code_verifier（RFC 7636：43~128 个 base64url 字符）。
func newCodeVerifier() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// codeChallengeS256 计算 code_challenge = base64url(sha256(verifier))。
func codeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// newState 生成授权请求的 state（防 CSRF）。
func newState() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// token 响应与持久化
// ---------------------------------------------------------------------------

// tokenResponse OAuth token 端点响应。
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// OAuthTokens 落盘的授权状态（每 server 一份）。
type OAuthTokens struct {
	Server                  string   `json:"server"`
	Resource                string   `json:"resource"`
	Issuer                  string   `json:"issuer"`
	AuthorizationEndpoint   string   `json:"authorization_endpoint"`
	TokenEndpoint           string   `json:"token_endpoint"`
	RegistrationEndpoint    string   `json:"registration_endpoint"`
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	Scopes                  []string `json:"scopes,omitempty"`
	AccessToken             string   `json:"access_token"`
	RefreshToken            string   `json:"refresh_token,omitempty"`
	TokenType               string   `json:"token_type,omitempty"`
	// RedirectURI 动态注册时提交的回调地址。DCR 出来的 client 通常绑定这个地址，
	// 端口变了就必须重新注册，否则授权必然失败——复用时据此校验。
	RedirectURI string    `json:"redirect_uri,omitempty"`
	ExpiresAt   time.Time `json:"expires_at,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// OAuthTokenDir token 落盘目录（~/.mizar/mcp_oauth）。
func OAuthTokenDir() string {
	if d := strings.TrimSpace(os.Getenv("MIZAR_OAUTH_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".mizar", "mcp_oauth")
	}
	return filepath.Join(home, ".mizar", "mcp_oauth")
}

// OAuthTokenPath 某 server 的 token 文件路径。
func OAuthTokenPath(server string) string {
	safe := sanitizeFileName(server)
	return filepath.Join(OAuthTokenDir(), safe+".json")
}

func sanitizeFileName(s string) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	if sb.Len() == 0 {
		return "default"
	}
	return sb.String()
}

// LoadOAuthTokens 读取某 server 的 token；文件不存在返回 os.ErrNotExist。
func LoadOAuthTokens(server string) (*OAuthTokens, error) {
	path := OAuthTokenPath(server)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var t OAuthTokens
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	if t.Server == "" {
		t.Server = server
	}
	return &t, nil
}

// SaveOAuthTokens 写入某 server 的 token（0600）。
func SaveOAuthTokens(t *OAuthTokens) (string, error) {
	if t == nil || t.Server == "" {
		return "", fmt.Errorf("SaveOAuthTokens: server 不能为空")
	}
	path := OAuthTokenPath(t.Server)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return path, fmt.Errorf("mkdir: %w", err)
	}
	t.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return path, err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return path, err
	}
	return path, nil
}

// DeleteOAuthTokens 删除某 server 的 token（撤销本地授权状态）。
func DeleteOAuthTokens(server string) error {
	err := os.Remove(OAuthTokenPath(server))
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------------------
// token 源：为 HTTP 传输提供 access_token，过期自动 refresh
// ---------------------------------------------------------------------------

// OAuthTokenSource 实现 TokenSource：请求前给 token，过期自动用 refresh_token 续期。
type OAuthTokenSource struct {
	Server string

	mu     sync.Mutex
	tokens *OAuthTokens
	hc     *http.Client
}

// NewOAuthTokenSource 加载已授权的 token；未授权返回 ErrOAuthNotAuthorized。
func NewOAuthTokenSource(server string) (*OAuthTokenSource, error) {
	t, err := LoadOAuthTokens(server)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrOAuthNotAuthorized
		}
		return nil, err
	}
	if t.AccessToken == "" && t.RefreshToken == "" {
		return nil, ErrOAuthNotAuthorized
	}
	return &OAuthTokenSource{Server: server, tokens: t, hc: defaultOAuthClient()}, nil
}

// Name 返回所属 server 名（便于错误信息与 /mcp list 使用）。
func (s *OAuthTokenSource) Name() string { return s.Server }

// ExpiresAt 返回当前 access_token 的过期时间（零值表示未知/不限期）。
func (s *OAuthTokenSource) ExpiresAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		return time.Time{}
	}
	return s.tokens.ExpiresAt
}

// tokenRefreshSkew 提前刷新的余量：快过期就主动换，避免请求打到过期瞬间。
const tokenRefreshSkew = 60 * time.Second

// Token 返回可用的 access_token（必要时先刷新）。
func (s *OAuthTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil || (s.tokens.AccessToken == "" && s.tokens.RefreshToken == "") {
		return "", ErrOAuthNotAuthorized
	}
	if s.tokens.AccessToken != "" &&
		(s.tokens.ExpiresAt.IsZero() || time.Now().Before(s.tokens.ExpiresAt.Add(-tokenRefreshSkew))) {
		return s.tokens.AccessToken, nil
	}
	return s.refreshLocked(ctx)
}

// Refresh 强制刷新（传输层收到 401 后调用）。
func (s *OAuthTokenSource) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.refreshLocked(ctx)
	return err
}

// refreshLocked 用 refresh_token 换新的 access_token（调用方须持锁）。
func (s *OAuthTokenSource) refreshLocked(ctx context.Context) (string, error) {
	t := s.tokens
	if t == nil {
		return "", ErrOAuthNotAuthorized
	}
	if t.TokenEndpoint == "" || t.ClientID == "" {
		return "", fmt.Errorf("本地 token 记录不完整（缺 token_endpoint/client_id），请重新执行 /mcp auth %s", s.Server)
	}
	if t.RefreshToken == "" {
		return "", fmt.Errorf("access_token 已过期且没有 refresh_token，请重新执行 /mcp auth %s 完成授权", s.Server)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", t.RefreshToken)
	form.Set("client_id", t.ClientID)
	if t.ClientSecret != "" {
		form.Set("client_secret", t.ClientSecret)
	}
	tr, err := postTokenForm(ctx, s.hc, t.TokenEndpoint, form)
	if err != nil {
		return "", fmt.Errorf("刷新 token 失败（请重新执行 /mcp auth %s）: %w", s.Server, err)
	}
	t.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		t.RefreshToken = tr.RefreshToken // 支持轮换
	}
	if tr.TokenType != "" {
		t.TokenType = tr.TokenType
	} else if t.TokenType == "" {
		t.TokenType = "Bearer"
	}
	t.ExpiresAt = expiryFromNow(tr.ExpiresIn)
	if _, err := SaveOAuthTokens(t); err != nil {
		return "", fmt.Errorf("刷新成功但写回 %s 失败: %w", OAuthTokenPath(s.Server), err)
	}
	return t.AccessToken, nil
}

// expiryFromNow 由 expires_in 推算过期时刻；<=0 返回零值（表示未知/不限期）。
func expiryFromNow(expiresIn int) time.Time {
	if expiresIn <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(expiresIn) * time.Second)
}

// postTokenForm 向 token 端点提交表单并解析响应。
func postTokenForm(ctx context.Context, hc *http.Client, endpoint string, form url.Values) (*tokenResponse, error) {
	if hc == nil {
		hc = defaultOAuthClient()
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var tr tokenResponse
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil, fmt.Errorf("解析 token 响应: %w (body: %s)", err, truncate(string(raw), 200))
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("token 响应缺少 access_token（body: %s）", truncate(string(raw), 200))
	}
	return &tr, nil
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// defaultOAuthClient OAuth 流程用的 HTTP 客户端（发现/注册/换 token 都很快，
// 但授权等待在回调 server 上，不受这里的超时影响）。
func defaultOAuthClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

// getJSON GET 一个 JSON 文档到 out。
func getJSON(ctx context.Context, hc *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("非 JSON 响应: %w", err)
	}
	return nil
}
