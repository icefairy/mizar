# 把 Mizar 当作 HTTP MCP Server 使用

> 适用版本：v0.8.13+ ｜ 端点：`POST /mcp` ｜ 传输：MCP Streamable HTTP（单请求/单响应 JSON）

Mizar 除了作为 MCP **客户端**（`mcp_call` / `/mcp add`）调用外部 server，
也可以反过来作为 MCP **服务端**，把自身已注册的工具（内置 + 插件）暴露给
Claude Desktop、CodeBuddy、Cursor 等 MCP 客户端。

只暴露**工具能力**：`initialize`、`ping`、`tools/list`、`tools/call`。
不提供 resources / prompts / 采样，也不提供 GET SSE 长连接。

---

## 1. 启动

MCP 端点和 OpenAI / JSON-RPC 服务共用 `--serve` 进程：

```bash
mizar --serve --addr :3003 --token your-token \
  --base-url http://127.0.0.1:3002/v1 --model deepseek-flash
```

MCP 地址就是：

```
http://<host>:3003/mcp
```

> **必须设置 `--token`**。MCP 客户端没有 cookie 登录通道，token 是唯一鉴权手段；
> token 为空时 `/mcp` 直接返回 403，避免把 `bash` 等工具无认证暴露到网络。
> 同时建议 `--addr 127.0.0.1:3003` 或加防火墙——这些工具等价于远程命令执行能力。

---

## 2. 客户端配置

通用写法（不同客户端的配置文件名/外层键可能不同，字段含义一致）：

```json
{
  "mcpServers": {
    "mizar": {
      "type": "http",
      "url": "http://127.0.0.1:3003/mcp",
      "headers": {
        "Authorization": "Bearer your-token"
      }
    }
  }
}
```

部分客户端用 `transport: "streamable-http"` 或 `"http"`，或把地址写在 `serverUrl`；
只要最终发出的是：
- `POST /mcp`
- `Content-Type: application/json`
- `Authorization: Bearer your-token`

即可，不需要额外的 SSE 连接。

---

## 3. 手动验证（curl）

```bash
TOKEN=your-token

# 1) 握手
curl -s http://127.0.0.1:3003/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"curl","version":"0"}}}'

# 2) 列工具
curl -s http://127.0.0.1:3003/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'

# 3) 调用工具（arguments 是对象，服务端会序列化成工具需要的 JSON 字符串）
curl -s http://127.0.0.1:3003/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ls","arguments":{"path":"."}}}'
```

`tools/call` 返回：

```json
{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"..."}]}}
```

工具自身执行失败时不是 JSON-RPC error，而是 `result.isError: true`（MCP 规范）：

```json
{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"read: ..."}],"isError":true}}
```

---

## 4. 工具范围与工作目录

- `tools/list` 返回 `~/.mizar/extensions` 里加载的插件工具 + 全部内置工具
  （`read/write/edit/ls/grep/find/bash/todo/...`），禁用中的工具不会出现。
- 工具执行目录是 Mizar 进程启动时的**工作目录**（`--workdir`，默认当前目录）。
  与 Web UI 的 per-conv 工作空间不同：MCP 调用没有会话概念，因此直接以服务端工作目录为准。
- 工具入参沿用 Mizar 的约定：一个 JSON 对象；MCP 客户端的 `arguments` 对象会被原样序列化后传入。
- 工具没有字段级 JSON Schema，`tools/list` 返回宽松的
  `{"type":"object","additionalProperties":true}`；参数说明看每个工具的 `description`。

### 4.1 上传文件：`upload_file`

MCP 协议本身没有文件上传原语，用内置工具 `upload_file` 把内容写进服务端工作目录：

```json
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{
  "name":"upload_file",
  "arguments":{"path":"docs/report.bin","content":"AAEC/w==","encoding":"base64"}
}}
```

- `encoding` 省略或 `text`：`content` 按 UTF-8 文本写入
- `encoding: "base64"`：解码后写入，用于二进制文件；base64 中的空格/换行会被忽略
- 自动创建父目录；路径相对服务端工作目录，`../` 越界会被拒绝
- 工具层上限：解码后 32MB；但 MCP 单次请求体上限 4MB，因此经 `/mcp` 上传的
  二进制实际约 3MB/次（base64 膨胀 4/3），更大文件请分片多次写入

```bash
curl -s http://127.0.0.1:3003/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"upload_file","arguments":{"path":"a.txt","content":"hello"}}}'
```

---

## 5. 协议细节

