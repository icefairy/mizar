package builtins

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"mizar/internal/plugins"
)

// OpenInBrowser 用系统默认浏览器打开 URL。
// 供工具之外的内置命令（如 /mcp auth 的授权地址）复用同一套打开逻辑。
func OpenInBrowser(u string) error {
	return openInBrowser(u)
}

// toolOpenURL 用系统默认浏览器打开一个 URL。
//
// 为什么需要：遇到 OAuth 授权类场景（MCP server 401、命令行工具打印授权地址、
// 设备码登录等）时，正确做法是把授权地址交给用户本人打开并完成授权，
// 而不是让 agent 去开浏览器自动化替用户登录（既不可靠也可能泄露凭据）。
// 有了本工具，模型拿到地址后可以直接“弹”给用户，一步到位。
func toolOpenURL() plugins.Tool {
	return plugins.Tool{
		Name: "open_url",
		Description: "Open a URL in the user's default browser. Use this when you have an authorization/login URL " +
			"(e.g. OAuth consent or device-code link from an MCP server or CLI) that the USER must open themselves. " +
			"Args: {url: string, print_only?: boolean} — print_only=true only prints the URL without opening.",
		Run: func(args string) (string, error) {
			var p struct {
				URL       string `json:"url"`
				PrintOnly bool   `json:"print_only"`
			}
			if err := json.Unmarshal([]byte(args), &p); err != nil {
				return "", fmt.Errorf("open_url: 参数需为 JSON {url}")
			}
			u := strings.TrimSpace(p.URL)
			if u == "" {
				return "", fmt.Errorf("open_url: url 不能为空")
			}
			parsed, err := url.Parse(u)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				return "", fmt.Errorf("open_url: 仅支持 http/https URL，收到 %q", u)
			}
			if p.PrintOnly {
				return "请在你的浏览器中打开以下地址完成授权：\n" + u, nil
			}
			if err := openInBrowser(u); err != nil {
				// 打不开也不算失败：把地址打出来让用户自己点。
				return "无法自动打开浏览器（" + err.Error() + "），请手动打开：\n" + u, nil
			}
			return "已在默认浏览器打开（若没弹出请手动访问）：\n" + u, nil
		},
	}
}
