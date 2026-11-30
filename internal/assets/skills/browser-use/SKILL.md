---
name: browser-use
description: Use when 需要操作真实网页（打开/点击/填表/读正文/截图/端到端 UI 验证）——驱动客户机已有的 Chrome/Chromium/Edge/Brave（Firefox 不支持）。
---

# 浏览器自动化（browser_use）

配套插件 `browser_use.ts`（内置，首次运行自动释放到 `~/.mizar/extensions/`）提供单个工具
`browser_use`，底层是 Mizar 内置的**零依赖 CDP 客户端**（`internal/engine/browserbridge.go`），
直接驱动**客户机已安装的**浏览器，**不下载 Chromium 内核**。

## 何时用

- 需要访问真实网页（含 JS 渲染、需登录后操作、有交互）。
- 做端到端 UI 验证（点击 → 看结果 → 截图确认）。
- 纯静态抓取优先用 `http_get`（更快更省；浏览器启动有开销）。

## 前提：浏览器

自动发现顺序：Chrome → Chromium → Edge → Brave。
（**Firefox 不支持**——它用 WebDriver BiDi，与本插件依赖的 CDP 不兼容，选择时会明确报错。）
- Linux：`google-chrome` / `chromium` / `microsoft-edge` / `brave-browser` / `firefox`（PATH 或常见路径）
- macOS：`/Applications/*.app` 下对应浏览器
- Windows：`Program Files` / `Program Files (x86)` / `LOCALAPPDATA` 下对应 exe

找不到时工具会明确报错，请让用户装一个，或用 `executable` 参数直接给路径。
若用户已用 `--remote-debugging-port=9222` 启动浏览器，可 `{"action":"open","attachPort":9222}`
接管（只操作标签页，不杀进程）。

## 用法（单工具，按 action 分发）

会话自动保存：第一次 `open`（或直接 `goto`，会隐式 headless open）之后，后续动作无需传 sessionId。

```jsonc
{"action":"open","headless":true}                 // 启动（可选 browser/executable/width/height/attachPort）
{"action":"goto","url":"https://example.com"}     // 打开并等待加载
{"action":"snapshot"}                             // 页面摘要 {url,title,text,links,fields}
{"action":"text","selector":"main"}               // 只要正文
{"action":"click","selector":"#submit"}           // CSS 选择器
{"action":"click","selector":"text=登录"}         // 按可见文字点（最短匹配）
{"action":"type","selector":"#q","text":"关键词","submit":true}
{"action":"eval","expr":"document.title"}         // 执行 JS，字符串返回原文
{"action":"wait","selector":".result","timeoutMs":15000}
{"action":"screenshot","path":"/tmp/a.png","fullPage":true}
{"action":"tabs"} / {"action":"new_tab","url":"..."}
{"action":"close"}
```

## 推荐流程（少走弯路）

1. `goto` 目标页 → 2. `snapshot` 看结构（拿 selector / 链接 / 表单）→ 3. `click`/`type` 操作
→ 4. `wait` 等结果出现 → 5. `snapshot` 或 `screenshot` 验证。

## 坑

- headless 下部分站点有反爬/需登录，必要时 `{"action":"open","headless":false}` 走有头模式。
- 页面导航后旧 selector 可能失效，重新 `snapshot`。
- root/容器里已自动加 `--no-sandbox`；普通用户若内核退出，检查是否有沙箱/权限问题。
- 截图路径父目录会自动创建；页面密码框的值在 snapshot 中打码为 `***`。
- 出错提示「浏览器已崩溃」时可再 `{"action":"open"}` 重开一个干净会话。