| 方法 | 行为 |
|---|---|
| `initialize` | 返回 `protocolVersion`（当前 `2025-03-26`）、`capabilities.tools`、`serverInfo` |
| `ping` | 返回 `{}` |
| `tools/list` | 返回 `{tools:[{name,description,inputSchema}]}` |
| `tools/call` | 返回 `{content:[{type:"text",text}], isError?}` |
| 通知（`notifications/*` 或无 id） | `202 Accepted`，无响应体 |
| 未知方法 | JSON-RPC `-32601` |

单次请求体上限 4MB。工具执行超时沿用插件管理器默认值（30s）。

---

## 6. 与「Mizar 作为 MCP 客户端」的区别

| | 作为客户端 | 作为服务端（本文） |
|---|---|---|
| 配置 | `~/.mizar/mcp.json` 里加 server | MCP 客户端里加 `http://<host>:3003/mcp` |
| 协议方向 | Mizar 主动调用别人 | 别人主动调用 Mizar 的工具 |
| 入口 | `mcp_call` 宿主函数 / `/mcp add` | `POST /mcp` |
| 鉴权 | 静态 `headers`（如 Bearer）或 `auth: "oauth"` 自动授权 | 必须 `--token` |
---

## 7. 作为客户端接 OAuth 鉴权的 MCP server（`auth: "oauth"`）

很多 MCP server（尤其企业自建的）用 OAuth 保护 `/mcp`：无 token 一律 401，
且 `access_token` 只有几小时到一天的有效期。此前 `mcp.json` 只能写死静态
`headers`，等于每到期一次就要人工换 token 并改配置。现在可以让 Mizar 自己走完
标准流程（发现 → 动态注册 → PKCE 授权 → 换 token → 到期自动续期）。

### 7.0.1 agent 侧工具：mcp_call / mcp_tools

配置好的 server 会以两个内置工具的形式直接交给 agent（无需写插件）：

```
mcp_tools {"server":"ones"}                        # 列出该 server 的工具（名 + 描述）
mcp_call  {"server":"ones","tool":"who_am_i","args":{}}   # 调用
```

因此「接入一个 MCP server」= 改一次 `mcp.json`，不再需要 per-server 插件。
插件只在需要复合动作（多步拼装、本地加工）时才有价值；纯转发工具等于把
`mcp_call` 重写一遍，还会引入 refresh_token 双份刷新的问题。

### 7.0 非交互入口（脚本 / agent 用）

REPL 里的 `/mcp ...` 有个等价的一次性命令行入口，执行完即退出，输出一致：

```bash
mizar -mcp "list"                                   # 列出配置 + OAuth 状态
mizar -mcp "add ones http://host:30011/mcp --oauth" # 写配置
mizar -mcp "auth ones"                              # 起本地回调、打开浏览器、等回调、换 token、自检
mizar -mcp "verify ones"                            # 真连一次，报可用工具数
mizar -mcp "unauth ones"                            # 清 token
mizar -mcp "remove ones"                            # 删配置
```

两者共用同一份实现（`runMCPCommand`），不存在行为差异。授权要等用户点浏览器，
脚本里请放到后台跑（`> log 2>&1 &`）再从日志里取授权地址。

配套内置技能 **`mcp-connect`**（随二进制释放到 `~/.mizar/skills/`）记录了完整
半自动接入流程，说一句「接入 http://xxx/mcp」即可由 agent 照做。

### 7.1 配置

```json
{
  "mcp_servers": [
    {
      "name": "ones",
      "url": "http://172.16.11.7:30011/mcp",
      "auth": "oauth"
    }
  ]
}
```

或用命令添加（`--oauth` 即写入 `auth: "oauth"`）：

```
/mcp add ones http://172.16.11.7:30011/mcp --oauth
```

可选覆盖项（一般不用填，自动注册会拿到 `client_id`）：

```json
{
  "name": "ones",
  "url": "http://172.16.11.7:30011/mcp",
  "auth": "oauth",
  "oauth": { "client_id": "预分配的 id", "client_secret": "机密客户端才需要", "scopes": ["openid"] }
}
```

### 7.2 首次授权（只需一次）

```
/mcp auth ones
```

Mizar 会：

1. 探测 401 的 `WWW-Authenticate`，按 RFC 9728 **有序 fallback** 找资源元数据
   （先 `{origin}/.well-known/oauth-protected-resource{path}`，再裸路径）；
