---
name: mcp-connect
description: Use when 用户给了一个 MCP 服务地址（如「请接入 http://host:port/mcp 这个 mcp」）或要求把某个 MCP server 接进来/换掉插件——用 mizar 自带的非交互命令半自动完成接入：判型 → 写配置 → OAuth 授权（本地回调）→ 自检。
---

# 半自动接入一个 MCP server

Mizar 自己就是 MCP 客户端。用户说「接入 `http://xxx/mcp`」时，**不要手写
`mcp.json`、不要现场推导 OAuth 流程**，按下面顺序用 `mizar -mcp "<args>"`
一条龙做完。用户唯一要动手的环节是「在浏览器里点一次同意」。

## 0. 先记住三件事

- 配置：`~/.mizar/mcp.json`（`{"mcp_servers":[{name,url|command,args,headers,auth,timeout,oauth}]}`）
- OAuth token：`~/.mizar/mcp_oauth/<server>.json`（0600，含 refresh_token）
- 非交互入口：`mizar -mcp "list|add|auth|verify|unauth|remove|test|reload"`，
  与 REPL 里的 `/mcp` **同一份实现**，输出一致、执行完退出（脚本/agent 可用）。

## 1. 判型：它是哪种鉴权

```bash
curl -s -o /dev/null -D - --max-time 8 -X POST '<URL>' \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}'
```

| 观察 | 结论 | 下一步 |
|---|---|---|
| `200` + 返回 `serverInfo` | 免鉴权 | `mizar -mcp "add <name> <URL>"` |
| `401` + `WWW-Authenticate: Bearer ...` | OAuth | 走第 2 步 |
| `401` 且无 `WWW-Authenticate`，用户手上有 key | 静态 Bearer | `mizar -mcp "add <name> <URL>"` 后请用户给 key，写进 `headers.Authorization` |

`<name>` 取 URL 里有意义的一段（如 `ones`、`hmem`），冲突就加序号；
用 `mizar -mcp "list"` 确认没重名。

## 2. 写配置

```bash
mizar -mcp "add ones http://172.16.11.7:30011/mcp --oauth"
```

`--oauth` 只是标记，真正授权在下一步。**stdio server**（命令型）用
`mizar -mcp "add sqlite npx -y @modelcontextprotocol/sqlite"`，不支持 `--oauth`。

## 3. 授权（用户点一次浏览器）

授权进程要等用户操作，**必须放后台跑**，否则会卡住工具调用：

```bash
# 后台启动；输出里会有「请在浏览器中完成授权」+ 授权 URL
mizar -mcp "auth ones" > /tmp/mcp-auth-ones.log 2>&1 &
sleep 3; cat /tmp/mcp-auth-ones.log
```

拿到 URL 后：

1. `open_url` 帮用户打开（`print_only` 不用，直接开）；
2. 告诉用户「浏览器里点一下同意，完成后我这边会自动继续」；
3. 用 `job_output` / 轮询 `cat /tmp/mcp-auth-ones.log` 直到出现
   `✓ server "ones" 授权成功`（最长 5 分钟，进程自己会退出）。

命令内部做的事：探测 401 → RFC 9728 资源元数据（有序 fallback）→ RFC 8414
授权服务器元数据 → 动态注册（DCR）→ PKCE S256 → **本地回调服务**
（优先 `localhost:14550`，占用则随机端口）→ 收到 code 换 token 落盘 →
顺手 `initialize + tools/list` 自检并报出工具数。

## 4. 接入后 agent 自己怎么用（不需要写插件）

Mizar 内置两个原生 MCP 工具，直接对着配置干活：

- `mcp_tools {"server":"ones"}` → 列出该 server 全部工具（名字 + 一句话描述）
- `mcp_call {"server":"ones","tool":"who_am_i","args":{}}` → 调用

**所以接入一个 MCP server 只需一条配置，不要再为它写插件。** 插件只在需要
「复合动作」（一次调用里拼多步、做本地加工）时才值得写；单纯转发工具的插件
等于重复实现一遍 `mcp_call`，还会带来 token 双份刷新的坑。

## 5. 验收

```bash
mizar -mcp "list"           # 看 auth 状态与剩余时长
mizar -mcp "verify ones"    # 真连一次，报「N 个工具可用」
```

把 `N` 和几个代表性工具名告诉用户。之后会话里直接 `mcp_call{server:"ones", tool:"..."}`
就能用；token 到期（通常 24h）自动 refresh，无需人工干预。

## 6. 授权失败怎么救（常见三种）

**a) 用户点了同意但回调没到**（端口被拦/页面切换走丢）：
PKCE 状态已自动落盘，让用户把浏览器地址栏那整段回调 URL 粘回来即可，**不用重来**：

```bash
mizar -mcp "auth --code 'http://127.0.0.1:45057/callback?code=xxx&state=yyy'"
# 也可省略 server：默认用最近一次的 pending
```

**b) 服务端授权页在 CLI 场景下点不动**（典型：ONES，授权页是前端 SPA，
`/mcp/oauth/authorize` 只做 302 透传，真正签发在 `/project/api/.../mcp_authorize`，
需要选团队/勾 scope，直接点会报 `?error=unsupported_response_type`）：

```bash
mizar -mcp "auth ones --manual"   # 只给授权地址 + 落盘 PKCE，不启回调
# 用户在浏览器里完成（必要时在页面控制台调它的授权接口拿 code）
mizar -mcp "auth ones --code '<回调URL或code>'"
```

**c) 报 `invalid_client` / `redirect_uri` 不匹配**：
DCR 出来的 client 绑死回调地址。Mizar 只在本次 redirect_uri 与上次注册一致时
复用 client_id，否则自动重新注册——若仍失败，用 `--redirect <uri>` 显式指定，
或让用户提供预分配的 `oauth.client_id` 写进配置。

## 7. 坑位清单

- **不要在 `mcp_call` 里顺手触发授权**：会把工具调用挂几分钟等用户点浏览器。
- **别手工改 `~/.mizar/mcp_oauth/*.json`**：格式含 `client_id`/`token_endpoint`/
  `redirect_uri`，写错就静默 401。要重置用 `mizar -mcp "unauth <name>"`。
- **`localhost` 与 `127.0.0.1` 不是一回事**：OAuth 的 `redirect_uri` 是字符串精确
  匹配，服务端注册的是 `localhost` 就必须用 `localhost`。
- **接入后旧插件要退役**：同一份数据用插件 + MCP 双份会重复暴露工具、且 token
  各刷各的（refresh_token 会轮换，后刷新的一方会让另一方失效）。确认 MCP 通路
  可用后，把对应插件重命名为 `<name>.ts.disabled`（加载器只认 .ts/.js，等于停用
  且随时可恢复），然后重启 mizar。
- **不改用户已有配置**：`add` 同名会覆盖该条，改前先用 `list` 确认；批量改动
  先 `cp ~/.mizar/mcp.json ~/.mizar/mcp.json.bak`。