2. 读 RFC 8414 授权服务器元数据，必要时走动态客户端注册（DCR）拿 `client_id`；
3. 起本地回调服务（`127.0.0.1` 随机端口），生成 PKCE S256 授权地址，
   自动用系统浏览器打开并打印地址；
4. 你在浏览器里点完授权，回调拿到 code，换到 token 并落盘
   `~/.mizar/mcp_oauth/<server>.json`（0600）。

### 7.3 之后的行为

- `mcp_call` 每次请求自动带 `Authorization: Bearer <access_token>`；
- 距过期 60s 内自动用 `refresh_token` 提前续期，续期结果写回 token 文件；
- 服务端返回 401 时，自动刷新一次并重试该请求；
- 刷新失败（`refresh_token` 过期/被撤销）时，错误里会明确提示
  「请重新执行 `/mcp auth <server>`」，不会静默失败。

### 7.4 相关命令

| 命令 | 作用 |
|---|---|
| `/mcp auth <name>` | 跑一次 OAuth 授权（浏览器点一下），token 落盘 |
| `/mcp unauth <name>` | 清除本地 token（换账号/权限变更时用） |
| `/mcp list` | 显示 `auth: OAuth 已授权（剩余 5h，到期自动刷新）` 之类状态 |

### 7.5 排障

- **401 且提示未授权**：先 `/mcp auth <name>`；若仍失败，看输出里的
  「资源元数据 / 授权服务器」地址是否可访问。
- **服务端缺 `resource_metadata`**：不影响——MCP 规范的有序 fallback 里
  第一条 `{origin}/.well-known/oauth-protected-resource{path}` 通常就能命中
  （实测 ONES 就是这种形态：带 path 的那条 200，裸路径 404）。
- **服务端不支持 DCR**：在 `oauth.client_id` 里手填预分配的 `client_id`。
- **stdio server 不支持 `auth: "oauth"`**：stdio server 在本地自己完成鉴权，
  这类报错是预期行为。

### 7.6 手动授权模式（`--manual` / `--code`）

有些服务端的授权页在纯 CLI 场景下走不通——比如 ONES 的授权页需要选「生效团队」、
勾 scope 才能点「同意」，并且它把授权请求转给前端页面再回调内部接口。这时自动模式
（本地起回调 + 等回调）会等不到结果。手动模式把它拆成两次命令：

```bash
/mcp auth ones --manual          # 1) 打印授权地址 + 把 PKCE verifier 落盘
#   → 浏览器里完成授权（页面跳到 redirect_uri 打不开是正常的，看地址栏）
/mcp auth ones --code '<粘贴整段回调URL或裸code>'
```

- pending 状态存在 `~/.mizar/mcp_oauth/<server>.pending.json`（0600，30 分钟过期）；
- `--code` 接受整段回调 URL、`code=xxx&state=yyy` 片段、或裸 code；
- 若粘贴的是 `?error=xxx` 的错误回调，会直接告诉你服务端返回了什么，并提示原因；
- 手动模式默认 `redirect_uri = http://localhost:14550/callback`，可用
  `--redirect <uri>` 覆盖（**必须与该 client 注册时提交的一致**）。

> ⚠️ 动态注册（DCR）出来的 client 通常绑定固定的 `redirect_uri`。本实现只在
> 「本次 redirect_uri 与上次注册的一致」时复用 `client_id`，否则重新注册——
> 否则会出现「授权页看着正常、点同意就报错」的诡异现象。

### 7.7 ONES 这类「前端授权页」服务端的已知限制

ONES（`http://172.16.11.7:30011/mcp`）的 `/mcp/oauth/authorize` 是**纯透传**：
302 到 `/#/mcp/oauth/authorize?...` 由前端 SPA 接管，前端点「同意」后 POST 内部接口
`/project/api/ones-project/team/<team>/copilot_setting/mcp_authorize` 才真正签发 code。
因此：

- 标准 CLI 自动授权在 ONES 上**不可靠**，回调里可能收到
  `?error=unsupported_response_type` 之类的错误——那是前端/内部接口给的结果，
  不是标准 OAuth 端点返回的；
- 可行做法：`--manual` 拿授权地址，在浏览器里完成（必要时直接在页面控制台调
  `mcp_authorize` 接口，参数见 `agentrium/tools/ones-oauth/README.md` 的 plan B），
  拿到 code 后 `--code` 换 token；
- token 拿到后，后续 `mcp_call` 与自动续期都是标准 OAuth 流程，工作正常
  （实测 68 个工具可列、refresh 成功且 refresh_token 会轮换）。
