## [未发布] — 2026-12-11 MCP 客户端支持 OAuth 自动授权（auth: "oauth"）

此前 `~/.mizar/mcp.json` 的 HTTP server 只能写死静态 `headers`，遇到 OAuth 保护的
MCP server（如 ONES，access_token 24h 过期、无 client_credentials）就只能人工换
token 再改配置，这也是当初不得不给这类 server 单独写一个插件的原因。

- **新增 `auth: "oauth"`**：Mizar 自己走完标准流程——401 线索 → RFC 9728 资源元数据
  （**按规范有序 fallback**：先 `{origin}/.well-known/oauth-protected-resource{path}`，
  再裸路径）→ RFC 8414 授权服务器元数据 → 动态客户端注册 (DCR) → PKCE S256 授权
  → 换 token → 落盘 `~/.mizar/mcp_oauth/<server>.json`(0600)。
- **token 自动续期**：请求前距过期 60s 内主动 refresh；服务端 401 时刷新一次并重试该
  请求；刷新失败会明确提示「执行 `/mcp auth <server>`」，不再让用户对着一句
  「mcp rpc error」瞎猜。
- **新命令**：`/mcp add <name> <url> --oauth`、`/mcp auth <name>`（浏览器授权一次）、
  `/mcp unauth <name>`（清 token）；`/mcp list` 显示 OAuth 状态与剩余有效期。
- **设计取舍**：交互式授权只由 `/mcp auth` 显式触发，**不放进 `mcp_call`**——否则一次
  工具调用要挂着等用户去浏览器点几分钟。不引入第三方 OAuth 库，`go.mod` 不变。
- **手动授权兜底**：`/mcp auth <name> --manual` 只做发现 + PKCE + 落盘 pending，
  打印授权地址；`/mcp auth <name> --code '<整段回调URL或code>'` 拿它换 token。
  起因是 ONES 的授权页是纯前端 SPA（`/mcp/oauth/authorize` 只做 302 透传，真正签发
  在 `/project/api/.../mcp_authorize`），CLI 自动模式在它上面会收到
  `?error=unsupported_response_type` 这类前端错误，等回调永远等不到。
- **修 client_id 复用的坑**：DCR 出来的 client 绑死 `redirect_uri`，
  之前只比较 token_endpoint 就复用 `client_id`，端口一变（自动模式随机端口）授权
  必然失败。现在 token 文件记录 `redirect_uri`，只有一致才复用，否则重新注册。
- **非交互入口**：新增 `mizar -mcp "<args>"`（`list/add/auth/verify/unauth/remove/reload`），
  与 REPL 的 `/mcp` 共用 `runMCPCommand`，让脚本和 agent 能自己完成接入；
  授权默认走「本地回调服务」（优先 `localhost:14550`，占用则随机端口），
  收到 code 后自动换 token 并自检 `initialize + tools/list` 报工具数。
- **内置技能 `mcp-connect`**：内嵌进二进制（`internal/assets/skills/`），
  老机器更新后自动释放到 `~/.mizar/skills/`（用户改过的保留），
  换机器开箱可用。内容涵盖判型 → 写配置 → 授权 → 自检 → 三种失败的救法。
- **agent 侧原生工具**：新增内置 `mcp_call`（调用 server 上的任意工具）与
  `mcp_tools`（列出工具名+描述），`engine.MCPRegistry` 增加 `Tools()`。
  至此「接入一个 MCP server」只需改一次 `mcp.json`，不再需要 per-server 插件；
  `ones_mcp.ts` 这类纯转发的插件已停用（改名为 `.ts.disabled`）。
- **实测**：发现 → DCR → PKCE 授权地址生成全通（该服务端 401 不返回
  `resource_metadata` 且裸路径 404，靠规范的有序 fallback 兜住）。授权本身用手动模式
  完成，之后 initialize / tools/list（68 个工具）/ refresh 全部正常。

## [v0.8.23] — 2026-12-10 缓存命中三重修复（复盘时机 + 会话亲和 + 提示分层）

一条 22 万 token 的长会话，命中率在 **99% ↔ 45%** 之间来回锯齿，单次成本差 20 倍
（0.003 元 ↔ 0.064 元）。查下来是三个独立原因叠加，本版逐个修掉。

### 一、后台复盘改到「整轮结束」才判定

- **问题**：WebUI 里新一轮刚跑几步就弹「🧠 已沉淀 技能 project-xxx」，用户质问
  「之前不是约定一轮结束才整理吗」。日志印证 `[bg-review] 已沉淀` 出现在某轮第 6 个
  工具步，而那一轮还要再跑十几步。
- **根因**：判定挂在主循环的「工具步尾部」（每执行完一次工具调用就 `Advance` 一次），
  而 `Advance` 第一件事是 `turnsSinceLastReview++` —— **轮次计数器被当成步数用**。
  一次提问几十个工具步，几步就攒满阈值。
- **修复**：判定整段搬到 `Run` 的 `defer`。无论从哪条路径退出（reply / respond / 终止型
  工具），**每轮恰好判定一次**；出错/被中止的轮次不复盘。循环内只留 `OnToolIteration()`
  计数推进。顺带修通知串台：`OnReview`/`registerUINotice` 增加 `convID`，WebUI 不再用
  进程级 `RunConv()`（多会话并发时它指向最后开跑的那个会话）。

### 二、出站请求带 `x-session-id`（网关据此做账号亲和）

- **问题**：网关侧 codebuddy 十个账号按权重轮询，同一会话的连续请求落到不同账号，
  而上游 prompt 前缀缓存**按实例隔离** → 换号即全部 miss。`request_log` 实证：掉到 45%
  的那几次 `prompt_cache_hit_tokens` 恒等于 51712 / 84480 / 0（整齐的 cache block 水位），
  说明请求被打到了另一个实例。
- **网关侧的派生路径有硬伤**：拿不到客户端会话头时回退「system 内容 + 第一条 user 内容」
  派生成 UUID：① system 会随技能沉淀/插件热加载/模式开关重建 → 派生 id 漂移；
  ② WebUI 多会话共享同一份 system，首条 user 相同时会撞出同一个 id。
- **修复**：主动带本地会话 id。`internal/agent/session_ctx.go` 提供
  `WithSessionID`/`SessionIDFromContext`/`SessionIDForOutbound`（优先级
  `SessionIDFn` → `SessionUUID` → `ConvID`）；`Run` 把它挂到 `abortCtx` 上，
  `openai.go` 的 `applySessionHeader(ctx, req)` 写 `X-Session-Id`（流式与非流式两个
  agent 循环路径都接）。**用 ctx 而不是 OpenAI 结构体字段**：WebUI 多会话共享同一个
  `*llm.OpenAI` 实例，字段会被别的会话覆盖。子代理继承 `ParentSessionID`（共享前缀，
  换号同样断崖）。插件直连 / 旁路摘要不带头，行为不变。

### 三、工具/技能清单从 system 挪到 volatile 层（user 角色）

- **问题**：`SystemPrompt()` 原来是 stable + context + **volatile** 三段拼一条，
  volatile 含工具清单、工具索引、技能索引/正文、插件与宿主函数说明。这些会随
  「插件热加载、`tool_search` 加载延迟工具、技能沉淀」变化 —— 一变就把整条 system
  连同其后**全部历史**的前缀缓存一起作废。
- **修复**：新增 `Agent.VolatilePrompt()`，`SystemPrompt()` 只留 stable + context +
  回复格式段（会话内字节级稳定）；volatile 由 `Run` 作为一条 `KindVolatile` 的
  **user** 消息追加在本轮 turn 之后。
- **为什么必须是 user 而不是第二条 system**：网关为兼容「system 只能出现一次」的严格
  上游（vLLM 等）会把所有 `role=system` 合并回首位 —— 那样挪出来等于没挪。
- **为什么放 turn 之后不是之前**：放之前会挤掉 turn 在历史里的位置，下一轮前缀在
  历史末尾就断了；放之后前缀可一直覆盖到整条 turn。
- **量化**：真实二进制抓上游请求确认，system 从约 26685 字符降到 **7524**（-72%），
  且全流**恰好一条 system 在首位**；工具清单 19161 字符落在最后一条 user 里。

### 网关侧配套（璇玑）

mizar 只负责「把会话 id 送出去」，真正把同一会话钉到同一目标的是网关侧。

- `internal/proxy/session_affinity.go` 做会话→**上游**软粘性（LRU 20000 + TTL 30min）。
  `selectCandidates` 末尾原本会对「同 tier + 同有效权重 + 同折扣」的一组上游做
  随机打乱（为避免流量倾斜刻意加的），代价正是同一会话相邻两轮落到不同上游。
  现在**在随机打乱之后**把上次用过的上游提到「它所在 tier 组的组首」——
  必须先打乱后提前，提前插到打乱前会被同组打乱重新打散（实测踩过）。
  只在同 tier 组内移动，天然保留 `subscription < free < payg` 的成本护栏
  （跨 tier 提前会变成「订阅渠道恢复后仍继续按量付费」，用真钱换缓存不划算）。
  成功即绑定；可重试失败 drop；`markCooldown` 与欠费标记额外 `dropUpstream`。
  `sessionAffinityKey` 只认客户端**显式携带**的会话头（复用 `opencodeSessionHeaders`
  那套口径），不带头返回空串 = 不启用亲和，行为与升级前完全一致。
- **部署后实测**（同一条 22.8 万 token 会话）：连续 6 次命中率 99.7%~99.9%，
  单次成本 0.005 元（此前 45% / 0.06 元）。

### 测试

- 新增 `bg_review_turn_end_test.go`（5 工具步 + reply，断言复盘只发起 **1** 次而非 6 次；
  出错不触发）、`session_ctx_test.go`（优先级 / 动态取值）、
  `session_header_test.go`（流式带头 / 换会话换头 / 无 id 不带头 + 非流式）、
  `volatile_prompt_test.go`（volatile 不在 system、必须是 user 角色 + 在 turn 之后 +
  全流仅一条 system 在首位、非压缩切点、工具变化后 system 逐字节不变）。
- 网关侧 `session_affinity_test.go`（9 例）：连选 20 次粘性上游必排第一、跨 tier 不提前
  （订阅仍第一）、无会话 key 时仍随机打散、TTL / LRU / drop / dropUpstream / 空 key / 头优先级。
- 修正 5 个按旧结构断言的用例（hooks / message_time / skill_relevant / tool_index / helpers）、
  2 个按旧语义断言的 `review_signals` 用例（技能阈值实际为轮次阈值 3 倍、下限 8）。
- `go test ./...` 全绿（mizar 与璇玑两侧）；真二进制端到端验证 `-session xxx` 时网关收到
  `x-session-id="xxx"`；抓上游请求确认 system 只剩 1 条且 7524 字符。

## [未发布] — 2026-12-10 技能相关性注入：堵住无关技能霸占 top-N

上一版（v0.8.23）修的是「重载路径退回全量索引」，那只是两条渲染路径不一致。
继续对着生产技能库（33 条，其中 16 条 `project-*`）验证，发现**打分本身**还有三处
漏水——即使走的是正确的那条路径，注入列表里依然大半是无关技能。

### 一、单 token 技能名在任何任务上都白拿 +3 分

- **症状**：问「技能是否按当前项目过滤」，注入列表里是
  `Game / database / joplin / memory / ohmygame / unslop`——6 条全都跟这个任务无关，
  真正相关的被挤到「另有 24 个未列出」。用户看到的就是「怎么把不相关的技能都带上了」。
- **根因**：名字 token 重叠判定写成 `overlapCount(...) >= len(nameTokens)*2/3`。
  `len == 1` 时 Go 整数除法 `1*2/3 == 0`，条件退化成 `0 >= 0` **恒真**。
  于是所有**单词名**技能（database/game/memory/handoff/joplin/unslop…）对任何
  中文任务都自动 +3 分——正好是这项技能库里占比最大的一类。
- **修复**：阈值改乘法表达 `ov*3 >= n*2`（等价「≥2/3 命中」且不被整除截断），
  并要求 `len(nameTokens) > 1`——单 token 名字没有可比较的结构，只能整词命中。

### 二、只靠描述泛词蹭到 1 分的技能也入选

- **症状**：`joplin`、`cbh-windows-sync`、`pushplus-wechat-push` 这类完全不沾边的技能
  出现在中文任务里。
- **根因**：描述重叠分按重叠率归一化到 0~3，而「项目/需要/使用/的」这类词在任何中文
  任务里都有，任何技能都能稳定蹭到 1 分。入选门槛是 `n > 0`，1 分也进。
- **修复**：门槛提到 `strong > 0 || desc >= 2`。**例外**：`project-<当前目录>` 的那个
  技能始终保留——它就是你正在干活的这个仓库的构建/发布/约定笔记，对其中任何任务都算
  背景知识；它分数低，自然排在真正的强命中之后。

### 三、当前项目名没 slug 化，含下划线/大写的目录认不出自己

- **根因**：技能名由目录名 slug 而来（`agent.sanitizeSkillSlug`：
  `/data/codes/My_Project` → `project-my-project`），而 `CurrentProject` 是
  `filepath.Base(wd)` 原名（`My_Project`）。`EqualFold` 直接比永远不等 →
  本项目记忆被当成「别的项目」而丢掉（反向漏水）。
- **修复**：新增 `skills.slugOf`（与 `agent.sanitizeSkillSlug` 同规则）双向归一化；
  任务文本里写原始目录名（「帮我改下 My_Project」）也能召回自己的项目技能。

### 生产数据验证

| 任务（`CurrentProject=mizar`） | 修前注入 | 修后注入 |
|---|---|---|
| 「技能是否按当前项目过滤」 | 8 条：`Game database joplin memory ohmygame unslop` **+ 2 常驻** | 3 条：2 常驻 + `project-mizar` |
| 「帮我写一首关于春天的诗」 | 8 条：`Game database joplin memory ohmygame unslop` + 2 常驻 | 3 条：2 常驻 + `project-mizar` |
| 「帮我看看 hmem-go 的部署脚本」 | 8 条：`hmem-go 四条` + `Game database` + 2 常驻 | 7 条：`hmem-go 四条` + `project-mizar` + 2 常驻 |

（8 是 `MaxSkills` 默认上限——修前每个任务都被 6 条无关技能塞满，这 6 条在
三种完全不同的任务里**一模一样**，因为它们拿的是「名字 token 恒真」白送的分。）

其它 15 个项目的 `project-*` 全程一个都不出现。

### 顺带修

`~/.mizar/skills/project-mizar/SKILL.md` 的 frontmatter 缺闭合 `---`，
`LoadAll` 一直报 `unterminated frontmatter`——**本项目的主力技能其实一直没加载**。
已补齐（这也解释了为什么之前 mizar 会话里从没见过这条技能）。

新增 `internal/skills/relevance_filter_test.go` 六个用例锁定上述不变量
（单 token 不刷分 / 多 token 仍召回 / 弱信号不入选 / 当前项目技能始终在 /
下划线大写目录名命中 / slugOf 规则）。

## [v0.8.22] — 2026-12-10 后台复盘改回「整轮结束才整理」

- **问题**：WebUI 里新开一轮刚跑几步，右下角就弹「🧠 已沉淀 技能 project-xxx」，用户质问
  「之前不是约定一轮结束才整理吗」。日志印证：`[bg-review] 已沉淀 技能 project-mizar`
  出现在某轮的第 6 个工具步，而那一轮还要再跑十几步才收尾。
- **根因**：复盘判定挂在主循环内的「工具步尾部」（每执行完一次工具调用就 `Advance` 一次），
  而 `Advance` 的第一件事是 `turnsSinceLastReview++` —— **轮次计数器被当成步数用**。
  一次提问几十个工具步，几步就攒满阈值；即便阈值没到，`skillDue`（工具迭代达技能阈值）
  也在中途命中。于是「一轮结束才整理」的约定在实现上从未成立。
- **修复**：把判定整段搬到 `Run` 的 `defer`（唯一收口点）。这样无论从哪条路径退出
  （reply / respond / 终止型工具），**每轮恰好判定一次**；出错/被中止的轮次不复盘（没有可复盘的成果）。
  循环内只保留 `OnToolIteration()` 计数推进。
- **顺带修通知串台**：`OnReview` 回调增加 `convID` 参数，`registerUINotice` 改为
  `func(convID, text string)`，WebUI 侧不再用进程级 `RunConv()`（多会话并发时它会指向
  最后开跑的那个会话）——提示只落到真正触发复盘的会话里。TUI 单会话忽略 convID。
- **测试**：新增 `TestBgReviewOnlyAtTurnEnd`（5 工具步 + reply，断言复盘只发起 **1** 次而非 5 次）
  与 `TestBgReviewNotFiredOnError`；顺带修正两个锁旧语义的 `review_signals_test` 用例
  （技能阈值实际会放大到轮次阈值的 3 倍、下限 8，测试却按 1:1 断言，早已是预存失败）。
  `internal/agent` 全量测试通过。

## [v0.8.21] — 2026-12-09 自动压缩摘要请求超限自愈

- **问题**：WebUI 长会话命令行持续报 `query.compact_fail ... err= summarize: llm status 400:
  {"msg":"prompt is too long: 100001 tokens > 100000 maximum"}`。用户模型标称 deepseek-flash 1M 上下文。
- **根因（两层）**：①自动压缩路径 `CompactSegment`/`Compact` 直接 `c.Summarize` 全量发送、零截断保护
  （只有 `CompactForce` 走 `SummarizeSafe`）；②网关把 `deepseek-flash` 路由到 100k 上限的免费镜像，
  `TuneForWindow` 按本地 1M 把压缩阈值放大到 ~850k，本地以为没超、上游已爆。
- **修复**：`SummarizeSafe` 先试全量，失败时从上游 400 错误里 `parseContextLimit` 解析真实上限
  （`> N maximum` / `maximum context length is N`），命中则按 `上限×80%` 一次截断重试；解析不到才退回
  25%→10%→4% 窗口阶梯。`Compact`/`CompactSegment`/两处 `splitSpanPrefix` 四个入口全改走 `SummarizeSafe`，
  与虚高的本地 `context_window` 配置解耦。未改网关路由。
- **验证**：目标测试 3 passed；1M 本地窗口 + 100k 上游 + 真实错误体端到端压缩成功；反向验证
  （入口退回裸 `c.Summarize`）测试 RED 且错误文本与现场一字不差；全量 1354 passed / 2 个与本改动无关的预存失败。

## [v0.8.20] — 2026-12-09 WebUI 流式渲染节流（长回复 CPU 爆表修复）

- **问题**：WebUI 长回复流式输出时标签页 CPU 飙到 50%+、内存数百 MB，但网络仅几 KB/s——
  根因是本地 JS 空转，不是网络。
- **根因**：`handleStream` 的 reply 分支每个流式 token 都把**整段累积文本**重跑一遍 `md()`
  （逐行正则 + `inline()` 十余个行内正则替换），再 `innerHTML=` 重建整棵 DOM 子树，外加
  `scrollLog()` 每次读 `scrollHeight` 强制同步布局。成本随已输出长度线性增长，整轮 O(n²)。
- **修复（前端节流，零侵入）**：加 50ms 渲染节流器（`scheduleStreamRender`/`doStreamRender`/
  `cancelStreamRender`），delta 只累积 `streamBuf` + 标脏 + 单个尾沿定时器；`__raw` 仍逐 delta
  即时赋值保证复制/持久化拿最新全文；完成/中止/catch/切会话四处 `cancelStreamRender()` 取消
  挂起，由既有 `textEl.innerHTML = md(j.reply||streamBuf)` 做最终完整渲染兜底。后端/协议/数据结构零改动。
- **量化验证**：真浏览器 400-token 长流式，正文容器 innerHTML 赋值 **401 次 → 6 次（-98.5%）**；
  Node 微基准 64K 字/1500 token 的 md 解析 823ms → 92ms（-89%）。内容完整（首尾段俱在）、无残留 cursor、
  无渲染错误；`internal/server` 测试 97 项全绿。

## [v0.8.19] — 2026-12-09 修复历史 tool_call 非法 args 导致续接 400

- **问题**：某台 Linux 服务器 v0.8.16 续接会话时上游报 400
  `Assistant tool call function.arguments must be valid JSON`。回传会话分析定位到一条 bash 调用的
  `args` 末尾缺 `}`（被截断的非法 JSON），它**有配对的工具结果**因而通过配对检查，被原样透传成
  `function.arguments` → 上游严格校验拒绝。
- **修复（编码层自愈，不动磁盘会话文件）**：新增 `usableCall` 判定（工具名非空 + args 可用），
  `pairedCallIDs` 与 `encodeToolCallMsg` 两处共用——非法 args 的调用不声明为 `tool_calls`，
  其工具结果走已有的「孤儿结果降级为普通文本」逻辑，历史信息一条不丢。
- **args 判定**：仅当 args 以 `{`/`[` 开头（声称是 JSON 容器）时才要求 `json.Valid`；
  裸字符串参数（插件工具如 echo 收 `"abc"`）放行，避免误杀——一刀切 `json.Valid` 会回归
  `TestToolResultFedToLLM`。空 args（无参工具）放行。
- 三类历史 tool_call 防御（孤儿配对 / 空工具名 / 非法 args）各自独立、互不覆盖。
- **验证**：真实 402 条回传会话编码后非法 arguments 0 个；3 个新测试 + llm 包 65 测试全绿；
  反向验证（去掉 args 校验）新测试立刻变红；agent 包 369 通过、2 个预存 flaky 与本改动无关。

## [v0.8.18] — 2026-12-09 WebUI 会话历史分页懒加载（刷新只拉最近 50 条）

- **问题**：会话历史较多时（实测单会话 1304 条），刷新 WebUI 会把全部历史一次性拉回并渲染，
  首屏卡顿、加载困难。
- **后端**：`GET /web/api/conversation` 新增分页参数 `limit`（1..1000）/ `offset`（尾部偏移）/ `before`
  （绝对索引锚点）。不带 `limit` 时保持全量返回，旧前端与既有测试零改动；带 `limit` 时返回
  `{conversation, total, has_more, next_before}`。`before` 是绝对索引锚点，会话运行中新增消息不影响翻页位置。
- **前端**：`selectConv` 改为 `?limit=50` 只拉最近 50 条；滚动到顶自动加载更早批次（`loadOlderHistory`），
  顶部提供「加载更早的历史」提示条（移动端兜底可点）；加载后补偿 `scrollTop` 保持阅读位置，
  `historyState` 记录 `{before,total,hasMore,busy}` 防重入。复用既有渲染函数（`renderHost` 指向临时容器），
  不重写反向归组逻辑。
- **测试**：`TestConversationPaging` 覆盖全量/分页/翻页/before 锚点（新增消息后锚点不变）/非法参数。
- **真浏览器验证**（bsk 连真实 Chrome，1304 条会话）：首屏仅 50 条；连续 4 次上翻每次 +50 条，
  `turn` 递增、提示条状态正常、滚动位置稳定、无卡死。

## [v0.8.17] — 2026-12-09 WebUI 取消 workdir 强制隔离，文件工具放开 cwd 限制

### 🧩 补充：消除模型侧的「工作目录=边界」误解（同日）

- **问题**：代码层 `resolvePath` 已放开绝对路径，但用户在 WebUI 里仍觉得 read「读不了工作空间之外」。
  根因在提示层——system prompt 的 `## 当前工作目录` 只写了个路径，模型把它当成活动边界自我设限，
  遇到外部路径会犹豫或拒绝；工具描述也没说明绝对路径可用。
- **修复**：`internal/agent/loop.go` 的工作目录段明确标注「仅作相对路径基准与项目坐标，**不是访问边界**；
  read/write/edit/ls/grep/find 可访问磁盘上任意绝对路径」；read/write/edit/ls/grep/find/upload_file
  六个工具描述统一补上「absolute paths access ANY file on disk (no workspace boundary)」。
- **测试**：新增 `TestSystemPromptWorkDirNotBoundary` 锁定措辞，防止回退。
- **实测**：生产 WebUI（v0.8.16）里 `read("/etc/hostname")`（工作目录 `/root` 之外）成功返回内容。

### 🔧 行为调整

- **WebUI 不再把 WorkDir 强制锚到会话上传目录**：`internal/server/server.go` 的
  `agentFor` 之前每次取会话实例都把 `a.WorkDir` 改成 `<workspace_root>/<convID>`，
  等于把 Web 会话的整个工作目录锁在 `~/.mizar/workspaces/<convID>` 下，看不到项目代码。
  现在会话实例直接继承进程级工作目录（与 CLI/TUI 一致）。上传文件仍落在
  `<workspace_root>/<convID>/`，前端以绝对路径（`@file:<abs>`）引用即可访问。
- **内置文件工具不再限制在 cwd 内**：`internal/builtins/workspace.go` 的 `resolvePath`
  取消越界校验——相对路径仍按 cwd 拼接（方便模型写"当前目录"），绝对路径一律放行，
  可以读项目目录、`/tmp` 等 cwd 之外的位置。`upload_file` 描述同步改为
  "Relative paths resolve against the current workdir"。

### 🧪 测试

- `TestResolvePathBoundary` / `TestFileToolsHonorCwd` 改为断言绝对路径与 `../` 可正常解析；
  `TestUploadFileRejectsBadInput` 移除 escape 用例；新增 `TestAgentForKeepsProcessWorkDir`
  锁定 Web 会话 WorkDir 与主实例一致。

## [未发布] — 2026-12-08 前缀缓存：会话历史忠实重建（工具交换 + @引用落盘）

### ⚡ 成本/缓存优化

- **WebUI 跨轮历史回灌工具交换**：此前恢复会话只注入正文消息，工具过程只作展示用数据
  丢弃，导致跨轮请求的历史里没有工具交换——前缀缓存在「上轮工具段」处必然断裂，每轮只有
  system 能命中。现在 `conversationInitial`（`internal/server/webstore.go`）按落盘顺序
  把 `Kind=tool` 消息还原成 `assistant(tool_call)` + `user(tool_result)` 成对消息。
- **忠实重建（关键）**：`OnToolExchange` 回调新增 `callID` / `reply` 两个参数，WebUI 一并
  落盘（`convMessage.CallID` / `.Reply`，`Reply` 上限 `toolReplyLimit`=16000 字节），恢复时
  经新增的 `agent.ToolExchangeMessagesWith` 原样传回。若不保留这两项，重建出的
  `tool_calls[].id` 与 assistant content 会变，前缀仍从工具段起整段失效——只回灌工具交换
  而不做忠实重建，收益为零。
- **经典 CLI（`mizar` 交互模式）历史基准修正**：会话落盘与 `a.Initial` 此前存 `trimmed`
  原文，但实际发出的是 `resolveAtRef` 展开后的文本；凡含 `@file:`/`@dir:` 引用的那一轮，
  下一轮会以不同字节重新发出、前缀在该 turn 正文处断裂。现两处统一存展开后的 `input`。
  注：`resolveAtRef` 只是把 `@file:x` 改写成「读取文件 x」一句指令，**不读入文件内容**，
  因此该修复只涉及该 turn 的文本本身。

### 🧪 测试

- 新增 `internal/server/webstore_initial_test.go`：工具交换还原、call id 配对、错误还原、
  纯正文不受影响、落盘 callID/reply 原样复用（含"两次恢复逐字节相同"的确定性断言）、
  旧会话缺 callID 时回退生成。

## [未发布] — 2026-12-08 /config 全面表驱动：所有运行配置项可查看/修改

### ✨ 功能

- **`/config` 改为字段注册表（表驱动）**：以前只硬编码支持 `max_steps` / `context_window` /
  `user_agent` 三项，其余配置（`thinking_level`、`thinking_style`、`skill_evolution`、
  `skill_stats_*`、`skill_inject_mode`、`security_redact`、`image_read`、`tool_inject_mode`、
  `memory_enabled`、`cache_miss_notice`、`diag_log`、`permission_mode`、`user_color`/`ai_color`、
  `retry_*`、`max_output`）只能手改 config.json 再重启。现在：
  - `/config` 列出全部可配置项及当前值；
  - `/config <键>` 看单项详情（类型/可选值/当前值）；
  - `/config <键> <值>` 修改 → 改运行态（能即时生效的就即时生效）+ 持久化到 config.json。
  新增配置项只需在 `main.go` 的 `cfgFields` 注册表追加一条（`cmd/mizar/configcmd.go` 提供
  解析/渲染底座）。
- **自动进化（回顾）开关一键切换**：`/config skill_evolution on|off`（别名 `evolve` / `回顾` /
  `自学习`）即时启停后台复盘并落盘；此前只能改 config.json 重启。
- **可选布尔支持三态**：`on`/`off` 之外，`default`/`unset`/`-`/`auto` 表示清除（回到默认）。
- **provider 相关仍走专门命令**：`base_url`/`api_key`/`model`/`providers`/`active_provider`
  不在 `/config` 内（用 `/provider`、`/model`、`/apikey`），避免两处真相。
- **测试**：新增 `cmd/mizar/configcmd_test.go`（参数拆分/布尔解析/清除语义/别名查找/列表渲染）。

## [v0.8.16] — 2026-12-08 缓存命中优化：旁路请求降本 + 请求来源用量日志 + 一轮结束判定

### ⚡ 成本/缓存优化

> 现象：网关记录显示 mizar 频繁出现「输入几千 token、缓存命中率极低」的请求，按
> 「缓存命中率 + 长度」计价后单价反高于十几万 token 的大请求。根因是若干**一次性旁路
> 请求**（后台复盘、会话标题、goal judge）——它们每次内容都不同、system 与主循环不同，
> 前缀缓存必然 0 命中，量小但乘以「未命中」单价反而更贵。

- **后台复盘（BackgroundReview）降频**：轮次阈值 3→5；新增 **15 分钟最小真实时间间隔**
  （`minReviewInterval`），即使计数到期也不在 15 分钟内重复发起；技能复盘（按工具迭代
  计数）间隔放大到轮次阈值的 3 倍（下限 8）。
- **会话标题只生成一次**：`shouldAutoTitle` 改为「已生成过即不再重生成」（此前每新增 2 条
  消息就重调一次模型）；提炼素材 12 条→6 条、每条 300→200 字。
- **复盘请求降体量**：技能正文 4000→2000 字、对话上下文 5 条→3 条、每条 500→300 字、
  最近回复 2000→1200 字。
- **judge 请求降体量**：`lastResponse` 截断到 1500 字。
- **system prompt 瘦身**：插件宿主函数清单由「签名+描述」的 `HostDocBriefs`（4823 字节）
  改为纯函数名 `HostDocNameList`（1014 字节），细节改用 `doc_get(函数名)` 按需查询——
  含插件段 system 约 13623→9814 字符（≈ −1.9K token/请求，主循环与子代理所有请求均受益）。

### 🔍 可观测性

- **旁路请求日志**：`llm.OpenAI.Chat`（judge/review/标题/插件 llm_chat 走此）请求后记
  `msgs/chars/syshead/prompt/cached/out`，`syshead` 用于区分来源。
- **流结束日志补 usage**：主循环/子代理流式路径的「流结束」日志追加 `prompt/cached/out`。
- **本地拦截代理 `tools/llmproxy`**：反向代理，把 mizar 的 base_url 指向它即可记录每个请求
  的规模（消息数/字符/tools/估算 token/system 头）与响应 usage（prompt/cached/out），逐行
  JSONL，便于在真实流量下量化成本分布。
- **复盘改「一轮结束后」统一判定**：后台自学习不再在工具调用中途发起（原每 N 次工具调用
  即时 `ForceReview`），改为每轮结束时统一决定「轮次到期 或 本轮工具迭代累计达标」才发起一次，
  受 `skill_evolution` 设置与 15 分钟最小间隔约束。
- **会话标题只在 WebUI 生成且仅一次**：TUI 不生成标题（`maybeAutoTitle` 仅 WebUI 服务端调用）；
  同一会话生成过一次即不再重调模型。
- **自学习结果现在可见（B+C 方案）**：后台复盘原先只写进程日志，用户无感。现在——
  TUI 在状态栏尾部显示约 8 秒的 toast（`showNotice`，到期自动消失）；WebUI 通过新事件
  `ui_notice` 在底部浮现 toast（不打断对话、不写历史）。**仅在确有写入（技能/记忆）时才提示，
  无写入则完全静默**（`BackgroundReview` 无写入不再回调 `OnReview`）。
  由 `registerUINotice`/`emitUINotice` 统一分发给当前运行模式（TUI / WebUI）。
- **测试**：新增 `internal/server/notice_test.go`（WS 收到 `ui_notice` + text + conversation_id）。

## [v0.8.15] — 2026-12-07 MCP 授权带出地址 + open_url + 任务书定时任务 + browser_use/pc_use

> 本版汇总自 v0.8.14 以来的全部改动：MCP 授权场景带出授权地址并新增 `open_url`、
> 默认模型更名 `deepseek-flash`、任务书 + 系统级定时任务、自定义 User-Agent 全路径覆盖、
> 内置浏览器驱动 `browser_use`、Windows 桌面自动化 `pc_use`、TUI 拖选复制走 tcell 剪贴板、
> Web 静态资源 ETag、思考参数按 ThinkingStyle 分离等。

## [未发布] — 2026-12-08 缓存命中优化（二期）：移除客户端时钟 + skill/mem 移 turn 后 + 技能默认 index

### ⚡ 缓存优化

- **移除客户端时钟注入**：原先每轮在本轮 user（turn）尾部挂「当前实时时间」（精确到秒），
  但调用方持久化进历史的是**原始 input（不含时钟）**——下一轮历史里的 turn 与当初发出的
  字节不同，前缀在 turn 正文末尾即断裂，整条 turn 后续（时钟 + 工具交换 + 回复）失去复用。
  时间感知本已由上游璇玑网关 `InjectTimeLine` 注入到最后一条 user（不进历史前缀），
  客户端这条既冗余又伤缓存，直接移除（turn = 纯任务文本）。
- **skill/memory 移到 turn 之后**：`KindSkill`/`KindMemory` 原插在「历史之后、turn 之前」，
  每轮随任务/记忆变化 → 下一轮前缀在历史末尾即断，整条 turn（用户问题全文）失去复用。
  改为追加在 **turn 之后**（对齐 DS Harness「动态内容追加到 turn 之后」），
  前缀可稳定延伸到整条 turn，只有技能/记忆自己一条失效。
- **技能默认 index**：`cfgSkillMode`/启动加载在 config 读取失败时回退 full 全量正文，
  改为一律默认 index（仅显式 `full` 才全量）——避免几十个技能全量塞进 system 且随增删抖动前缀。
  （`SkillInjectIsIndex()` 本就默认 index，本次补齐失败回退分支。）
- **测试**：`message_time_test.go` 改为锁定「不再注入时钟」；`skill_relevant_test.go` /
  `memory_prompt_test.go` 改为锁定「skill/mem 在 turn 之后 + turn 之前前缀稳定」。
  `go build ./...` 通过。

## [未发布] — 2026-12-08 缓存命中优化：技能注入/压缩请求/时间提示三处前缀断崖修复

### ⚡ 缓存优化

- **背景**：211 网关报表（12-08 deepseek-flash 单模型）显示 DS Harness 98.90% vs Mizar 95.88%，
  与历史基准（99.0% vs 96.1%）一致，是结构性差距。定位到 mizar 有三处"动态内容写进前缀"
  导致 KV 缓存断崖，逐点修复对齐 DS Harness 的「变更只追加到历史尾部」纪律：
- **P0（真 bug）按任务注入的技能破坏 system 前缀**：`SkillRelevant(task)` 原先以 `RoleSystem`
  注入在历史之前，出口 `MergeSystemMessages` 把它并进第一条 system——任务文本每轮都变，
  system 整条字节级改写，其后全部历史缓存作废（代码注释声称"不破坏缓存"，实现恰好相反）。
  改为 `KindSkill` 的 user 消息追加在「历史之后、turnMsg 之前」，内容随任务变但只有它自己
  一条失效；`KindSkill` 加入非压缩切点黑名单。
- **P1 压缩请求 0 命中**：摘要请求原先是「固定短 system + 一整条序列化对话文本」，与正常
  请求的 messages 结构完全不同 → 前缀 0 命中、每次压缩全量重算。改为走与正常请求相同的
  编码路径（system 原样 + 历史原序），末尾追加一条压缩指令 user 消息携带序列化正文与
  文件追踪——system + 历史前缀逐字节复用上一轮缓存，只有末尾一条是 miss。
- **P2 移除客户端【时间提示】**：隔天回来时插入的【时间提示】内容随间隔变化，放在历史
  之前会改写其后整段前缀。上游璇玑网关自带时间感知（`InjectTimeLine` → 最后一条 user），
  客户端这条冗余且有害，直接移除（本轮实时时间 clock 仍挂 turnMsg 尾部，缓存安全）。
- **验证**：`go build ./...` + `TMPDIR=/tmp go test ./... -count=1` 全绿；新增
  `skill_relevant_test.go`（技能变化前缀稳定）、`summarize_prefix_test.go`（压缩请求前缀复用），
  两处均做反向验证（改回旧实现→测试转红）。

## [未发布] — 2026-12-07 修复：Windows 上 /market 报 `exit status 1`（插件宿主的跨平台语义）

### 🐛 修复

- **`/market <关键词>` 在 Windows 直接失败**（用户实测：`✗ call command_market: GoError: exit status 1`）。
  两个叠加根因：
  1. **家目录解析错**：`skill_market.ts` 用 `env("MIZAR_HOME") || env("HOME") || "/root"`，
     Windows 进程通常只有 `USERPROFILE`、没有 `HOME`，于是回退成字面量 `/root`，
     再被拼成 `<当前盘>:\root\.mizar\skill-market`（实测在 D: 盘下真的建出了 `D:\root`）。
  2. **插件用 POSIX shell 语法**：`mkdir -p` / `stat -c %s` / `cat` / `curl` 全部走 `shell_exec`，
     而 Windows 宿主是 PowerShell，命令必然失败且 `shell_exec` 会抛异常；`sh()` 没有 try/catch，
     异常一路冒到 `command_market` 顶层 → 整个命令失败。
- **修复方式**：
  - **宿主层（`cmd/mizar/pluginfshost.go`）**：
    - `fs_write` 自动 `MkdirAll` 父目录（插件普遍假定会建目录，此前 Windows 首装必踩）；
    - `env("HOME")` 跨平台兜底：环境变量 → `USERPROFILE` → `os.UserHomeDir()`，
      杜绝插件把家目录解析成 `/root`。
  - **插件层（`skill_market.ts`）**：彻底不再依赖系统 shell ——
    建目录交给 `fs_write`、文件大小用 `fs_read`、读缓存用 `fs_read`；
    只有二进制文件下载保留 `curl`（显式 `curl.exe` 优先、双引号参数，失败回退 `http_request`）。
    家目录改为 `MIZAR_HOME || HOME || USERPROFILE || "."`；所有 I/O 包 try/catch，
    缓存写入失败只降级提示（可用 slug 直接安装），不再让异常冒到命令顶层。
  - **同类隐患一并修**：`memory.ts` / `db.ts` / `memory_hmem.ts` / `image_vision.ts` 四处的
    `/root` 兜底全部改为 `USERPROFILE` 兜底（Windows 上 `mem_stats` 曾因目录不存在报
    `unable to open database file`）。

### 🔄 变更

- **内置资产释放改为增量同步**（`internal/assets`）：以前是「只补缺不覆盖」，
  导致**修好的内置插件永远送不到老用户机器上**（用户必须手动删 `~/.mizar/extensions/*.ts`）。
  现在按目录级的 `.assets-manifest.json` 记录上次释放的内容哈希：
  - 目标不存在 → 写入；
  - 存在且与清单一致（用户没动过）→ 覆盖为最新内置版，原文件备份 `.bak`；
  - 存在但被用户改过 → 保留不动；
  - `ReleaseWith(..., force=true)` 可强制全量覆盖（同样备份 `.bak`）。
  这样本次 Windows 修复能真正生效，又不至于抹掉用户的自定义插件。

### 🧪 测试

- `cmd/mizar/pluginfshost_test.go`：`fs_write` 建父目录、覆盖语义、`HOME` 兜底三态。
- `internal/plugins/skill_market_test.go`：新增「Windows 语义宿主」用例（无 HOME、
  `shell_exec` 一律返回 `exit status 1`）下搜索 → 编号缓存 → 安装全链路可用。
- `internal/plugins/memoryplugin_test.go`：同宿主下 `mem_write`/`mem_stats` 正常建库读写。
- `internal/assets/assets_test.go`：增量更新语义（未改动→更新并备份、改动过→保留、清单落盘）。
## [未发布] — 2026-12-07 版本号文档化 + 同步守卫测试

### ✨ 改进

- **README 顶部明确标注当前版本**：标题下加「当前版本：`v0.8.15`」一行 + Version 徽章，不用再翻 changelog 或跑 `--version` 才知道版本。
- **README 新增「版本号从哪来」章节**：说明唯一真源是 `cmd/mizar/main.go` 的 `var version`，并列表区分「自动派生」（`--version`、TUI 横幅、WebUI 三处、`Makefile` 发布包名、`/web/api/version`）与「需手改」（README 顶部两行、changelog 版本标题），附发版三步清单。
- **新增同步守卫测试** `cmd/mizar/version_doc_test.go`：
  - `TestReadmeVersionInSync` —— README 顶部的版本行与徽章必须等于 `main.go` 的 `version`；
  - `TestChangelogHasCurrentVersion` —— changelog 顶部必须有当前版本的 `## [vX.Y.Z] — 日期` 段落。
  发版漏改文档从「靠人记性」变成「`go test` 直接失败」，报错文案直接告诉你要补哪一行。

## [未发布] — 2026-12-07 WebUI：左侧栏常驻显示版本号

### ✨ 改进

- **左侧栏底部新增版本号**：此前版本号只在顶栏 `开阳 · Mizar` 后跟一段 11px 灰字，移动端还被 `display:none` 藏掉，登录后基本看不见。现在左侧栏底部（设置/退出按钮下方）常驻一行等宽小字版本号，**点击可复制**，`title` 带完整版本串；桌面与手机抽屉里都能看到。
- 版本号的落地收敛到一个 `applyVersion()`：顶栏标签、左侧栏、页面标题三处一起更新，登录后（`/web/api/me`）与启动探测（`/web/api/version`）共用同一入口，避免各处手写导致显示不一致。

## [未发布] — 2026-12-07 WebUI：工作空间占用统计与按天清理

### ✨ 新增

- **设置面板显示工作空间占用**：`GET /web/api/workspace/usage` 返回总大小 / 目录数 / 文件数 / 各会话目录明细（大小、最后活跃天数、会话是否还存在、是否运行中），设置面板「工作空间占用」一行直接展示，并标出「会话已删除」的孤儿目录数量。
- **按「最后活跃早于 N 天」清理**：`POST /web/api/workspace/cleanup {days, dry_run}`。设置面板里填天数 → 点「扫描可清理」（`dry_run=true`，只列清单和可释放空间）→ 看清清单后点「确认清理」并二次 `confirm` 弹窗才真删。会话文字历史不受影响，只删该会话工作空间里的上传文件/图片。
- **安全约束**（清理不可恢复，全部按「宁可漏清，不可误删」）：
  - 只处理工作空间根目录下的一层子目录，二次校验路径前缀，绝不删根目录本身；
  - 用 `looksLikeConvID`（`c` + 14 位时间 + 十六进制）严格识别会话目录——用户手工放在根目录里的 `photos/`、`notes/` 一定不会被当成会话目录清理（有专门测试守着这条底线）；
  - 正在运行任务的会话目录一律跳过；
  - 「最后活跃」取目录内文件 mtime 的最大值，而非目录自身 mtime（改文件不改目录 mtime）。

## [未发布] — 2026-12-07 WebUI：粘贴/拖入图片随消息一起发送

### ✨ 新增

- **WebUI 输入框支持粘贴图片**：截图或图片文件直接 `Ctrl+V`（或拖进输入区）即上传到本会话工作空间，并**挂到输入框上方的缩略图区**；继续打字后按 Enter，图片路径随这条消息一起发出，模型据此读取处理。
  - 缩略图 chip 显示文件名与大小，点 `✕` 可移除（文件仍保留在工作空间）。
  - 只有图片没有文字也能发（典型场景：贴张图直接问"这是什么"）。
  - 图文混排粘贴（从网页复制）保留文字部分，文件走附件通道。
  - `📎` 按钮与工作空间面板的拖拽行为不变（仍只是上传到工作空间）。
- **`@file:<绝对路径>` 引用展开**：发送时附件以 `@file:<abs>` 附在用户文本后，服务端转成自然语言指令再交给模型——图片转「读取图片 <path>」（引导走视觉通道或 `image_describe`），其他文件转「读取文件 <path>」。与 TUI 的 `@file:` 语义对齐。`/web/api/steer` 的打断消息同样展开。
- **上传响应加 `path` 字段**：返回文件绝对路径，供前端构造引用；同时返回 `image_vision` 状态。
- **下载接口支持 `?inline=1`**：去掉 `Content-Disposition: attachment`，让缩略图 `<img>` 能直接预览（默认仍是下载语义，工作空间面板不受影响）。
- **图片识别未开启时给出提示**：`read` 把图片当视觉附件回传需 `config.json` 里 `image_read=true`（默认关）。粘贴图片但该开关关闭时，前端会提示「图片识别未开启」，避免用户困惑于「贴了图模型却说看不懂」。

## [未发布] — 2026-12-07 TUI：↑ 历史回顾纳入斜杠命令

### ✨ 改进

- **TUI 输入历史补上斜杠命令**：此前 ↑/↓ 只回溯会话历史里的普通用户消息，`/market`、`/model`、`!ls` 这类**不写入 `agent.Initial`** 的输入敲过就没了，得重新手打。现在 TUI 维护独立的 `inputHistory`（`tuiModel.recordInput`），记录本会话**所有**提交过的原文（普通消息、`/` 斜杠命令、`!` 本地命令、排队/steer 的消息），↑ 即可调回重发。
  - 相邻重复不重复记录；上限 500 条（超限丢最旧）。
  - 启动时用会话历史里的普通用户消息预填，续接会话后旧提问依然可回溯。
  - `recentUserMessages()` 优先读 `inputHistory`，未预填时回退原 `agent.Initial` 提取逻辑（单测直接构造 `tuiModel` 的场景不受影响）。

## [未发布] — 2026-12-07 内置云技能市场插件 skill_market

### ✨ 新增

- **内置插件 `skill_market.ts`**：把 [SkillHub](https://api.skillhub.cn)（公开免鉴权的云技能市场）接进 mizar，随二进制发布（`go:embed` 自动释放到 `~/.mizar/extensions`，只补缺不覆盖）。
  - `market_skill_search {q?, category?, page?, pageSize?}` —— 关键词搜索；空 `q` 时按下载量列热门。
  - `market_skill_show {slug}` —— 版本、下载/安装量、分类、安全报告、文件清单、付费定价。
  - `market_skill_install {slug, dir?, force?}` —— 拉文件清单整包安装到 `~/.mizar/skills/<name>/`（含 `assets/`、`references/` 子目录），技能系统自动发现，装完即用。
  - 网络统一走宿主 `http_request`（Go 原生 HTTP，自动跟随 302 → COS、无 fork 开销，实测单包秒级）；仅二进制文件（png/jpg/zip/pdf…）回退 `curl` 直落盘，避免字符串通道损坏字节。
  - 家目录用 `env("MIZAR_HOME") || env("HOME")`，不硬编码 `/root`；slug 与文件路径均做 `..`/绝对路径校验。
  - 工具命名不带厂商前缀；付费技能（`channelPricing`）文件可读但仅限自用，商用需查 `securityReports` / `sourceUrl` 许可。
  - **TUI 斜杠命令 `/market`**（给人用的交互路径，不必让模型代劳）：
    `/market <关键词>` 搜到带编号的清单 → `/market install <编号>` 直接装；另有 `/market hot`（按下载量列热门）、`/market show <编号|slug>`（看详情）。编号→slug 的映射缓存在 `~/.mizar/skill-market/last-search.json`，跨命令可用。
  - **`/market install` 支持一次装多个**：`/market install 1 2 3` 或 `/market install 1,2,3`，逐个安装并汇总「成功 N 个 / 失败明细」，单个失败不影响其余。自定义目录名改用 `--dir <名>`（仅单目标；旧写法 `install 1 目录名` 仍兼容）。命令超时相应放宽到 300s。
    （TUI 现有 ↑↓ 选择器是 `/model` 专用、硬编码在 `modelPicker`，插件侧弹不出；编号方式零侵入且交互成本只多敲一个数字，后续如需要再在 TUI 侧通用化 picker。）
  - **插件命令的执行超时与即时提示可声明**：此前插件命令一律沿用 TUI 的 5s 默认超时，网络型命令（技能市场搜索实测 5.5–6s）必然被判定超时且毫无反馈。现在 `plugins.Command` 带 `Timeout`/`Ack` 字段，插件可在命令函数注释里用 `@timeout 90s`、`@ack 正在访问技能市场…` 声明；未声明时默认 **60s**（`defaultPluginCmdTimeout`），不再是 5s。三个命令注册点（启动、`/plugins` 启停、热重载）统一走 `pluginAgentCommands(pm)` 转换，不再各自手抄字段。

## [未发布] — 2026-12-04 MCP 授权场景不再乱撞：错误带出授权地址 + 新增 open_url 工具

### ✨ 新增

- **`open_url` 内置工具**：`{url, print_only?}`，用系统默认浏览器打开 URL
  （Linux `xdg-open`、macOS `open`、Windows `rundll32 url.dll,FileProtocolHandler`），
  只接受 http/https。用于把 OAuth 授权地址一步交给用户。

### 🐛 修复

- **MCP 遇到 OAuth 授权时「不聪明」**：此前 stdio server 的 stderr 被 `io.Discard` 直接丢弃，
  HTTP 401 也只回一句 `mcp http 401: ...`，模型拿不到任何授权线索，只能反复重试甚至尝试
  用浏览器自动化替用户登录。现在：
  - stdio 传输**保留 stderr 尾部**（8KB 环形缓冲，`StderrTail()`），`mcp_call` 失败/`isError`/握手
    失败时把它附在错误里——授权提示与 URL 通常就打在 stderr。
  - HTTP 401/403 返回新的 `mcp.AuthError`，带出 `WWW-Authenticate`、`Link` 头与响应体片段，
    `AuthURL()` 可解析出授权/资源元数据地址；错误文案明确写「交给用户授权，不要浏览器自动化、不要重试」。
  - stdio 子进程退出（stdout EOF）时立刻唤醒所有等待中的 RPC 调用并报「server 已退出」，
    不再让每次调用干等 30s 超时（授权失败类 server 常直接退出）。
- **系统提示补充「需要用户授权时（OAuth / 登录）」一节**：明确 401/403、`WWW-Authenticate`、
  「请访问某 URL 完成授权」出现时，正确做法是用 `open_url` 或直接打印地址交给用户本人完成授权。

## [未发布] — 2026-12-04 默认模型更名为 deepseek-flash

### 🔧 变更

- **默认模型名 `deepseek-v4-flash` → `deepseek-flash`**：`-model` 命令行默认值
  （`cmd/mizar/main.go`）、上下文窗口预置表键名（`internal/config/config.go`）、
  ACP CLI 别名表键名（`extensions/acp_cli.ts`，映射值仍为 `deepseek-v4.1-flash`）、
  Web UI 输入框占位符与 README/docs 示例文案同步更新，相关测试用例一并改名。
  旧名 `deepseek-v4-flash` 不再出现在仓库中。

## [未发布] — 2026-12-01 任务书 + 系统级定时任务（Linux cron / Windows schtasks）

### ✨ 新增

- **任务书**：`~/.mizar/taskbooks/*.md`，frontmatter 写 `name/schedule/workdir/model/enabled`，
  正文即 Agent 任务内容；支持 `every/daily/weekly/monthly/@hourly…` 与 5 段 cron。
- **系统级调度（B 方案）**：mizar 不常驻，注册时写入操作系统调度器
  （Linux 用户 crontab，标记块隔离不破坏原有条目；Windows `schtasks` 的 `Mizar\<name>` 任务），
  到点由系统拉起 `mizar -taskbook <文件>`。
- **运行记录**：每次执行写 `~/.mizar/taskruns/<任务>/<时间>.json`（状态、耗时、最终输出、
  工具调用轨迹），同时以独立会话落盘，可用 `-session` 续接或导出。
- **查看**：`mizar -tasks`、`mizar -taskbook-show <name>`、斜杠命令 `/tasks`、
  内置工具 `task_list`（沙箱内只读）。
- **管理**：`mizar -taskbook-add <name|path>` / `-taskbook-remove <name>`（注销保留任务书文件）。

## [未发布] — 2026-11-30 自定义 User-Agent 覆盖模型探测、MCP 与插件请求

### 🐛 修复

- **自定义 UA 此前只作用于 LLM 对话请求**：`/model` 拉模型清单、上下文窗口/思考模式探测、
  HTTP 类 MCP server、插件 `http_request/http_get/http_post`、`/checkupdate` 仍以
  Go 默认 UA 出站，网关侧看到的客户端标识不一致，按 UA 做识别/限流的网关会出现「对话正常、
  列模型被拒」这类割裂现象。
- 现在上述路径统一读取当前 `user_agent` 配置：`config.ListModels / ProbeContextWindow /
  ProbeThinking` 增加 UA 参数；`MCPRegistry.SetUserAgent` 与 `mcp.HTTPTransport.SetUserAgent`
  把 UA 注入 MCP 请求（显式配置的 headers 仍可覆盖）；插件 HTTP 与检查更新跟随主客户端 UA。
- `/config user_agent`、`/reload` 改动后即时同步到 MCP 注册表，无需重启。

## [未发布] — 2026-11-30 内置浏览器驱动（browser_use 插件）

### ✨ 新增

- **`internal/engine/browserbridge.go`**：零依赖的 CDP（Chrome DevTools Protocol）客户端，
  直接复用仓库已有的 `gorilla/websocket`，**不引入 chromedp/puppeteer，不下载 100MB 内核**。
  自动发现客户机已有的 Chrome / Chromium / Edge / Brave（PATH + 各平台常见安装路径），
  以 `--remote-debugging-port=0` 启动或通过 `attachPort` 附加到已运行的浏览器；
  **Firefox 明确拒绝**（其远程调试走 WebDriver BiDi，与 CDP 不兼容），不再让用户干等启动超时。
- **新宿主函数**（12 个）：`browser_open / browser_goto / browser_eval / browser_click /
  browser_type / browser_snapshot / browser_html / browser_screenshot / browser_tabs /
  browser_new_tab / browser_wait / browser_close`，已登记进 `docs/host-funcs.md` 与 `doc_get`。
- **`internal/assets/extensions/browser_use.ts` 内置插件**：单个 `browser_use` 工具，
  按 `action` 分发（open/goto/snapshot/text/click/type/eval/html/screenshot/wait/tabs/new_tab/close），
  go:embed 进二进制，**首次运行随其它内置插件自动释放到 `~/.mizar/extensions/`，解压即用**。
  会话由插件内部保存，open 一次后续动作免传 sessionId。
- **内置技能 `internal/assets/skills/browser-use/SKILL.md`**：说明何时用、推荐流程（goto→snapshot→操作→wait→验证）与踩坑点，同样随二进制释放。
- 跨平台启动参数：root 下自动加 `--no-sandbox`，Windows/macOS 走各自安装路径探测；
  临时 profile 在会话关闭时清理，`attachPort` 模式只关标签页不杀用户浏览器。

### 🧪 测试

- `internal/engine/browserbridge_test.go`：真启动本机浏览器跑 goto/eval/click（CSS + `text=` 文字匹配）/
  type/snapshot/screenshot/tabs/new_tab/wait/close 全流程（无浏览器自动跳过）。
- `internal/plugins/browser_use_plugin_test.go`：经插件层 `tool_browser_use` 走一遍动作分发。

## [未发布] — 2026-11-30 修复 TUI 复制「提示成功但系统剪贴板为空」

### 🐛 修复

- **拖选/拷贝模式复制在 SSH 下不生效**：原先 TUI 里为避免转义序列残留在屏幕上，
  完全禁用了 OSC 52；而远端没有 xclip/xsel/powershell 时外部同步全部失败。
  界面仍显示「已复制到剪贴板」，实际只有 mizar 内部缓冲有内容，
  到别的软件里粘贴自然什么都没有。
  现在 TUI 下改经 tcell 的 `Screen.SetClipboard` 发 OSC 52——走 tcell 自己的
  输出通道，不会留下残尾，SSH/终端模拟器支持时即可同步到本地剪贴板；
  外部通道确实不可用时提示改为「已复制到 mizar 内部剪贴板」，不再谎报成功。

## [未发布] — 2026-11-25 Mizar 可作为 HTTP MCP Server

### ✨ 新增

- **`POST /mcp`（MCP Streamable HTTP）**：把已注册的内置 + 插件工具暴露给
  Claude Desktop / CodeBuddy / Cursor 等 MCP 客户端，支持 `initialize`、`ping`、
  `tools/list`、`tools/call`；通知返回 202，未知方法 `-32601`。
- **强制 `--token`**：MCP 客户端没有 cookie 登录通道，token 为空时 `/mcp` 直接 403；
  工具执行目录为服务端启动工作目录（`--workdir`）。
- **`upload_file` 内置工具**：`{path, content, encoding?: text|base64}`，支持二进制
  （base64 自动忽略空白）、自动建父目录、越界拒绝；MCP 客户端用它上传文件。
- 使用说明见 `docs/mcp-server.md`；`/admin/routes` 与 OpenAPI 已登记该端点。

## [未发布] — 2026-11-25 Web UI 文件上传与 per-conv 工作空间

### ✨ 新增

- **Web UI 文件上传**：输入框 📎 / 拖拽 / 粘贴文件上传到运行 Mizar 的服务器磁盘；
  顶栏 📁 打开「本会话工作空间」面板，可列文件、下载、删除，上传带进度条。
- **按会话隔离的工作空间**：文件落在 `<root>/<convID>/`，根目录默认
  `~/.mizar/workspaces/`（开箱可用），设置面板可改成其它绝对路径；删除会话联动清理目录。
- **文件工具 per-call cwd**：`plugins.Tool` 新增可选 `RunInDir`，`Manager.CallInDir`
  把会话目录作为参数传给工具（不是全局 cwd，跨会话并发互不干扰）；
  `read`/`write`/`edit`/`ls`/`grep`/`find`/`repo_map`/`bash` 都锚到该目录，
  `../` 越界被拒。非 Web 入口 cwd 为空，行为完全不变。
- 5 个新端点：`/web/api/workspace/{root,files,upload,download,file}`（见 `docs/api.md`）。

## [v0.8.12] — 2026-11-20 MCP 配置独立成文件 + 配置写回防覆盖

### 🐛 修复

- **MCP 配置写错会连累 LLM 渠道配置**：`config.json` 里 `mcp_servers` 类型写错（写成对象、
  `timeout` 写 `"30s"` 等）会让整份配置解析失败 —— 启动时静默回退默认网关，看起来就像
  「渠道配置被破坏了」。现在：
  - 配置改为逐字段解析，坏字段只跳过并打印 `⚠ 配置字段解析失败`，其余字段照常生效
  - 整份文件解析失败时启动日志明确告警「已回退默认渠道」，不再静默
  - `MCPServerConf` 宽容解析：`timeout` 支持数字 / `"30s"` / `"2m"`，`args` 支持空格分隔字符串
- **写回配置会整份覆盖**：`/provider`、`/model`、`/save`、WebUI 供应商接口、`-serve` 首次生成
  密码等处，原先在 `Load` 失败后拿空配置继续保存，会把 providers/mcp/hooks 全抹掉。新增
  `config.LoadForWrite`：解析失败或存在坏字段时拒绝写回并说明原因。
- **nil 指针崩溃**：多处 `cfg, _ := config.Load(...)` 后直接取字段，配置损坏时 panic。

### ✨ 变更

- **MCP 配置独立为 `~/.mizar/mcp.json`**（与 `config.json` 隔离，改坏不牵连渠道配置）：
  - 接受 `[...]` / `{"mcp_servers": [...]}` / `{"mcpServers": {...}}` 三种写法
  - 兼容旧位置：`mcp.json` 不存在时回退 `config.json` 的 `mcp_servers`
  - `/mcp add|remove` 写入 `mcp.json` 后立即生效（顺带迁移并清空旧字段）

## [未发布] — 2026-11-15（夜·七）插件命令合并为 /plugins

### ♻️ 重构

- **四个分散的插件命令合并成一个 `/plugins`**（原 `/list_plugins`、`/enable_plugin`、
  `/disable_plugin`、`/reload_plugins`）——它们本来就是「同一个对象（插件）的四种动作」，
  平铺在 `/help` 里要求用户先记住动作再回忆命令名。现在统一为：
  - `/plugins` 列出（✅ 已加载 / ⛔ 已禁用 / ⚠️ 加载失败）
  - `/plugins enable <名>` 启用（取消禁用并加载）
  - `/plugins disable <名>` 禁用（卸载并持久化到 `.disabled.json`）
  - `/plugins reload` 重载全部（已禁用的保持禁用）
  - `/plugins info <名>` 查看该插件导出的工具与命令（新能力）
  - `/plugins <名>` 直接看详情（直觉行为）
- 与 `/skills`、`/permission`、`/trust`、`/memory` 已形成的「/命令 + 子命令」惯例一致。
- **旧命令名全部保留为兼容别名**（参数位置不同，别名内部补上隐含子命令：
  `/enable_plugin X` → `enable X`），老脚本、文档、技能里的写法继续有效。
- 新增 `internal/.../pluginscmd_test.go` 7 项测试（列出/启停/重载/详情/别名/裸名/缺参数）。

## [未发布] — 2026-11-15（夜·六）项目技能沉淀 + 子代理续跑 + 自学习节奏 + 插件安全面

> 来源：hermes 新版本对比里值得吸纳的设计（详见 `docs/hermes-update-2026-11-15.md`）

### ✨ 新增

- **项目技能沉淀**：和一个项目聊过之后，后台复盘把它总结成 `project-<目录名>` 技能，
  **写进全局技能库**（`~/.mizar/skills/`），下次在同项目里开工时一加载即恢复相关记忆。
  - 复盘提示词带「当前项目路径 + 本项目技能名 + 该技能现有内容」（read-before-write）
  - 已存在 → `update_skill`（增量合并，绝不丢旧内容）；不存在 → `new_skill`
  - `new_skill` 遇已存在文件直接跳过——后台复盘不会冲掉用户手写的技能
  - 写入后自动重载技能索引，**当轮即生效**
- **子代理续跑**（`delegate_task {"action":"continue","id":"sub-3","message":"..."}`）：
  给已终态的子代理追加一轮，沿用原 role/model/working_dir，带着上一轮对话历史继续
  （`Agent.OnTranscript` 留档 → `transcriptForPersist` 裁剪 → 灌进 child.Initial）
- **自学习节奏双计数器**（`ReviewSignals`）：记忆看用户轮数、技能看工具迭代数，
  不再混用一个计数器；`HookContext.ReviewSignals` 在 StepEnd 提供只读快照
- **插件安全能力面**：
  - `redact_text` / `redact_text_phone` 宿主函数（插件可脱敏工具结果）
  - 宿主函数调用预算（`hook_budget(n)` + `SetHostBudget`）：挡「一次回调调一万次」
    这类超时挡不住的数量放大，只计量有 I/O 的 11 个函数

## [未发布] — 2026-11-15（夜·五）修复审计发现的 8 个「假功能」

> 主题：**功能兑现审计与修复** —— 详见 `docs/audit-feature-gaps.md`。

### 🐛 修复（均为「文档/注释/配置声称有、实际没接线」）

- **BackgroundReview 后台自学习完全失效**：`Advance()` 依赖 `running` 标志，而 `Start()` 全仓零调用 → 该功能从未工作。改为只看配置（`Enabled()`），删掉无用的常驻 loop/Start/Stop；新增 `OnMemory` 回调写结构化 MEMORY.md（此前 `MemoryFile` 从未赋值，写记忆那半也不生效）。
- **技能禁用被错当成工具禁用**：`pm.SetDisabledTools(stats.DisabledNames())` 传的是技能名、屏蔽的却是工具注册表，且技能渲染完全不看禁用名单 → 「禁用技能」实际无效。现 `skills.Manager` 自带 disabled 过滤（`All`/`RenderIndex`/`RenderAll`），`skill` 工具也会拒读禁用技能；新增 `/skills` 命令（list/disable/enable/stats）—— 周报里写着「回复禁用 xxx」但此前没有任何解析实现。
- **子代理不压缩上下文**：头注释称「自带压缩/纠错」，实际 `Compactor`/`Tuner` 恒为 nil → 长任务子代理撞上下文上限直接失败。现注入之；`Tuner` 用新增的 `Clone()`（复制配置 + 清零计数），避免与主代理共用计数被每轮 `Reset` 干扰。
- **删会话不释放 Agent**：`agentPool.drop` 零调用 → `byConv` 只增不减（每实例持 Initial 历史）。DELETE 分支接上。
- **子代理句柄只增不减**：新增 `maxRetainedSubagents=200` + 按创建序淘汰终态句柄（运行中的一律保留）。
- **WebUI 缓存未命中提示是空操作**：`setCacheMissEnabled` 体为 `_ = v`，前端连开关都没有。现真接线 + 前端下拉 + `agent.SetCacheMissNoticeEnabled` 进程级开关。
- **Server 无优雅退出**：`Server.Shutdown` 全仓零调用、无信号处理 → Ctrl+C 直接杀进程。现注册 SIGINT/SIGTERM，5s 超时优雅关闭 + 关索引。
- **GoalGate 重试上限/失败指纹只有字段无逻辑**：新增 `RunGateFull` 维护 `Attempts`/`LastFailedFP`（工作区指纹变化则重置），耗尽后停止自动续跑并给明确提示，不再让模型空转。

### 🧹 清理

- 删除死代码：`evtLog.nextSeq`、`Agent.toolManager`、`builtins.EnsureSessionsDir`。
- 保留但已在注释里说明：`AllHookSpecs`/`extractAssistantText`（被测试/文档引用）、技能统计混记工具调用（有参考价值）。

## [未发布] — 2026-11-15（夜·四）

> 主题：**学习闭环三件套** —— 技能图谱+反思（H-7）、会话全文搜索（H-1）、待办压缩后重注入（H-2），均对齐 Hermes Agent。

### ✨ 新增

- **会话全文搜索（H-1，`internal/sessionsearch` + `session_search` 工具 + `/search`）**
  - SQLite FTS5 增量索引（`~/.mizar/sessions/search.db`），`tokenize=trigram` 中文/英文子串均可命中；按文件字节偏移只索引新增行，删除的会话自动清索引。
  - 只索引可读内容（user/assistant/摘要/工具调用参数），工具长输出与压缩/fork/subagent 元数据行跳过；短词（<3 字符）自动退化 LIKE。
  - 四模式合一工具：`{query}` 搜索 / `{session_id,seq}` 上下文窗口 / `{session_id}` 整段 / `{}` 列表。
  - 实测：105 会话 / 7575 条消息入库，`hermes`/`压缩`/`todo` 等中英文查询均正常。
- **待办压缩后重注入（H-2）**
  - `builtins.RenderForInjection`：只渲染 pending 待办（完成项不注，防模型重做已完成的工作）。
  - `Agent.TodoInject` 回调，Compactor 真正压缩成功后立刻把待办注入消息流（普通 user 消息，不参与 todo 回放）。
  - 修真实缺陷：此前压缩摘要吃掉 todo 结果后，模型会「忘记」还有多少事没做完。
- **技能图谱 + 反思（H-7，`internal/learninggraph` + `internal/reflect` + `/learn`）**
  - 图谱：技能为节点（使用次数/分类/创建者）、`related_skills` frontmatter 为显式边、结构化记忆为记忆节点，记忆↔技能用中英混合 2-gram 词法重叠连边（阈值 ≥2 分，滤掉单字偶然重叠）；输出密度统计（孤立节点占比/分类分布/agent 创建数）。
  - 反思（纯启发式，不依赖 LLM）：孤岛技能、高频工具模式、记忆与技能脱节、大量技能从未使用 四类可执行洞察；另含 `DistillPrompt` 供有辅助模型时进一步蒸馏。
  - 命令：`/learn graph`（文本树）/ `/learn reflect` / `/learn json`。
  - 技能加载器新增 frontmatter 字段：`related_skills`、`created_by`。

## [未发布] — 2026-11-15（夜·三）

> 主题：**项目信任（P-5）+ HTML 导出（P-6）+ 图片读取（P-7）**。

### ✨ 新增

- **项目信任 Project Trust（P-5 简化版，`internal/trust`）**
  - `~/.mizar/project_trust.json` 记录 path → trusted/denied；`ProjectResources` 发现工作目录（向上查找）的 AGENTS.md/.cursorrules/USER.md 与 .mizar/prompts。
  - 首次进入含项目级资源的目录询问一次（交互环境 y/N；非交互 headless 按拒绝处理，不阻塞启动）。
  - 未信任：跳过项目级 AGENTS.md 注入（`context.LoadContextFilesAllowing` + `Agent.ContextAllow`）与项目级 `.mizar/prompts` 加载（防克隆仓库注入斜杠命令）。
  - `/trust` 命令：查看记录 / `reset` 重问。
- **会话导出 HTML（P-6，`internal/exporter`）**
  - 单文件自包含（内联 CSS、无外部 JS/CDN，内网离线可用）；用户/助手/工具/摘要分区渲染；工具调用与结果折叠为 `<details>`；``` 代码块极简关键字高亮；全部文本 HTML 转义（防 XSS）。
  - `mizar -export -session <id>` / `-export -c`（跨作用域短 ID 匹配）+ `-export-out`；`/export [路径]` 命令导出当前会话。
- **图片读取（P-7，opt-in `config image_read=true`）**
  - read 工具遇图片文件（png/jpg/jpeg/gif/webp/bmp，≤8MB）不再走文本，而是把图片入队（`agent.PushPendingImage`）；Agent 每轮 LLM 请求前把队列挂到最后一条 user 消息（`attachPendingImages`），LLM 层编码为 OpenAI 多模态 content 数组（`data:` URI）。
  - 需多模态网关；默认关闭，避免向非多模态端点发送 content 数组。单轮上限 8 张。

## [未发布] — 2026-11-15（夜·续）

> 主题：**worktree 隔离（C-8）+ 延迟工具加载（C-9）**。

### ✨ 新增

- **git worktree 隔离（C-8，`internal/worktree` + 工具）**
  - `worktree_create` / `worktree_leave` / `worktree_list`：全走 git 官方命令（`add -b` / `remove [--force]` / `list --porcelain`），不删分支、不 merge；默认路径 `<repo>.worktrees/<branch>`。
  - **working_dir 真正生效**（配套修复）：`delegate_task.working_dir` 此前只写子 Agent 的提示锚点，bash/read/write/grep/find/ls 仍按进程 cwd 解析 → 隔离形同虚设。新增 `internal/agent/workdir_wrap.go`：子代理工具按工作目录包一层（bash 前置 `cd "<dir>" && `，路径类参数锚定相对路径），仅作用于子代理，不影响主代理与并发会话。
- **延迟工具加载（C-9，`internal/agent/tool_index.go`）**
  - `config.json tool_inject_mode=index` 时，系统提示与 tools 清单只含核心工具，其余工具只列索引（名称+一句话描述，静态缓存友好）。
  - `tool_search` 工具：按 names/query 加载被推迟的工具，会话内保持可用；`ActiveTools()` 只发核心 + 已加载。
  - 会话级已加载集合随 Agent 实例隔离（Clone 继承模式不继承集合）。

## [未发布] — 2026-11-15（夜）

> 主题：**结构化长期记忆** —— 四分类 MEMORY.md 每会话自动注入（C-7，对齐 CodeBuddy）。

### ✨ 新增

- **结构化记忆包 `internal/memory`**（新增）
  - `~/.mizar/memory/MEMORY.md` 单文件，固定四分类 `## user / ## feedback / ## project / ## reference`，一行一事实；未知分类归 reference、章节外散条目忽略、换行折叠为单行（保持文件结构不被破坏）。
  - `Store`：`Add/Remove/Clear/List/Count/Render`，原子写（临时文件 + rename），并发加锁（Web 多会话安全），同分类重复条目幂等。
  - `Render()` 生成注入段：上限 200 条 / 8000 字节，超限截断并提示完整见 MEMORY.md。
- **自动注入**（`internal/agent/loop.go`）
  - `Agent.MemoryPrompt`（volatile 层，与技能索引同级）参与系统提示构建；`SetMemoryPrompt` 写入后失效缓存，新事实当轮即可见；`Clone` 复制该字段。
- **memory 工具 + `/memory` 命令**（`internal/builtins/memory_tool.go`、`cmd/mizar/main.go`）
  - 工具 `memory`：action `add/list/remove/count`，写后回调刷新注入段。
  - 命令 `/memory`：查看 / `add <类别> <内容>` / `rm <类别> <序号>` / `clear [类别]`。
- **配置**：`config.json memory_enabled`（nil=默认开启）可关闭自动注入（工具仍可用）。

### 📝 说明

- 与 memory 插件（HMEM 语义检索）分工互补：插件面向海量记忆按需检索，本包面向小而精、每会话必见的固定分类事实。

## [未发布] — 2026-11-14

> 主题：**子代理权限门禁** —— PermissionMode 四模式 + 逐工具分级审批，主/子代理一条链路全覆盖（GAP-S2/C-5，对齐 Claude Code PermissionMode）。

### ✨ 新增

- **权限门禁 PermissionGate**（`internal/agent/permission.go`，新增）
  - 四模式：`auto`（出厂默认 = 现行为零破坏）/ `default`（只读放行，写类 + bash 危险命令需确认）/ `acceptEdits`（写类放行，bash 危险命令需确认）/ `plan`（只读放行，写类直接拒绝不询问）。
  - 风险分级：write/edit/skill_manage/win32 操作类 = 写类；bash 走**命令级**危险匹配（rm -rf、mkfs、dd of=/dev/、git push --force、curl|sh 等 12 条正则，宁可漏报不误报）；其余工具一律放行（含插件/MCP/delegate_task——委派不落盘，风险由子代理内逐工具把关）。
  - 确认复用 `ask_user_question` 同一弹窗通路（TUI/interactive/Server 零改动）；gate 内串行化审批（TUI askPending 单槽不覆盖）；「本会话允许」缓存键序无关、容量 100 FIFO、不持久化（避免「昨天批准的 rm -rf 今天静默通过」）。
  - headless 无交互环境：需确认操作一律拒绝（fail-safe），拒绝文案给模型三条出路。
- **runOneToolCall 执行前审批**（`internal/agent/loop.go`）
  - `Plugins.Call` 之前 Authorize；拒绝按 guard 终止分支形状回填成对 tool call/result 消息（无孤儿 tool_calls 触发上游 400），`controlNextStep` 跳过本批剩余调用；被拒调用落会话历史（OnToolExchange）。
- **子代理继承 + 全量接线**（`internal/agent/subagent.go`、`clone.go`、`cmd/mizar/`）
  - 子代理与主代理共用同一 gate 实例：`/permission` 切换对所有会话/子代理即时生效；子代理里的确认与主代理共用串行化审批，TUI 单槽弹窗不互相覆盖。
  - `config.json` 新增 `permission_mode` 字段（空=auto）；`/permission` 命令：查看 / 切换（内存即时生效 + 持久化）/ `reset` 清审批缓存。
- **/subagents 内部命令**：查看子任务列表与状态（批次/模型/步数/结果摘要，运行中含最近一步进度）。
- **todo 依赖**：`blocked_by` 前置依赖，完成前置自动解锁后继、跳序完成提醒、re-open 自动恢复等待；随会话回放持久化。
- **子任务进度上报**：`OnStep` 实例级回调 → 句柄 `progress` 缓冲（最近 20 条）→ `get_subagent.progress` / `/subagents` 进度行；`OnProgress` 推送（TUI 状态栏 + WebUI `/ws` `subagent_progress` 事件）。
- **委派工具参数宽容剥壳**：模型把参数包一层 `{"args":...}` 时自动剥壳（并发实测回归：曾致 `get_subagent: id required` 死循环）。

### 🐛 修复

- **`sleep(ms)` 宿主函数从未注册**（`cmd/mizar/main.go`）：`host.Sleep` 一直未赋值，插件只能拿 powershell.exe 模拟休眠，Linux 上必然 exit 127（win32api 插件实测报 GoError: exit status 127）。现原生 time.Sleep（上限 60s）。

## [v0.8.6] — 2026-11-14

> 主题：**工具调用历史落盘** —— 刷新 Web 界面后不再只剩一问一答。

### 🐛 修复

- **Agent 模式下打断被误报成「排队」**（`internal/server/server.go`）
  - 根因：`runLiveFor(conv)` 只查 `agent.Running()`，漏了 `busyRun` 那个窗口。
    `acquireRunFor` 成功到 `agent.Run()` 真正置 `runActive` 之间有一段空档
    （首个 LLM 请求还没返回时最典型），这段里 `Running()` 仍是 false，
    但这一轮早已开始、steer 完全能生效 → `/web/api/steer` 返回
    `running:false`，前端据此显示「排队」。
  - v0.8.2 修过全局 `runLive()` 的这个坑，**按会话判断的 `runLiveFor` 当时漏了**。
  - 修法：新增按会话的 `busyConvs` 集合（`busyRun` 是全局布尔，多会话并发下
    会让「A 刚起步、B 空闲」被误判成 B 也在跑），`runLiveFor` 优先查它。
- **普通对话模式的提示不诚实**（`webui/app.js`）
  - chat 模式是一次 `AIChatStream` 调用，没有 Agent 循环去 `drainSteer()`，
    steer 存进去没人消费，所以该模式**确实只能排队**。
  - 但原来只提示「已排队，本轮结束后自动发送」，用户明明选了「打断」看到这句
    会以为功能坏了。改为「普通对话无法中途注入，已排队…（切到 Agent 模式可打断）」。
- **`/web/api/chat` 未占会话锁**（`webui.go`）
  - 普通对话只 `markRunning`，不 `acquireRunFor`，导致 `busyRun` 不置位、
    steer 判定失败，且同一会话并发两次 chat 会把历史写乱。补上锁与 409。

### ✨ 新增

- **工具调用过程落盘**（`internal/server/webstore.go`、`webui.go`）
  - 此前 Agent 模式只落盘 `user` 提问和最终 `reply`，中间所有工具调用/输出
    只存在于内存与 WS 事件流里，**页面一刷新全丢**。
  - `convMessage` 新增 `Kind` / `Tool` / `Args` / `Reason` / `Result` / `Err` 字段。
  - **不引入 `role: "tool"`**：OpenAI 协议要求 tool 消息必须紧跟带 `tool_calls`
    的 assistant 消息，裸存进上下文会被上游 400。改用 `kind: "tool"` 标记为
    纯展示消息，注入 LLM 时按 `isText()` 过滤掉。
  - `Kind` 为空视为 `text`，旧数据零迁移兼容。
- **模型说明文字（reason）单独存字段**
  - 模型调用工具前那句「我先看一下这个文件」是意图陈述，与工具真实输出语义不同，
    分字段保存、分区域显示（reason 一行 + 🔧 参数 + ↳ 结果）。
- **Agent 模式挂 `OnToolExchange`**：每次工具交换按执行顺序落盘。
- **落盘截断**：`args`/`result` 上限 4000 字节、`reason` 上限 2000，
  超长标注「已截断，原长 N 字节」，防止读大文件/长命令输出把 `webui.json` 撑爆。
- **前端历史回放**（`webui/app.js`）：新增 `appendToolStep`，与实时
  `onToolCall`/`onToolResult` 视觉一致；工具执行失败整行染红（`.pstep-err`）。

### 🧪 测试

- `runlive_for_test.go` 新增 3 项：窗口期 `runLiveFor` 为 true、按会话隔离
  （A 忙不能污染 B）、空 convID 走全局。**反向验证过**：去掉 `isBusyConv`
  后前两项当场变红，恢复后转绿。
- `toolhistory_test.go` 新增 6 项：落盘持久化、失败记 `err`、超长截断、
  **工具消息不进 LLM 上下文**、`/web/api/conversation` 完整返回、旧数据兼容。
- 真实上游端到端验证（隔离实例 + 璇玑网关，非 mock）：
  - 工具调用：跑「用 bash 执行 echo HELLO_TOOLTEST」→ `webui.json` 落 3 条
    （user / assistant+kind=tool 含 reason/args/result / assistant text）。
  - 打断：发起三步任务后 1.2s 连发 3 次 steer → **全部 `running:true`**
    （修复前窗口期会返回 false），日志见 `query.steer ... content=补充说明3`，
    三条均落盘且被模型消费。
- 全仓回归 **958 passed**（`context` 包 2 项为环境相关的既有失败）。

---

## [v0.8.5] — 2026-11-14

> 主题：**技能文件夹分类** —— 技能多到几十个时不再挤成一坨，按领域分组。

### ✨ 新增

- **技能分类目录**（`internal/skills/skills.go`）—— 对齐 Hermes 的
  `skills/<category>/<name>/SKILL.md` 布局：
  - `Skill` 结构新增 `Category` 字段，从相对路径推导（`devops/x/SKILL.md` → `devops`）。
  - `LoadAll` 支持三种布局混用：顶层 `<name>.md`、`<name>/SKILL.md`（未分类）、
    `<category>/<name>/SKILL.md`（分类）。
  - **分类即目录，不写进 frontmatter** —— 单一事实源，避免两处不一致。
  - 分类目录自身不含 `SKILL.md`，不会被误当成技能（只扫一层子目录）。
  - 新增 `Manager.Categories()`（去重排序的分类清单）、`Manager.AllByCategory(cat)`。
  - `RenderIndex` 注入时带 `[devops]` 前缀，模型可按领域筛选后再 `read`。

- **`skill_manager` 工具支持分类**（`internal/builtins/skill_manager_tool.go`）：
  - `create` 新增 `category` 参数，落到 `<baseDir>/<category>/<name>/SKILL.md`；
    不传时行为与旧版完全一致。
  - `locate()` 统一解析技能路径：`edit`/`patch`/`delete` 传裸名会自动在分类目录里找，
    也支持 `devops/docker-ops` 或 `devops:docker-ops` 显式指定。
  - `list` 按分类分组显示（`[devops]` / `[未分类]`），`list {"category":"devops"}`
    只看某一类。
  - `delete` 删技能目录后若分类目录空了会自动清理，不留空壳。
  - **防目录穿越**：`name`/`category` 含路径分隔符或为 `.`/`..` 直接拒绝。

### 🧪 测试

- `internal/skills/category_test.go` 新增 5 项：分类加载、分类目录不被误判为技能、
  索引带分类、`Categories()` 去重排序、`AllByCategory` 过滤。
- `internal/builtins/skill_manager_category_test.go` 新增 4 项：带分类创建落盘、
  list 分组与过滤、分类技能的 edit/patch/delete、目录穿越拒绝。
- 全仓回归 **949 passed**（`context` 包 2 项为环境相关的既有失败）。

### 📄 文档

- `README.md` 技能系统章节补充分类目录布局、创建/读取用法与兼容说明。

---

## [v0.8.4] — 2026-11-14

> 主题：**自定义前端 + 路由注册表** —— 改前端不用重编译；端点清单有了单一事实源。

### ✨ 新增

- **Web UI 前端外部化**（`internal/server/webui.go`、`internal/config/config.go`）
  - 前端来源按优先级解析：`config.json` 的 `web.frontend_dir` > `~/.mizar/webui/` >
    内嵌 embed（fallback）。外部目录**必须存在且含 `index.html`** 才采纳，否则自动回退
    embed，行为与旧版完全一致。
  - 外部目录用 `os.DirFS` 每次请求现读——**改 HTML/JS/CSS 即时生效，不必重启服务、
    不必重编译二进制**。
  - 新增 `mizar -webui-out [dir]`：把内嵌前端释放到外部目录（`-` = `~/.mizar/webui/`），
    用户拿到文件即可改。
  - 新增 `GET /web/api/frontend`：返回当前前端来源 `{"source":"dir|embed","dir":"...","version":"..."}`。
  - 启动日志标明来源：`webui: 使用外部前端目录 /path（改动文件即时生效，无需重编译）`。

- **路由注册表**（`internal/server/routemeta.go`）
  - 全部静态端点收进一张 `routeTable`（分组/方法/路径/鉴权/开关/说明），
    `mux.HandleFunc` 与之一一对应；新增端点必须同步登记。
  - 新增 `GET /admin/routes`（Bearer）：机器可读全量清单，**含插件 `rpc_*` 动态端点**
    （每个方法出 `/rpc (method=rpc_x)` + `/ext/x` 两条）。
  - 新增 `mizar -gen-openapi [-gen-openapi-out path]`：从注册表生成 `docs/openapi.json`
    （OpenAPI 3.0.3），与 `docs/api.md`、`/admin/routes` 同源，不再手写漂移。
  - 生成物只含静态端点；插件动态端点随运行环境变化，走 `/admin/routes` 取。

- **插件 REST 直达 `/ext/<name>`**（`internal/server/rpc.go`）
  - `GET /ext/` 列方法；`GET /ext/<name>` 无参调用；`POST /ext/<name>` body 原样作 params。
  - 复用 `plugins.CallRPC` 的超时与 panic 兜底（与 `/rpc` 同一执行通道）。
  - 输出是合法 JSON 则原样透传，否则包 `{"result": "..."}`。
  - **安全边界**：只暴露插件已导出的 `rpc_*`，绝不接受运行时注册任意 Go handler
    （RCE 红线）。

### 🧪 测试

- `internal/server/routemeta_ext_test.go` 新增 3 项：
  - `TestRoutesAdmin`：路由表覆盖全静态端点 + 插件动态条目数正确（4 条：2 方法 × 2 形态）
    + 无 token 401。
  - `TestExtRPCRoot`：`/ext/` 列出可用方法。
  - `TestExtRPCCall`：POST 带参 / GET 无参 / 未知方法 404。
- `go test ./internal/server/ ./internal/config/` → **65 passed**。
- 端到端实测（隔离 HOME 起的临时实例）：
  - `-webui-out` 释放 3 文件，`index.html` 与 embed 源 `cmp` 一致。
  - 配置 `web.frontend_dir` 后 `/web/api/frontend` 返回 `source=dir`，
    页面含外部目录标记；**改文件不重启**两次改动立刻反映到 `/web/`。
  - `/admin/routes` 带 token 返回 29 路由、无 token 401；`/ext/` 同样 401 边界正确。
  - `-gen-openapi` 生成 29 条 path。

### 📄 文档

- `docs/api.md`：新增 `/admin/routes`、`-gen-openapi`（6.0）、`/ext/` REST 直达（6.2）、
  前端外部化（6.4）；端点总表补全并标注 v0.8.4+。
- `docs/openapi.json`：新增生成物（29 paths）。

---

## [v0.8.3] — 2026-11-13

> 主题：**多会话真并发** —— B 会话不再等 A 跑完。参照 Hermes gateway 的
> `max_concurrent_sessions` + 每会话独立 Agent 实例模型。

### ✨ 新增

- **每个会话一个独立 Agent 实例**（`internal/agent/clone.go`、`internal/server/agentpool.go`）
  - `Agent.Clone()`：共享进程级服务（LLM、插件/工具注册表、Jobs、GoalService、
    Tuner、Guard、Compactor、Hooks…），隔离运行态（`Initial`、`OnLLMStream`/
    `OnToolExchange`/`OnCompact` 回调、`StatsData`、steer 槽位、aborted、
    runActive/runCancel、currentTask）。
  - `agentPool` 按 `conversation_id` 缓存实例，首次使用自动克隆；共享的原因
    是复制会让两边的注册表/计数器不一致，隔离的原因是这些字段被两个循环
    同时写就会串台。
- **锁按会话拆分**：`acquireRunFor(convID)` 用 `map[string]*sync.Mutex`，
  同一会话仍串行（一个会话里同时跑两个循环必然互相覆盖上下文），
  不同会话互不阻塞。
- **全局并发上限** `Config.MaxConcurrentRuns`（0/负数 = 不限，默认不限）：
  对齐 Hermes 的 `max_concurrent_sessions: null`。想限制上游压力时设 2~4，
  超出者返回 409 由前端转排队。
- **`/web/api/status` 新增 `running_convs` 数组**：单值 `running_conv`
  在多会话并发下只够表达一个；保留旧字段兼容。

### 🔧 改动

- `handleWebRun` / `handleWebSteer` / `handleWebAbort` 全部按会话路由到
  对应 Agent 实例 —— steer 只注入该会话、abort 只停该会话的循环。
- 前端 `runningConvs` 集合取代单值判断；`finish()` 只清自己那条，
  不再无脑 `busyConv = null` 把别的会话状态一起抹掉。
- `drainPending` 只看**本会话**是否在跑：别的会话并发运行不再挡住补发。
- 队列条文案：不再说「等待其它会话结束」（并发后此情况不存在），改为「等待发送」。

### 🧪 验证

- **真实服务 + 假 SSE 上游实测并发**（`/web/api/run` 同时打两个会话）：
  - 改造前（全局单锁）：A=**409** 提示排队、B=200，上游只收到 **1** 次调用
  - 改造后（每会话实例）：A=200、B=200，总耗时 **2269ms**（= 单请求 2s，
    非串行 4s），上游两次调用相差 **0.7 毫秒**同时到达
- 回归 11 项：`concurrency_test.go`(7) + `clone_test.go`(4)
  - 反向验证过：把 `acquireRunFor` 改回全局锁 → `TestDifferentConvsRunConcurrently`
    当场变红（报「B 会话必须能同时开始」）
- `go build ./...` 通过；server/agent/cmd 三包 **465 项全过**
- 已知无关失败：`internal/context` 的 `TestFindUpwards`/`TestLoadNone`
  读宿主全局 `~/.hermes/profiles/dev/AGENTS.md`，stash 掉本次改动同样失败

## [v0.8.2] — 2026-11-13

> 主题：**「明明发出去了，却显示在排队」**——打断模式下的状态误报。

### 🐛 修复

- **打断模式纠正被误报成「已排队，本轮结束后自动发送」**（`internal/server/server.go`、`webui/app.js`）
  - 根因：`runMu`（`acquireRun`）管整轮 HTTP 请求，`agent.Running()` 读的 `runActive`
    只在 `agent.Run()` 体内置 true。两者之间的窗口里消息已受理、归属已记录，但
    `Running()` 仍返回 false → steer 按「没有活跃循环」处理 → 前端把已生效的纠正当排队。
  - 修法：买锁即置 `busyRun`；`runLive() = Running() || busyRun`，7 处判断统一改用它。
  - 单实例语义与「忙时 409 立即拒绝」行为不变。
- **前端三处不实提示**
  - 注入成功 → 「已注入当前任务，模型下一步即生效」
  - 确认没在跑 → 「本轮已结束，改为排队，稍后自动发送」
  - 跨会话 → 「「会话标题」正在运行，本消息已排队，那轮结束自动发送」
- **新增 `steer-pending` 中间态**：注入请求未回话时不再当 queue 处理，
  `finish`/`drainPending`/`saveQueue` 一律按「未确认就补发」走——宁可重发一次
  也不丢用户消息（已确认 `steer` 的才剔除，避免重复）。

### 🧪 验证

- 真实服务 + 真实浏览器 + 真跑 LLM：
  - 修复前：打断模式发第二条 → 「已排队，本轮结束后自动发送」
  - 修复后：→ 「已注入当前任务，模型下一步即生效」，steer 返回 `{"ok":true,"running":true}`
  - 模型回复确认两条消息按顺序都被处理
- `runlive_test.go` 3 项回归，反向验证过（`runLive` 退回旧逻辑 → 2 项变红）
- `go build ./...` 通过；`go test ./internal/server/ ./cmd/mizar/` 242 项全过

## [v0.8.1] — 2026-11-13

> 主题：**WebUI 后台能力强化**——长任务期间切到别的 App（尤其是 Android 浏览器把
> 页面冻结/回收）再回来，不再丢消息、不再假死。
> 三个真实病灶，逐个修：
> ① 慢客户端阻塞广播：旧实现持 hub 锁逐条 WriteJSON，一台手机切后台就能让所有
>    客户端的事件流一起停摆；
> ② 断线期间的流式事件被直接丢弃（浏览器被冻结时收不到 close，也没人缓冲）；
> ③ 页面整个被系统杀掉后，已生成的内容只存在于内存里。

### 🐛 修复

- **广播不再被单个慢客户端拖死**（`internal/server/ws.go`）
  - 每个连接独立发送队列（512）+ 独立写泵（单 goroutine，顺序发送）
  - 广播方只做**非阻塞入队**，永不直接写 socket；队列满即判定死连接清理
  - 单条消息写超时 `wsWriteTimeout = 5s`（`SetWriteDeadline`）
  - 修复前：`broadcast` 持锁逐条写 → 一个冻结的手机 = 全家停摆
  - 回归测试：`TestHubBroadcastDoesNotBlockOnStuckClient`
- **事件回放日志**（新增 `internal/server/evtlog.go`）
  - 每个会话维护有界环形缓冲（4000 条）+ 单调递增 `seq`
  - 所有会话事件统一走 `Server.emit()`（替代 `hub.broadcast`）落 seq 再广播
  - 新端点 `GET /web/api/events?conversation_id=&after=<seq>` 按游标返回增量
  - 返回 `truncated` 标记，超长任务被挤出缓冲时前端会明确提示而不是假装完整
  - 测试：`TestEvtLogSeqMonotonic` / `TestEvtLogResetKeepsSeqMonotonic` /
    `TestEvtLogCap` / `TestWebEventsEndpoint`
- **运行中草稿落盘**（新增 `internal/server/drafts.go`）
  - 正文增量同时写入 `~/.mizar/drafts/<conv>.txt`（1.5s 节流，避免每 token 写盘）
  - 页面被系统杀掉/刷新后，`GET /web/api/draft` 取回已生成进度先渲染
  - 本轮结束（正式答复落盘历史）时删除临时文件
  - 测试：`TestDraftStoreWriteRead` / `TestDraftStoreFlushToDisk`
- **`run_done` 事件**：本轮结束广播给所有客户端。页面在后台被回收时收不到 HTTP
  响应，只能靠这条事件知道「跑完了，该刷新历史了」。
- **`/ws` 不再插入非 JSON-RPC 帧**：`hello` 问候帧只在 `/web/ws` 上发，
  避免打扰第三方 JSON-RPC 客户端（`/ws` 是对外开放协议）。

### ✨ WebUI（`internal/server/webui/app.js`）

- **断线自愈**：指数退避重连（500ms → 15s，带抖动）+ 应用层心跳（25s ping，
  55s 无 pong 判定假活主动重连）+ `hello` 帧对齐运行归属。
- **按 seq 补齐**：本地事件缓存改为「按 seq 有序插入去重」，重连/回前台时带
  `after=cursor` 拉取缺失部分；缺口检测（`seq > prev+1`）触发补偿。
- **回到前台即恢复**：`visibilitychange` / `pageshow`（bfcache）/ `online` /
  `focus` 四个入口统一走 `resumeFromBackground()`。
- **假忙碌自愈**：`reconcileBusy()` 以服务端 `running` 为准校正 `busyConv`，
  修「页面被系统杀掉后按钮一直转、排队消息永不发出」。
- **历史对账**：`syncCurrentConv()` 比对消息条数，后台期间跑完的直接重载历史。
- **草稿兜底**：`restoreDraft()` 在事件缓冲无法覆盖时补出已生成正文。
- **持久化**：未发送的输入框内容（按会话）、未发出的排队消息、最后打开的会话
  都存 `localStorage`，重开后恢复。

## [v0.8.0] — 2026-11-13

> 主题：**Windows 拆成两份产物**（Win7 兼容版 / Win10+ 原生版），产物自报家门。
> 背景：v0.7.9 起 Windows 统一用打了 go-win7 补丁的 SDK 编译，一份 exe 通吃
> Win7~11。代价是 Win10+ 上长路径语义从「系统原生处理」退回「手动加 `\\?\` 前缀」
> （`\\?\` 前缀会绕过 Win32 路径规范化）。为了不给 Win10 用户留这点边缘差异，
> 改为 **两份产物**，各用各的编译器。

### ✨ 新增

- **`make release-windows-both`**：一次产出两份 Windows exe
  - `dist/mizar-windows-amd64.exe` —— 官方 Go SDK 编译，目标 Win8.1/10/11，
    长路径走系统原生处理（与 v0.7.7 及之前完全一致）
  - `dist/mizar-win7.exe` —— go-win7 补丁 SDK 编译，目标 Win7 SP1 / 2008 R2
- **产物构建标识 `buildTag`**（`cmd/mizar/main.go`）：通过
  `-ldflags "-X main.buildTag=win10-native|win7-compat"` 注入，在
  - `mizar -version` → `mizar v0.8.0 (win7-compat)`
  - 启动诊断日志首行
  - Web UI 状态栏版本号

  三处显示。现场装错包一眼可见，省掉「你装的是哪份」的往返。
- `make release-xz-windows` 现在同时压缩两份产物。

- **WebUI 移动端可用性改造**（手机/平板上打开网页界面不再难用）：
  - 侧栏改为**覆盖式抽屉 + 半透明遮罩**（`84vw` 宽、点遮罩关闭），
    不再挤占对话区；`pin`（常驻锁定）在手机端隐藏 —— 抽屉本来就会挡住内容，
    常驻锁定对窄屏没有意义。
  - 视口改用 `100dvh`，避开手机浏览器地址栏/工具栏高度抖动导致的布局跳动。
  - 顶栏改两行布局（菜单/标题/操作 + 模式切换占满宽），窄屏不再挤成一团。
  - 触控热区加大（会话项 10px 内边距、发送按钮 40px 高）；
    `@media (hover:none)` 下复制按钮常显，避免「点不出来」。
  - iOS 聚焦放大问题：窄屏下 `input/textarea/select` 字号统一提到 16px。
  - 适配安全区（`env(safe-area-inset-*)`，刘海屏/手势条不遮挡）；
    弹窗在窄屏改为全宽铺满；超窄屏（≤380px）再收一档。
  - 宽屏 ↔ 窄屏切换时抽屉状态自动复位（避免 PC 上看不到侧栏）。

### 🔧 变更

- `scripts/build-win7.sh` 产物路径由 `dist/mizar-windows-amd64.exe` 改为
  `dist/mizar-win7.exe`（避免和官方产物互相覆盖，这是本次拆分的核心）。
- `Makefile` 的 `release-windows` 显式带 `CGO_ENABLED=0 GOAMD64=v1`
  （原来漏了 `$(GOENV)`，会跟随宿主环境变量，不够确定）。
- `scripts/pe-check-win7.py` 文档里的示例路径同步更新。

### 🧪 验证

- Wine 8.0 实跑两份产物：
  - `mizar-win7.exe -version` → `mizar v0.8.0 (win7-compat)` ✅
  - `mizar-windows-amd64.exe -version` → **崩在 `runtime.osinit` /
    `os_windows.go:267`**（即 ProcessPrng），证明「官方版确实不能上 Win7，
    Win7 必须用 win7-compat 那份」——两份产物不是冗余，是刚需。
- `pe-check-win7.py`：`mizar-win7.exe` 通过（OS 版本 6.1、静态导入仅
  kernel32.dll、无 ProcessPrng）；官方产物按预期报 `ProcessPrng` 失败退出 1。
- `go vet`（linux + windows 双目标）、`go test ./cmd/mizar/`、`gofmt -l` 全绿。

### 📦 分发口径

| 目标系统 | 用哪个包 | `-version` 应显示 |
|---|---|---|
| Windows 7 SP1 / Server 2008 R2 | `mizar-win7.exe` | `(win7-compat)` |
| Windows 8.1 / 10 / 11 | `mizar-windows-amd64.exe` | `(win10-native)` |
| Linux x86-64 | `mizar-linux-amd64` | 无括号 |
| Linux arm64（含内网 armv8） | `mizar-linux-arm64` | 无括号 |

## [v0.7.9] — 2026-11-13

> 主题：**修「Windows 7 上启动即闪退」**。
> 根因不在 mizar 代码里，而在 Go 运行时：**Go 1.21 起官方最低要求 Windows 10 /
> Server 2016**，官方 SDK 编出的 exe 在 Win7 上会在 runtime 初始化阶段直接崩，栈顶就是
> `internal/runtime/syscall/windows/asm_windows_amd64.s:NN`（stdcall 到空指针）。
> 具体两处：① runtime 用 `ProcessPrng`（bcryptprimitives.dll，Win8+）取随机数，
> Win7 上 GetProcAddress 返回 0；② 长路径支持依赖 Win10 15063+ 的 PEB 位域。
> 二者都在 `main` 之前跑，业务代码无法规避 —— 只能换编译器。

### 🐛 修复

- **Windows 7 / Server 2008 R2 启动闪退**：新增独立的 Win7 构建链
  `scripts/build-win7.sh` —— 用 [XTLS/go-win7](https://github.com/XTLS/go-win7)
  的补丁（`BCryptGenRandom` 替换 `ProcessPrng`、去掉 PEB 长路径劫持、
  旧控制台句柄回退、`LoadLibraryA` 回退）重新编译 Go SDK，再用该 SDK 编译
  mizar。**mizar 业务代码零改动**，补丁已 vendor 到 `third_party/go-win7/`。
- **Win7/8 上 TUI 必然失败却表现为「闪退」**：tcell 在 Windows 只有 VT 序列
  一条实现路径，Win7/8 的 conhost 不支持，`NewScreen` 报
  `VT output not supported?`，随后掉进经典模式 —— 观感就像启动闪退。
  现在启动时先探一次 VT 能力（`cmd/mizar/vtcheck_windows.go`），
  不支持就**明确打印原因 + 三种可选方案**并自动降级经典模式，不再闪。
- **Windows 控制台中文乱码**：启动时把控制台代码页切到 UTF-8（65001）。

### ✨ 新增

- `scripts/pe-check-win7.py`：发布前静态自检 PE —— 校验
  `MajorOperatingSystemVersion/SubsystemVersion <= 6`（Win7 = NT 6.1）、
  导入表里无 Win8+ API、二进制里无 `ProcessPrng` 引用。发现问题直接返回非 0。
- `scripts/build-win7.sh --rebuild-sdk`：一条命令重建 Win7 兼容 Go SDK 并出包。
- `third_party/go-win7/`：vendor 的 GPL-3.0 补丁 + 许可证（仅构建期使用，
  不影响 mizar 自身分发许可证）。

### 🧪 验证

- Wine 8.0（其 `GetConsoleMode` 不支持 VT 位，行为接近 Win7）实跑
  `mizar -version` → `mizar v0.7.8`；`-plugin-doc` / 插件加载 / 经典交互全通。
- `pe-check-win7.py` 对旧官方 SDK 产物报错、对新产物通过（回归有据）。
- `go test ./cmd/mizar/` 全绿；`go vet`（linux + windows）无输出。

> ⚠ 使用前提：Win7 需 **SP1 + KB4474419**（SHA-2 代码签名支持）以及
> 2016-04 之前的便利汇总更新（或 KB3020369 + KB3125574 + KB4490628）。
> 通俗判据：**能正常跑 Chrome 109 的机器就够**。

## [v0.7.8] — 2026-11-13

> 主题：**修「TUI 卡住、键盘全哑，但 WebUI 正常」**。
> 根因是任务结束时的状态栏项目信息采集（git）同步跑在 tcell 事件循环线程上，
> 内网/网络盘/超大仓库下 `git status` 可以卡几十秒乃至永久挂住；
> 事件循环一停，所有按键就再也没人处理。顺带补了一个事件循环卡顿看门狗，
> 以后再出这类问题能自动把 goroutine 栈落到诊断日志里。

### 🐛 修复

- **TUI 卡死（事件循环被 git 阻塞）**：
  - `runGit` 改为 `exec.CommandContext` + **2s 超时**，并显式 `Stdin=nil`，
    追加 `GIT_TERMINAL_PROMPT=0 / GIT_ASKPASS= / GIT_PAGER=cat / GIT_OPTIONAL_LOCKS=0`，
    彻底避免「等凭据 / 等分页器 / 等文件锁」造成的无限阻塞；失败一律降级为空字段。
  - 新增 `refreshProjectInfoAsync()`：任务结束后的项目信息采集改为后台 goroutine，
    采完经 `QueueUpdateDraw` 回填并只重绘项目行；`projRefreshPending` 合并重复请求。
    **事件循环里不再跑任何外部命令。**
  - 采集耗时 >500ms 时写一条 diag 日志，便于事后判断是不是 git 拖慢的。

### ✨ 新增

- **事件循环卡顿看门狗**（`startLoopLagWatchdog`）：每 3s 往事件循环投一个空更新测延迟，
  超过 6s 未响应即 dump 全部 goroutine 栈到 `~/.mizar/logs/`（`tui` 标签），
  用于定位「TUI 假死、进程还活着」这类只在特定环境复现的问题。

### 🧪 测试

- `projinfo_nonblock_test.go`：异步采集必须立即返回且能合并重复请求；`runGit` 必须在超时内失败；
  `collectProjectInfo` 在 git 不可用时降级为空字段。

## [v0.7.7] — 2026-11-11

> 主题：**跨平台环境自适应 + 任务可控可感知（停止/排队/提问）**。
> 一方面不再假设「有 bash、有 coreutils」（Android/Termux/root、精简容器、
> PATH 被重置的 su 环境）；另一方面补齐 WebUI 的交互闭环——等待期间发的消息看得见、
> `/stop` 一键停止任务（TUI + WebUI）、`ask_user_question` 弹窗选择（无超时）。
> 另修复 WebUI Markdown 内容区横向滚动条（改为只纵向滚动、超宽折行）。

### ✨ 新增

- **`internal/caps` 能力探测包**：进程内只探测一次，输出只读快照 `caps.Env`——
  - `Android` / `Termux` / `Root` 身份识别（`$PREFIX` 含 com.termux、`$ANDROID_ROOT`、`/system/bin/sh` 存在）；
  - 常用用户态工具探测（awk/sed/grep/find/xargs/tar/curl/wget/git/python3/node…）；
  - **真实可写的临时目录**（`$TMPDIR` → `os.TempDir()` → `~/.cache/mizar/tmp` → `/data/local/tmp`，
    每级做一次写入自检——Android 上 `/tmp` 常常"存在但只读"，只看存在性会误判）；
  - `ExtraBins`：存在但可能不在 PATH 的 bin 目录（`/system/bin`、`/system/xbin`、`/vendor/bin`、
    Magisk `/data/adb/magisk`、KernelSU `/data/adb/ksu/bin`、APatch、Termux `$PREFIX/bin`、`/data/local/tmp`）；
  - `Notes()`：给模型看的环境限制（Android=mksh+toybox、缺 awk、无 /tmp…）。
- **shell 候选补 PATH 外兜底（修 Android/su 场景「命令全挂」）**：此前 `candidates()` 只做
  `exec.LookPath("bash"/"sh")`，而 `su -c`、Magisk、受限容器常把 PATH 重置成极简集甚至空——
  `/system/bin/sh` 明明存在却探测不到，`bash` 工具直接 `executable file not found`。
  现在按其 `caps.ExtraBins` 追加绝对路径候选（含 `ash`/`mksh`/`bash`/`busybox`）；
  `fallback()` 也优先返回 `/system/bin/sh`。`/shell mksh` 这类短名在 PATH 外同样能找到。
- **`busybox` 作为 shell 的特殊参数形态**：多合一二进制必须 `busybox sh -c '<cmd>'`，
  直接 `busybox -c` 会报 applet 不存在（`withArgs`/`String()` 同步支持）。
- **Hint 动态注入环境限制**：`Shell.Hint()` 除「当前 shell 的语法」外，追加
  - 非 bash 的 POSIX shell（sh/ash/mksh/dash/busybox）明确警告「不要用 `[[ ]]`、数组、`<<<`、`set -o pipefail`」；
  - `caps.Notes()` 的实测结论（缺 awk、无临时目录、Android 非 Termux 的私有目录限制、root 提醒）。
- **`/shell` 展示能力矩阵**：环境身份（Android/Termux/root）、可用/缺失工具、临时目录，
  一眼看出「模型为什么在这台机器上跑不动某种命令」。
- **临时文件落盘兜底**：`dumpToTemp` 改用 `caps.TempDir`（真实可写），
  Android/Termux 上大输出截断不再因为 `/tmp` 不存在而落盘失败。
- **`bash` 工具描述明确「优先内置工具」**：read/write/edit/grep/find/ls 是跨平台原生实现，
  在 Windows/Linux/Android 行为一致、不依赖本机用户态；shell 只用于必须跑外部程序的场合。
  系统提示「命令行环境」一节同步加入这一引导。

### 🧪 测试

- `internal/caps`：快照基线、缺 awk 的告警、Android 的 mksh/toybox 告警、临时目录可写性与
  TMPDIR 无效时的兜底。
- `internal/shell`：busybox 参数形态、非 bash shell 的 bashism 警告、`/system/bin/sh` 必须
  出现在候选（Android 环境下）、`fallback()` 完整性。

### 🐛 修复

- **WebUI：等待期间发送的消息完全不可见**：后台其实能收到能处理（steer 注入 / 排队补发），
  但界面上看不出任何痕迹，用户以为消息丢了。现在：
  - 新增**待处理消息条**（`.queue-bar`，位于对话区与输入框之间），实时列出本会话的
    待处理消息，并标注状态徽标——「已注入」= 已作为纠正注入当前循环，「排队」= 本轮结束后发送；
  - 每条可点 ✕ 单独取消；切换会话/新建会话时按会话过滤显示；
  - 本轮结束时区分处理：`steer` 项已被循环消费（且已落盘），不再补发（避免重复）；
    仅 `queue` 项补发为新任务——修复「停止后不该重发的又发了」「已注入的又发一遍」。
- **WebUI：steer 消息不落盘**：`/web/api/steer` 注入成功后同步写入会话历史，
  刷新页面后纠正消息不再消失。
- **WebUI：停止显示为报错**：`/web/api/run` 遇到 `ErrAborted` 现在返回
  `200 {aborted:true}`，前端保留已流式输出的内容并在末尾追加「⏹ 任务已停止」，
  不再显示刺眼的红色错误。

### ✨ 新增（`/stop` 命令：立即停止当前任务）

- **`/stop`（别名 `/abort`、`/停止`、`/取消`）**，TUI 与 WebUI 均支持：
  - TUI：在事件循环内直接走 `stopCurrentTask()`（与 ESC 同路径，但**无需两段式确认**），
    同时清空待注入的 steer 与排队消息——用户要求停止后，这些消息不应在本轮结束后
    又被自动补发（否则「停止」之后任务自己又跑起来）；
  - WebUI：输入框输入 `/stop` 即调 `/web/api/abort`，并清空本会话排队项；
  - 无任务运行时给出「当前没有正在运行的任务」明确提示，而非静默。
- **`Agent.ClearSteer()`**：丢弃未消费的纠正消息。`/web/api/abort`、`agent.abort` RPC
  同步调用它——修复「停止后残留纠正被下一次 Run 消费，新任务偷偷换了方向」。
- **WebUI Agent 模式消息落盘顺序修正**：用户消息在 `Run` 之前落盘（原先是运行结束后
  一起写 user+assistant），使本轮期间追加的 steer/排队消息顺序正确，不再排到原始提问之前。
- **`/stop` 按钮与命令统一**：WebUI「中止」按钮改用 `requestStop()`（同时清队列 + 提示）。

### 🧪 测试

- `TestClearSteer`（agent）：清空后 `PendingSteer` 为 false，且之后仍能再次注入。
- `TestWebAbortClearsPendingSteer`（server）：活跃运行中先 steer 再 abort，
  `PendingSteer` 必须为 false。
- `TestStopDropsQueue` / `TestStopClearsSteerAndQueue`（TUI）：无任务时不清队列只提示；
  运行中清 steer + 清 queue + 置 canceling。

### ✨ 新增（WebUI 支持 ask_user_question 弹窗选择）

此前 Server/WebUI 模式下 `builtins.SetAskUser` 为 nil，`ask_user_question` 只能降级成
「无交互界面，请自行决策」，WebUI 用户完全无法表达选择。现在补齐整条通道：

- **服务端 `internal/server/ask.go`**：`Server.AskUser(questionsJSON)` 创建 pending
  （id + 缓冲 channel），通过 WS 广播 `ask_user` 事件（带 `id` / `questions` / `conversation_id`），
  然后**阻塞等待**；作答后广播 `ask_close` 关闭弹窗。
  - **不设超时**：用户可能几分钟/几小时后才回来选，题目过期比多等更糟。唯一退出路径是
    「用户作答」与「任务被 /stop 或中止」——后者返回 `"[]"`（用户未作答，模型据此自行决策）。
  - `GET /web/api/ask` 返回未答问题（**刷新页面/断线重连后弹窗自动恢复**）。
  - `POST /web/api/answer {id, answers}` 回填答案；重复提交返回 `already_answered` 而非报错。
- **前端**：新增问答弹窗（`#askModal`）——单选 radio / 多选 checkbox / 无选项时自由输入，
  题号与选项描述完整渲染；Enter 提交；未选必填项时提示而**不提交**（不会静默卡住）。
- **接入**：`cmd/mizar/main.go` 的 Server 模式启动时把
  `builtins.SetAskUser(srv.AskUser)` 与 `agent.SetPlanAskUser(srv.AskUser)` 接上，
  `exit_plan_mode` 的计划审批也一并走 WebUI 弹窗。
- **修复 `agent.plan.go` 的 `jsonUnmarshal` 占位实现**：此前它永远返回错误，
  导致「用户批准计划后仍报『解析审批答案失败』」；现在委托 `encoding/json`。

### 🧪 测试（Web 问答通道）

- `TestAskUserRoundTrip`：AskUser 广播 → HTTP 作答 → 返回 answers JSON。
- `TestAskPendingEndpoint`：`/web/api/ask` 列出未答问题。
- `TestAskUserAbortReturnsEmpty`：任务取消时 AskUser 返回 `"[]"`，不阻塞。
- `TestAskPlanReviewWithCallback`（agent）：批准/继续规划两种答案都能正确解析。

### 备注

- 二进制体积增量 ≈ 0（纯探测与提示，无新增依赖）；`CGO_ENABLED=0` 纯静态单文件模型不变。
- 未内嵌 busybox/gobusybox：Android 侧 `/system/bin/sh` 恒存在，真正缺口是「找不到」而非「没有」；
  如需兜底 distroless，建议照 `internal/zigboot` 的范式做 **可选** 内嵌（toybox/0BSD 优先）。

---

## [v0.7.6] — 2026-11-11

> 主题：**多供应商收藏夹 + WebUI 对齐 TUI（版本号/状态栏/发送开关）+ 多会话串台修复**。
> 家里直连、外面走隧道代理、其它上游渠道都能记住随时切换，两端共用一份配置。

### ✨ 新增

- **多供应商收藏夹（TUI + WebUI 通用）**：以前只能配一个 provider，家里直连和外面走隧道代理
  只能反复粘贴 URL/Key。现在可以记住多个供应商随时切换：
  `providers: [{name, base_url, api_key, model, context_window}]` + `active_provider`。
  - TUI：`/provider list` / `add <名> <url> [key] [model]` / `use <名>` / `del <名>`；
    旧用法 `/provider <url> [key]` 保留（切换同时自动收藏）。
  - WebUI：设置面板新增「供应商」下拉（切换/删除）+ 新增表单（收藏），与 TUI 共用同一份配置。
  - 运行时切换走 `llm.OpenAI.SetEndpoint`（baseURL + apiKey 一起换），`/model` 会把模型名
    同步进当前收藏项，切换回来时自动恢复。
- **配置文件自动升级（向后兼容）**：新版首次读取旧配置（只有单 `base_url`）时，自动把当前
  供应商登记为一条 provider 并设为 active，原地写回；写回前备份为 `config.json.bak`
  （仅当备份不存在），旧版仍可回退使用。新版读旧文件、旧版读新文件都能正常工作。
- **WebUI 显示版本号**：标题栏 brand 旁与登录页副标题都显示 `vX.Y.Z`，`document.title`
  同步；服务端新增 `GET /web/api/version`（无需鉴权，登录页即可取）。
- **WebUI 状态栏（对齐 TUI）**：输入框上方新增一行状态栏，显示
  `tokens(in/out) | 上下文% | 缓存命中% | tok/s | 模型 | 思考等级`，
  数据来自新增的 `GET /web/api/status`（运行中 0.7s、空闲 1.5s 轮询）。
  上下文百分比按「当前会话消息估算 / (窗口-预留)」计算并三色着色。
- **WebUI 发送开关（打断 / 排队）**：发送按钮上方新增开关，默认「打断」——
  等待期间发送的消息注入当前循环做实时纠偏（steer）；取消选择变为「排队」，
  消息排队到本轮结束后自动发送。状态持久化在 localStorage。

### 🐛 修复

- **WebUI 多会话串台**：原来 WS 事件（stream / tool_call / tool_result）不带会话归属，
  切到新会话后旧运行的流式内容会画到当前窗口里。现在服务端记录了运行归属的会话 id
  （`Server.runConv`），所有事件带 `conversation_id`，前端只渲染与当前打开的会话匹配的事件；
  同时：
  - `busy` 由全局布尔改为「正在跑的会话 id」，切到别的会话不再假忙碌；
  - 排队队列按会话 id 归属，只在本会话轮次结束时补发；
  - 服务端 `/web/api/steer` 校验归属，跨会话的纠正不会注入别人的循环（返回 `running:false`，
    前端改作新任务补发），避免 A 会话的纠正串进 B 会话。

### 🔧 其他

- **WebUI 会话列表显示最后活动时间并按时间倒序**：左侧会话项改为两行（标题 + 元信息），
  元信息行含最后活动时间与模式标签；时间按「今天 HH:MM / 昨天 HH:MM / 今年 M月D日 /
  更早 YYYY-MM-DD」智能格式化，列表在前端再按 `updated_at` 倒序兜底。
- **WebUI 状态栏补齐项目行（对齐 TUI）**：新增工作目录、git 分支（含 `✱改动数`）、
  MCP 状态（「已连/配置」）；`GET /web/api/status` 新增 `project` 字段，
  非 git 仓库时只显示目录与 MCP，MCP 未配置显示 `MCP -`。
- **`version` 提升到 v0.7.6**（`cmd/mizar/main.go`），Web UI 通过 `/web/api/version`
  与 `/web/api/me` 展示同一版本号。
- 新增单测：`internal/config/provider_test.go`（旧配置自动升级 / 收藏夹 CRUD / 名字推导）、
  `internal/server/webproviders_test.go`（version/providers/status 接口）、
  `internal/server/ws_conv_test.go`（跨会话 steer 归属校验）。
- 修复 `TestReleaseWithoutEmbedded` 在本机已释放 Zig 缓存时被幂等短路误判（测试内隔离 `MIZAR_ZIG_CACHE`）。

## [v0.7.5] — 2026-11-11

> 主题：**动手前先问清楚（`/grill`）+ 鼠标拖选即复制 + 状态栏跟着终端宽度走**。
> 三件事分别对应「怎么想」「怎么用」「怎么看」：拷问模式把需求问到没有歧义再动手，
> 拖选让复制不再依赖 Shift 或终端原生选择，状态栏按宽度自动折行、
> 并常驻显示当前处在哪个模式（以及 MCP 连接数）。

### ✨ 新增

- **`/grill` 拷问模式（默认提示词内置）**：动手前先把需求问到没有歧义，与 `/plan`（解决「怎么做」）
  互补、可叠加。预设提示词要点：先复述理解再提问；每轮最多 3 问且每题给 2~4 个编号选项
  （走 `ask_user_question`，用户点编号即答）；只问能改变结论的问题（目标/验收 > 非目标 > 约束 >
  失败回滚 > 权限），措辞命名类禁止问；每轮只挖一层；用户说「你决定」时给推荐+理由+影响面；
  **拷问期间禁止改代码**（只允许只读探查）；收敛条件为「能写出可验证的完成定义 / 用户说够了 /
  3 轮关键提问」，收敛后输出「确认清单 + 风险与默认假设 + 下一步建议」并停下等指令。
  `/grill status` 查看、`/grill off`（或 exit/退出/关闭）退出，`/grill <指令>` 自定义拷问重点。
- **`/plan` 明确了退出指令**：此前提示只说「调用 exit_plan_mode」，用户不清楚要不要自己敲工具名。
  现在 `Enter` 后的输出直接给出两条退出路径（审批时选 Approve 自动退出 / 随时 `/plan off`），
  计划模式的系统提示里也写明 `/plan off`、`/plan exit` 可直接退出；新增 `/plan status` 查看状态。
- **退出参数统一收口** `agent.IsModeExitArg`：`exit / off / stop / quit / end / close / 退出 / 关闭 /
  结束 / 取消` 全部识别为退出，避免用户按直觉打字却「又进入了一次」。
- **状态栏第一行常驻模式指示（三态 + 配色）**：
  `… │ 正常编码模式 │ …`（green）/ `计划模式（/plan off 退出）`（aqua）/
  `拷问模式（/grill off 退出）`（yellow）/ `拷问+计划模式（…退出）`（fuchsia）。
  默认的「正常编码模式」也显示——模式会让模型行为整体改变，没有常驻指示时
  用户只能从模型话术猜自己是不是还卡在某个模式里；配色让三种状态一眼可辨。
- **鼠标直接拖选即复制（不再需要 Shift+拖拽）**：左键拖动选择 → 松开自动复制到剪贴板，
  双击选整行、Esc 取消选区、拖到聊天区边界外自动滚动。实现要点：
  选区按**屏幕坐标**记录并按屏幕单元格取字（tview 的 uniseg 折行 + CJK 双宽自己再算
  必然对不上，差一列就少选一个字），高亮用 `AfterDrawFunc` 反色叠加（流式输出每 60ms
  全量重绘，塞进文本会被冲掉），内容滚动时按 `GetScrollOffset` 差值补偿选区。
  **`Shift+拖拽` 一律放行**给终端原生选择（鼠标上报模式下这是唯一的逃生通道），
  所以「要终端原生选择」的老习惯仍然可用。Windows 仍默认不开鼠标上报
  （ConPTY 会把鼠标事件误编码成字符），需 `MIZAR_MOUSE=1` 才启用拖选。
- **状态栏不再写死两行，按终端宽度自动折行**：新增 `measureRows`（借 tview 自己的
  排版结果量行数，避免自己实现 CJK 双宽/单词边界折行对不上）、`syncBarHeight`
  （行数变化才 `ResizeItem`，不触发整屏重排）。项目行与状态栏各自独立适配，
  宽度变化（终端缩放）由 `SetBeforeDrawFunc` 检测后重算；单条最多 3 行，
  且不超过终端高度的 1/6，防止极窄窗口把聊天区挤没。
- **`/mcp list` 快捷命令**（别名 `/mcp ls`、`/mcp status`）：列出所有已配置的 MCP server，
  含传输方式（http/stdio）、地址/命令、args、timeout 与**当前连接状态**（已连接/未连接）。
  连接是惰性建立的，因此明确提示「未连接 ≠ 不可用」；无配置时直接给出添加方式。
- **状态栏第一行显示 MCP 统计**：`📁 项目 ⎇ 分支 │ MCP 2/3 │ 会话 xxx │ 已运行 12m`，
  格式为「已连/配置」，实时读取运行时注册表，首次 `mcp_call` 握手后即更新。
- **`/templates` 输出补充具体可用占位符**：每个模板除名字与描述外，新增
  `参数:`（frontmatter 的 argument-hint）与 `占位:`（从正文提取的实际占位符，如
  `$1 ${2:-默认} ${@}`）两行；末尾给出占位符语法表、frontmatter 写法与模板目录。
  无模板时同样说明语法与放置目录。

### 🐛 修复

- **外部剪贴板工具可能挂住事件循环**：`xsel`/`xclip`/`powershell.exe` 在无显示服务
  （SSH、headless、WSL 未配 X 转发）时可能既不报错也不返回，而复制是同步调用 →
  界面冻死。现所有调用都带 2s 超时 + `cmd.WaitDelay`（后者是关键：工具 fork 出的
  子进程持有 stdin 管道时，光 kill 主进程 `Wait` 仍会挂住）。超时后只是这次不写
  系统剪贴板，内部缓冲与 OSC52 通路照旧可用。
- **拖选在抬起鼠标时死锁**：`MouseCapture` 本身运行在 tview 事件循环内，
  早期实现用 `QueueUpdateDraw` 请求重画会「自己等自己」。现返回 consumed=true
  交给 tview 自行重画（`AfterDrawFunc` 叠加反色），整条路径 0 阻塞
  （回归测试 `TestMouseDragEndToEndNotBlocking`）。

### 🔧 改进

- **模式开关现在会让 system prompt 缓存失效**：`PlanMode`/`GrillMode` 增加版本号，
  `Agent.SystemPrompt()` 按版本命中缓存。此前 Enter/Exit 不清缓存，退出模式后模型可能仍按
  「先出方案」的老提示运行（除非恰好触发了 `ReloadTools`）。
- 计划/拷问模式提示注入顺序固定为「拷问 → 计划」，需求没问清就不先出方案。
- 轮播提示语更新为「计划模式 · /plan … /plan off 随时退出」并新增拷问模式一条。
- `buildContextSection` 对 nil 模式控制器做保护（测试/嵌入场景可只开其中一个）。
- `prompts.Registry.List()` 改为按名字排序，`/templates` 多次输出稳定；
  新增 `Registry.Dirs()` 与 `Template.Placeholders()`。
- `engine.MCPRegistry` 新增 `Stats()` / `Connected()`（并发安全，供状态栏与 `/mcp list` 查询）。
- `clipboard` 新增 `peek()`（只读内部缓冲）——测试断言「刚复制的内容」不能被系统剪贴板干扰。

### 🧪 测试

- `internal/agent/grill_test.go`：拷问模式进出、`IsModeExitArg` 的十种退出写法、
  提示词与计划模式的注入顺序与缓存版本。
- `cmd/mizar/selection_test.go`（342 行）：屏幕坐标选区、CJK 双宽取字、双击整行、
  滚动补偿，以及 `TestMouseDragEndToEndNotBlocking`（SimulationScreen 端到端，
  断言抬起鼠标不阻塞事件循环）。
- `cmd/mizar/statusbar_wrap_test.go` / `statusbar_screen_test.go`：`measureRows`
  与 tview 实际排版一致、行数变化才重排、极窄窗口不挤掉聊天区。
- `cmd/mizar/mcp_list_test.go`：`/mcp list` 无配置 / 有配置 / 未连接三种输出。
- **`version` 提升到 v0.7.5**（`cmd/mizar/main.go`），`index.html` 版本徽章同步。

## [v0.7.4] — 2026-11-10

> 主题：**单个工具失败不再拖垮整个进程 + 读不了的东西自己造工具**。
> 起因是一份 WPS 导出的中文简历 PDF 读不出来 —— 排查发现 `read` 直接让 mizar
> 进程退出（Go 里 goroutine panic / 栈溢出是 fatal error，`recover()` 救不了）。
> 这一版把**所有**可能被不可信输入触发的崩溃面逐条堵上，重写了 PDF 解析，
> 并让 Agent 在「现有工具做不到」时有明确的降级阶梯（换语言 → 造工具 → 沉淀技能）。

### 💥 破坏性变更

- **`rsc.io/pdf` 依赖移除**，改为仓库内 `internal/pdftext`（BSD-3，内联上游 v0.1.1 源码并修复）。
  对外 API（`utils.ExtractPDF`）不变，签名与返回语义保持兼容。

### ✨ 新增

- **`tools/pdftext-zig`：纯 Zig 单文件 PDF 文本提取器**（2100 行，零依赖，约 256KB 静态二进制）。
  从零实现词法/语法分析、传统 xref 表与 xref 流（含 `/Prev` 链、`/XRefStm`）、
  ObjStm 压缩对象、页面树、`/Contents` 流数组、FlateDecode + PNG/TIFF predictor、
  Form XObject 递归、Type0/CID + Identity-H + ToUnicode CMap、CID 字宽 `/W`/`/DW`、
  水印 OCG 过滤。`zig build-exe pdftext.zig -OReleaseSmall` 一行构建，
  可交叉编译到 `aarch64-linux` / `x86_64-windows`。
- **`read` 的 PDF 解析采用双引擎**：优先外部 Zig 二进制（`MIZAR_PDF_ZIG` 或可执行文件
  同目录 / 源码树 `tools/pdftext-zig/pdftext` 自动探测），失败则回退内置 Go 解析器。
  实测单份 4 页简历 Zig 版 0.04s、Go 版 1.27s，输出内容一致。
- **系统提示词新增「能力不足时：换语言 / 造工具」降级阶梯**（`internal/agent/loop.go`）。
  明确规定：① 先看错误本身修参数；② 换系统里已有的 python3 / node / awk / jq / pdftotext；
  ③ 用内置 Zig 工具链自己造工具；④ 用 `skill_manage` 沉淀成技能。
  并加硬性要求：**禁止因为某个工具报错就宣称「做不到」**，至少试过 ②③ 再说；
  若仍失败须说明「试了什么、卡在哪、还差什么」。
- **两个随附技能**：`pdf-text-extract`（PDF 四级降级方案 + 常见坑对照表）、
  `build-tool-with-zig`（Zig 造工具流程 + 0.15+ API 陷阱表 + 防崩溃写法）。
- **回归测试矩阵**（7 个新测试文件）：
  `internal/utils/pdf_robust_test.go`（10 类畸形 PDF + 200 份随机变异样本，断言
  「要么返回文本、要么返回 error，30s 内必须返回」）、`internal/pdftext/robust_test.go`、
  `internal/utils/doc_robust_test.go`、`internal/builtins/robust_tools_test.go`、
  `internal/plugins/loader_robust_test.go`、`internal/jobs/jobs_robust_test.go`、
  `internal/agent/run_recover_test.go`。

- **`mizar -c` 续接最后一次退出的会话**（`cmd/mizar/main.go` + `internal/session/last.go`）。
  退出时（TUI / 经典模式 / `-task` 单次执行）把当前会话 ID + 所在作用域写进
  **会话根目录的唯一状态文件** `~/.mizar/sessions/last-session.json`（`{id, scope}`，
  原子写）；下次启动用 `-c`（或 `-continue`）即可续接该会话，无需记 UUID。
  **`-c` 续接的是「全局最后一次退出的会话」**——一份全局状态直接给出结果，与当前
  工作路径无关，并自动切换到该会话所在作用域。无记录时回退为新建会话；仅记录已落盘
  （有消息）的会话。旧版散落在 `<scope>/last-session` 的纯文本记录会被兼容读取。

### 🐛 修复

- **读畸形 PDF 导致 mizar 进程直接退出**。根因有两层：
  （1）`internal/pdftext` 里 `readArray` 把 `io.EOF` 当成普通元素反复 `append`
  → **死循环 + 内存无限增长**（未闭合数组 `[1 2 3` 即可触发，实测卡死 8s 以上）；
  （2）对象递归无深度限制，深层嵌套 → 栈溢出，这是 **fatal error，`recover()` 无效**。
  现已显式处理 EOF、加 `maxObjectDepth=64`、数组 100 万 / 字典 6.5 万 / 单 token 8MB 上限。
- **PNG/TIFF predictor 用 goroutine + `io.Pipe` 实现**：生产者端的 panic 无法被调用方
  `recover()` 捕获，畸形数据直接杀进程。改为同步实现，并加行宽 64KB / 累计 64MB 上限。
- **`Value.Reader()` 遇未知滤镜直接 `panic`**：一条坏流能让整份文档失败。改为返回错误
  reader，仅该流失败。Flate 解码失败也给出独立错误信息（不再与「不支持的滤镜」混淆）。
- **页面树 `/Kids` 自引用导致无限递归**：加深度 64 / 节点 20 万 / 单节点 1 万子项上限。
- **xref 字段可伪造**：`/W` 宽度校验 0~8、`/Size` 加 800 万条上限、`/Length` 单流 32MB、
  ToUnicode CMap 4MB 上限 —— 避免伪造字段触发巨量内存分配。
- **`plugins.Manager.CallCommand` / RPC 调用 / `jobs.Registry.Start` 后台任务 /
  `mcp.StdioTransport.readLoop` / `agent.Hooks.fire` / `agent.Agent.Run` 六处
  goroutine 内 panic 无兜底**，任一触发即整个进程退出。全部补上 `recover`：
  工具/命令/hook 转成 `error` 返回并继续，后台任务置 `errored` 状态，
  `Agent.Run` 作为唯一收口点额外落盘完整堆栈。
- **`utils.ExtractDOCX / ExtractXLSX / DescribeImage` 无 panic 兜底**：补 `recover`，
  并加 zip 单条目 64MB 上限（防 zip 炸弹）、XLSX 输出 5000 行 / 2MB 截断。
- **PDF 中文字体解出乱码**（WPS / iText 导出的简历普遍）：
  `ToUnicode` 在 PDF 里是 **Stream** 而原实现只认 `Dict`；`Identity-H` 没有解码器；
  CMap 只解析 `bfrange` 不解析 `bfchar`；`/Contents` 为流数组时按单流读报
  `stream not present`；Form XObject 内的文字完全不解析。逐条修复后
  4 份中文简历全部正常输出（此前要么报错、要么满屏水印串）。
- **康熙部首未归一**：部分 PDF 的 CMap 把常用汉字映射到 `U+2F00..U+2FD5`
  （如「大」→ `U+2F24`），显示异常且检索失效。`internal/pdftext` 与 Zig 版都加了
  214 个部首 + 全角数字字母的 NFKC 归一。

- **提问工具不再受 30s 工具超时限制，用户不回答就一直等**（`internal/plugins/loader.go` +
  `internal/builtins/ask.go` + `internal/builtins/plan_tool.go`）。此前插件管理器 `Call`
  对所有工具统一套 `maxExec`（30s），`ask_user_question` / `exit_plan_mode` 这类阻塞等待
  人类作答的工具会被直接判"tool execution timeout"——用户离开几分钟回来，题目早已过期、
  整轮失败。新增 `Tool.NoTimeout` 声明：声明该字段的工具执行不设上限，一直等到 `Run` 返回
  （退出路径仍由 TUI 的 ESC 取消任务负责）。`ask_user_question` 与 `exit_plan_mode` 已置位。
  新增 `TestNoTimeoutTool` 覆盖。
- **TUI 内容区鼠标滚轮失效**（`cmd/mizar/tui.go`）。滚轮事件原先交给
  `TextView.MouseHandler` 处理，它只改自己的 `lineOffset`，外部状态
  `userScrolledUp` 保持 `false`；而流式回复（60ms）、bash 实时输出（80ms）、
  屏幕看门狗每次 `renderAllDirect` 都会「不在底部就 `ScrollToEnd`」，把刚滚上去的
  视图立刻拽回底部 —— 观感就是「内容区滚轮完全没用」。现在 `MouseCapture` 自己
  接管滚轮（指针在聊天区内时），统一走 `scrollChat`：一格 3 行、维护
  `userScrolledUp`、到底自动恢复跟随。
  顺带修掉 `scrollChat` 的「到底」判据错误：原先拿 `row+delta >= 总行数` 比较，
  而 `row` 最大只能到 `总行数-视口高度`，条件永远不成立 → 下滚到底也不恢复自动
  跟随。改为与 `maxScrollRow()`（总行数 − 视口高度）比较。新增 `wheel_test.go`
  以 SimulationScreen 端到端覆盖：滚轮上滚、滚后重绘不被拽回、下滚到底复位跟随、
  指针在聊天区外不劫持。

### 🔧 变更

- **`docs/todo.md`** 补齐「健壮性加固」小节，按「位置 / 风险 / 处理 / 测试」四列
  列出全部加固点，便于后续审计。
- **等待态轮播提示语补充近期新功能**（`cmd/mizar/stream.go`）。等待模型响应时状态栏 /
  经典模式会每 4 秒轮换一条提示语，此前只讲长期特性（自举、插件热重载、会话压缩等），
  近期上线的能力一条没露。现在分成「长期特性」与「近期新增（v0.7.x）」两段，
  新增：`mizar -c` 续接全局最后退出的会话、交互提问、计划模式 `/plan`、会话目标 `/goal`、
  定时提醒、子代理委派 `delegate_task`、长期记忆、知识库 `kb_*`、状态栏项目行、
  鼠标滚轮平滑滚动 / Ctrl+L 清屏残留、Web UI + Server 多端接入、内嵌 Zig 工具链。
  新增 `stream_test.go`：断言提示语单行非空不重复，且覆盖这些近期功能关键词
  （新功能上线时同步更新该表，避免提示语长期停留在老特性上）。

## [v0.7.3] — 2026-11-09

> 主题：**让 ask 端到端可用 + 状态栏两行化**。此前的 ask_user_question 连续踩了三坑：
> 参数形状不符就整轮失败、题目与选项压根没画出来、回完编号按回车又**彻底卡死**
> （键盘全哑）。这一版把三处一并修掉，并给状态栏加了一行项目信息
> （路径 / 分支 / 改动 / 会话 / 运行时长）。

### 修复

- **回答 ask_user_question 后 TUI 卡死**（`cmd/mizar/tui.go`）。`submitInput` 整体运行在
  tcell 事件循环线程（InputCapture → Enter → submitInput），而回答分支用了
  `m.app.QueueUpdateDraw(...)`。tview 的 `QueueUpdate` 语义是「投递后**阻塞等待**回调在
  事件循环里执行完」，事件循环线程正在这里等自己 → 自死锁，表现就是「输入 1 回车后
  啥操作也不能做」。改为事件循环内直接 `addChatLine` / `renderAllDirect`。
  与 v0.7.2 的 Ctrl+L 自锁是同一个模式。
- **ask_user_question 此前两处「看不见 / 答不了」的修复也一并进入本版**（均在本版
  之前的开发提交里完成，二进制与 v0.7.3 同源）：
  1. **提问必失败：参数形状不匹配**（`internal/builtins/ask.go`）。工具 Description 里
     没写 `Args` 段，`ArgsSchema()` 兜底成 `{args: string}`，模型只能猜参数形状，一次
     不符就整轮失败。现在补全 Description 的 Args 说明，并新增 `parseQuestions` 宽容
     归一化（裸数组 / `{questions:…}` / `{args:…}` / 字符串化 JSON / 双层包装都能吃下），
     缺 `id` 自动补序号、`title`/`text` 兼容为 `question`；报错文案改为给出正确调用示例，
     不再只说「不合法」让模型原样重试。
  2. **题目与选项不显示 + 5 分钟固定超时**（`cmd/mizar/tui.go`）。提问块被拼在
     `m.textView.SetText()` **之后**，追加的内容永远不会被绘制，用户看不到题目自然
     无法作答 —— 移到 `SetText` 之前并抽成 `renderAskPrompt` 纯函数便于单测；同时去掉
     `askViaChat` 的 5 分钟 deadline（超时会静默返回空答案让模型自行决策，人在忙时几分钟
     才回来看一眼，题目刚被看到就已过期）。退出路径只剩「作答」与「ESC 取消任务」。

### 新增

- **状态栏第一行：项目信息**。显示 `📁 codes/mizar  ⎇ main ✱3  │ 会话 a1b2c3d4  │ 已运行 12m`：
  - 路径只取末两级，家目录前缀折叠为 `~`；
  - git 分支（detached 显示短 SHA）+ 未提交改动条数（干净时不显示）；
  - 会话短号、进程运行时长；
  - 路径放不下时**只对目录段做横向滞动**，分支/会话/时长固定不动；窗口末端对齐路径末尾
    并停留，保证**项目名（末端）始终能被完整看清**；
  - git 命令只在启动与任务结束时各跑一次，渲染只读缓存（状态栏高频重绘不能跑命令）。
- `cmd/mizar/applyAnswer` 抽成纯函数承载「推进答案 / 生成 payload」，便于单测覆盖多问题逐问推进。

### 测试

- `ask_deadlock_test.go`：AST 扫描断言 `submitInput` **同步路径**不得出现
  `QueueUpdate`/`QueueUpdateDraw`（`go func` 内允许），把这次事故的不变式锁进 CI；
  另覆盖单问/多问/重复作答的答案推进。
- `project_info_test.go`：项目行渲染、`shortDir` 末两级、时长格式、真实 git 仓库采集，
  以及 `windowPath` 的「每帧不超宽 + 末端一定完整可见 + 滚动时带 … 前缀」。
- `internal/builtins/ask_test.go`：`parseQuestions` 的各种宽容形状（裸数组 / 包装 /
  字符串化 JSON / 缺 id 补序号）。
- `cmd/mizar/ask_render_test.go`：`renderAskPrompt` 渲染出编号选项、`questions` 原始
  JSON 为空时回退用已解析的 `qs` 渲染（避免单问题场景渲染成空白）。
- `version` 提升到 **v0.7.3**（`cmd/mizar/main.go`）。

## [v0.7.2] — 2026-11-06

> 主题：**Windows 交互四连修**。v0.7.1 的两处修复在 Windows 实机上仍能复现，
> 这一版把根因补全：滚轮仍然会误取消（泄漏序列被 ConPTY 拆批到达，90ms 窗口等不到）、
> 粘贴多行文本时输入框「一个字一个字地蹦」（每个字符都触发一次全文扫描 + 全屏重绘），
> 以及**方向键变成 `[D` / `[A`**（终端把原始 VT 序列逐字符送上来，tview 只认 Key）、
> **聊天区残留文字擦不掉**（绕过 tcell 的直写 + CellBuffer 宽度落后）。

### 修复

- **Windows 滚轮仍会误取消任务（v0.7.1 遗留）**。v0.7.1 用「Esc 挂起 90ms，等紧跟的
  坐标序列」来识别泄漏，但 ConPTY 把一次滚轮的泄漏序列拆成多条 win32 输入记录分批
  flush，批次间隔可达几十到几百毫秒，90ms 内等不到 `[` 就当成「用户真按了 Esc」→
  照样取消任务。现在三层兜底（`cmd/mizar/esc_guard.go`）：
  1. Windows 常规确认窗口 90ms → **300ms**；
  2. 只要最近 3 秒内见过泄漏序列（`escLastJunkAt`），确认窗口自动放宽到 **1.2s**，
     且到点时若仍在泄漏就直接放弃取消——宁可让用户再按一次，也不误杀正在跑的任务；
  3. Windows 上 Esc 取消改为**两段式**：第一次 Esc 只提示「再按一次 Esc 取消任务」，
     2.5 秒内再按一次才真正取消。滚轮即使漏判成 Esc，最多出现一行提示，绝不停任务。
     可用 `MIZAR_ESC_CONFIRM=0` 关掉（退回单键取消）。
- **粘贴多行文本「一个字一个字地蹦」**。Windows 的 tcell `EnablePaste` 是空实现
  （没有 bracketed paste），粘贴的每个字符都是独立 `KeyRune`；tview 对每个字符都要
  `TextArea.replace()` → 触发 `changedFunc`（本程序里是 `GetText()` 全文 + `Fields`）
  → 事件循环再 `draw()` 一次全屏（逐行 `WriteConsole`）。几百字就是几百次全文扫描
  加全屏重画，长文本要等很久。现在新增 `cmd/mizar/paste_burst.go`：
  - 与上一按键间隔 < 8ms 判定为粘贴，开始**攒批**；攒批中 < 40ms 的后续字符
    （含粘贴来的换行）继续并入，用户手打（≥30ms）不会误并；
  - 空闲 30ms 后把整段**一次性** `SetText`——`changedFunc` 只跑一次；
  - 攒批期间用 `pasteSkipScreen`（包一层 tcell.Screen）吞掉 `Show()`，并用
    `SetBeforeDrawFunc` 跳过 `root.Draw()`，每键只剩一次内存层 `Clear`；
  - 落盘后用 `QueueUpdateDraw` 重画一次；单次攒批上限 1MB / 2s 兜底防冻结；
  - 快捷键（Alt+K/J、Ctrl+U/D 等）到达时先落盘再立即生效，不会被并入缓冲。
  Unix 有 bracketed paste（一次 `EventPaste` 整段送），默认不启用攒批；
  `MIZAR_PASTE_BURST=1/0` 可强制开关。

- **输入框里方向键变成 `[D` / `[A`（Windows）**。部分 Windows 终端/ConPTY 组合
  不会把方向键翻译成 tcell 的专用 Key，而是把原始 VT 序列逐字符送上来：
  左箭头 = `ESC [ D`。tcell 拆成三个事件（KeyEsc、`'['`、`'D'`），tview 只认 Key，
  于是 `[D` 被当成普通文本塞进输入框；Home/End/Delete/F 键、Ctrl+方向键、
  Alt+字母也一并失效。现在新增 `cmd/mizar/esc_seq.go`：在 InputCapture 最前面
  把 ESC 开头的字符按 ≤120ms 的间隔拼回序列，命中已知编码就合成真正的按键
  （`ESC[A/B/C/D`、`ESC[H/F`、`ESC[1~`…`ESC[24~`、`ESC[1;5C` 带修饰键、
  `ESC O A`…、小键盘 `ESC O q`→`1`、`ESC` + 单字符 → Alt+字符）；
  命中 ConPTY 泄漏的鼠标序列（`ESC[<…M`、`ESC[M…`、`ESC[…M`）则整段吞掉并记录
  「最近在泄漏」；**认不出或半截超时的序列一律按原文补回输入框，绝不吞用户输入**。
  单击 Esc 行为不变（任务运行中仍走两段式确认；未运行时窗口到期后照常交给 tview
  收提示条，代价是 ~130ms 延迟）。Windows 默认开启，`MIZAR_ESC_SEQ=0` 可关闭。

- **聊天区出现「擦不掉的残留文字」**（Windows 尤其明显，屏幕右半边/上半区多出
  几行旧文字）。两类成因都是「有东西绕过 tcell 写终端」，tcell 认为那些格子还是
  自己画的，增量重绘永远不去覆盖：
  1. **绕过 tcell 的直写**：标准库 `log`（插件 hook 报错、供应商持久化失败、
     定时提醒……）写 stderr；`fmt.Printf`（定时提醒横幅）写 stdout；以及 OSC 52
     剪贴板序列 `\x1b]52;c;…` 直写 stderr。现在进入 TUI 后（`cmd/mizar/tui_output.go`）：
     标准 `log` 全部改道诊断日志（不丢信息、不上屏）；定时提醒改走聊天区；
     OSC 52 在 TUI 下不再写（由内部缓冲 + 系统剪贴板承担）。
  2. **CellBuffer 宽度落后于终端实际宽度**（窗口调整后 ConPTY 没送 resize 记录、
     tview 未重排）：此后每次 draw 只覆盖左侧，右侧永远保留上一次更宽窗口的内容。
     新增屏幕看门狗（`cmd/mizar/screen_watchdog.go`）：每 2s 比对 `screen.Size()`，
     变化即整屏强制重画；另在「空闲 ≥5s 且距上次重画 ≥10s」时也重画一次兜底
     （任务运行中/流式输出/拷贝模式一律不打扰）。
  3. **手动兜底**：`Ctrl+L` 或 `/redraw` 随时强制整屏重画（`resyncScreen` =
     重建内容 + `ForceDraw` + `Screen.Sync()`）。任务结束时也会自动 Sync 一次。
- **Ctrl+L / `/redraw` 触发整屏重绘时自锁，TUI 彻底无响应**（`cmd/mizar/tui.go`，
  与 v0.7.3 那次 ask 自死锁同一模式，此处是它第一次出现）。tview 的
  `Application.QueueUpdate` 语义是「投递后**阻塞等待**回调执行完」（`updates <- …` 后
  `<-ch`）。Ctrl+L 的 InputCapture 与 `/redraw` 的 `submitInput` 本身就跑在事件循环
  线程里，它们经 `tuiRequestResync` 再调 `QueueUpdate` —— 事件循环正卡在该回调内，
  永远回不到 `select` 消费队列，双方互等即成死锁：键盘全哑，只能杀进程。
  修复：按调用来源拆成两个入口，语义显式化 —— `resyncRequest()`（事件循环线程内同步
  重绘，tview 允许在直接事件处理与 queued update 中调用 `ForceDraw`）与
  `requestResyncFromGoroutine()`（非事件循环线程，如看门狗，才投递更新队列），
  重绘/排队入口做成可替换字段（`resyncScreenFn` / `queueUpdateFn`）便于测试注入。

### 测试

- `TestSizeChanged` / `TestResyncScreenRebuildsContent` / `TestResyncScreenNilSafe` /
  `TestPasteSkipScreenSyncPasses` / `TestTUIOutputDisciplineRedirectsLog` /
  `TestResyncScreenWatchdogStops`
- `resync_deadlock_test.go`：证明事件循环内请求重绘立即返回、goroutine 路径仍投递队列
  （锁住「Ctrl+L 自锁」这条不变式）。
- `TestEscSeqArrowLeft`（复现 `[D` 问题）、`TestEscSeqAllArrowsAndNav`（16 种编码）、
  `TestEscSeqCtrlArrowModifiers`、`TestEscSeqAltLetter`、`TestEscSeqLeakSwallowed`、
  `TestEscSeqUnknownKeepsInput`、`TestEscSeqArrowWhileIdle`、
  `TestEscSeqTruncatedFlush`、`TestEscSeqDecodeEnabledFor`
- `TestPasteBurstMergesIntoOneWrite` / `TestPasteBurstNewlinesKept` /
  `TestPasteBurstHotkeyNotSwallowed` / `TestPasteSkipScreenSuppressesShow` /
  `TestPasteBurstEnabledFor` / `TestPasteBurstGapWindows`
- `TestEscLeakBroadensWindowOrSuppresses` / `TestEscConfirmTwoStageWindows` /
  `TestEscConfirmExpires` / `TestEscConfirmEnabledFor`；
  原 `TestEscJunkWindowConstant` 改为按平台断言（Windows 窗口必须宽于 Unix）。

## [v0.7.1] — 2026-11-06

> 主题：**手感修复**。不改功能，只让两个天天会碰到的交互不再烦人：
> Windows 滚轮不再误取消任务，长任务跑着的时候输入框不再发涩。

### 版本

- `version` 提升到 **v0.7.1**（`cmd/mizar/main.go`），主页 `index.html` 版本徽章与
  最新动态同步（`/checkupdate` 读的就是这两处）。

### 变更

- **发布资产一律 xz 压缩**：内嵌 Zig 工具链后未压缩产物 126/119/168 MB，
  上传到 GitHub 时经常被 RST 或触发「60 秒无数据」超时。现在 `make release-xz`
  构建后自动 `xz -T0 -6`（→ 74/68/110 MB），CI workflow 也只上传 `.xz` 并清理
  release 上同名的裸二进制。下载后 `xz -d` 即可。

### 修复

- **Windows 滚轮不再误取消任务**：ConPTY 会把泄漏的鼠标事件还原成字符流
  （`ESC[<35;66;61M`），tcell 把它开头的 `ESC` 当成真正的 Esc —— 于是在聊天区滚
  一下滚轮就显示「任务已取消（当前步骤结束后停止）」，观感像按了 Esc 暂停。
  现在 Esc 先挂起 90ms 确认：紧跟坐标序列（含 tcell 合成的 `Alt+[`）则整段吞掉、
  任务继续跑；确认没有序列才真正取消（`cmd/mizar/esc_guard.go`）。
- **长任务运行时输入框卡顿**：密集的后台输出会让聊天区每 60~100ms 全量重绘一次。
  现在 ① 最近 30 条消息的 Markdown 渲染结果按内容缓存，不再每次重跑 glamour；
  ② 状态栏「上下文占用」按消息条数缓存，不再每次遍历全部消息重算 token；
  ③ bash 实时输出重绘合并，队列里最多一次待处理刷新。
- 模型选择器 `j`/`k` 移动方向与注释/测试不一致（j 向下、k 向上）。

### 性能（长任务运行时输入框不再发涩）

- **Markdown 渲染结果按内容缓存**：任务运行中聊天区每 60~100ms 全量重绘，
  此前每次都重跑 glamour。基准实测 30 条 2KB 消息 **52.7ms/次 → 1.28ms/次**，
  稳态（缓存命中）整体 `renderAllDirect` **0.49ms**。
- **状态栏「上下文占用」按消息条数缓存**：500 条消息下 **4.82ms → 1.4µs**（3455x）。
- **全量重绘请求合并**（`renderPending` 原子标记）：钩子/流式/bash 三路来源不再各自
  排队，事件循环里最多一个待处理重绘；spinner 也不再与重绘争队列。
- **性能回归测试**：`TestRenderPerfBudget`（稳态 <10ms 硬门槛）、
  `TestStatusBarCacheEffect`（断言缓存生效并打印倍数）、
  `TestRenderRequestCoalescing`，以及 `BenchmarkRenderAllDirectCold/Cached`。

## [v0.7.0] — 2026-11-05

> 主题：**把「计算」和「编译」都装进一个文件**。两条新路径（Zig→wasm 计算内核、
> 内嵌 Zig 工具链）指向同一目标——内网离线机器上，除了拷一个二进制，什么都别装。
> 全程保持 `CGO_ENABLED=0`、纯静态单文件、跨发行版（CentOS 7 / glibc 2.17）部署。

### 版本

- `version` 提升到 **v0.7.0**（`cmd/mizar/main.go`）。主页 `index.html` 的版本徽章同步
  （`/checkupdate` 读的就是这个 badge）。

### 发版矩阵（每个二进制只带自己那份归档）

| 产物 | 大小 | 内嵌 Zig 归档 |
|---|---|---|
| `mizar-linux-amd64` | 126 MB | `zig-x86_64-linux-0.17.1.tar.xz`（55 MB） |
| `mizar-linux-arm64` | 119 MB | `zig-aarch64-linux-0.17.1.tar.xz`（51 MB） |
| `mizar-windows-amd64.exe` | 168 MB | `zig-x86_64-windows-0.17.1.zip`（96 MB） |

不内嵌 Zig 的裸二进制为 **74 MB**（tar.gz 23 MB）。

### 升级提示

- Zig 归档属构建产物，`internal/zigboot/zigdist/` 已被 `.gitignore` 忽略；
  **未内嵌时二进制照常构建**，只是 `/zig` 会提示未内嵌。
- 发版请用 `make release`（自动按平台重排 `zigdist/`），不要手工往目录里塞三个包——
  否则任何架构的二进制都会多背 100 MB。
- 运行时只释放到 `~/.cache/mizar/zig/<平台>/`，**不写 `/usr/local/bin`、不建系统软链接**；
  需要 PATH 里敲 `zig` 自行 `export PATH=...`。

### 详细变更

### ✨ 新增（形态 A 补齐 + 形态 B 脚手架）

- **形态 A 补齐**：插件现在可以通过宿主函数 `wasm_invoke` / `wasm_invoke_b64` /
  `wasm_kernels` 调用任意符合「通用 ABI」的 Zig wasm 内核（`internal/engine/wasmhost.go`），
  不再局限于内置的 `count_tokens`/`bigram`。搭配 `extensions/wasm_demo.ts` 示例插件与
  `internal/plugins/wasm_demo_test.go` 端到端测试（含旧版宿主缺失时的降级验证）。
- **形态 B 脚手架**：`/zig new-mcp <dir>` 生成零依赖 Zig MCP server 骨架
  （按行 JSON-RPC 2.0，已实现 `initialize`/`tools/list`/`tools/call`，含 `echo` 与
  `hostname` 示例工具）；`/zig new-wasm <dir>` 生成 wasm 内核骨架。两者内嵌在
  `internal/zigboot/templates/`，离线可用。
- **文档**：`docs/zig-plugin-forms.md` 对比两种形态，并逐层解释「Zig 二进制为什么不能
  像 .ts 插件那样热加载」以及 `/mcp reload` 为何是「重编译 + reload」级别的近似热加载。

### ✨ 新增（内嵌 Zig 工具链 + `/zig` 命令：内网现场编译）

- **`internal/zigboot`**：把官方 Zig 归档用 `go:embed` 内嵌进二进制，运行时按需释放到 `~/.cache/mizar/zig/<平台>/`。目标机拷一个二进制即可**现场编译 C/Zig**（`zig cc` 也是 C 编译器），产物是独立可执行文件，再由 `bash` 工具以 `exec` 调用——**不涉及 cgo，`CGO_ENABLED=0` 与纯静态单文件部署模型不变**。
- **原子解压**：先解到 `<目标>.tmp`，校验 `zig` 可执行文件存在且置可执行位后再 `rename` 覆盖。避免中途失败留下半个 zig 被幂等短路误判为「已就绪」（实测踩过：EOF 中断后残留残次文件）。
- **`/zig` 命令**：`/zig` 看状态（版本/是否内嵌/是否已释放/缓存路径）、`/zig init` 释放（幂等，`-f` 强制重放）、`/zig path` 打印路径、`/zig clean` 清运行时缓存。
- **`scripts/fetch-zig.sh`**：按架构下载官方归档，**缓存优先**（`~/.cache/zig`，命中且 shasum 校验通过则不联网，内网友好）。支持 `--embed`（复制进仓库供内嵌）、`--arch`、`--version`、`--offline-check`、`--clean`。
- **`make zig-fetch / zig-embed / zig-clean`**：构建期辅助目标。归档目录 `internal/zigboot/zigdist/` 被 `.gitignore` 忽略（构建产物，约 55~60 MB）；**未内嵌时二进制照常构建**，只是 `/zig` 提示未内嵌。
- **一包一架构：每个二进制只嵌自己那份 Zig**。`go:embed all:zigdist` 是目录级的，无法按 `GOARCH` 条件排除，两个归档同时存在会让任何架构的二进制都多背 50 MB。新增 **`scripts/zigdist-select.sh`**（`make zig-select PLAT=...`）在每次构建前重排 `zigdist/`；`make release` 自动串好：linux/amd64 只嵌 `x86_64-linux`、linux/arm64 只嵌 `aarch64-linux`、windows/amd64 只嵌 `x86_64-windows`。另加 `make release-amd64 / release-arm64 / release-windows` 单平台目标。
- **Windows 也支持**：`.zip` 归档走 `archive/zip` 解压（与 `.tar.xz` 同一套剥顶层目录逻辑，`zig.exe` 落在解压根）。顺手修掉 `zip.NewReader(strings.NewReader(string(data)))` 白拷一份 95 MB string 的浪费，改用 `bytes.NewReader`。
- **不污染系统 PATH**：只释放到 `~/.cache/mizar/zig/<平台>/`，**绝不写 `/usr/local/bin`、不建系统级软链接**（内网常多用户/无 sudo/受限容器，且可能并存多个 Mizar 版本）。需要直接敲 `zig` 时自己 `export PATH=...` 即可。释放目录可用 `MIZAR_ZIG_CACHE` 整体改址（也用于测试隔离——早前 `go test` 并行跑不同包时，`Clean` 会撞上正在解压的 `.tmp` 报 `directory not empty`）。
- **为什么不是随包带 gcc**：内网机器自带 gcc 常很老（CentOS 7 为 4.8.5），且交叉编译产物会绑定编译机 glibc 版本；「产物为独立进程、exec 调用」让 **glibc 天然一致**（现场编现场跑）。Zig 单包自带 C 编译器与各版本 glibc stub，一个包覆盖全平台交叉（`zig cc -target x86_64-linux-gnu.2.17`）。

### ✨ 新增（Zig→wasm 计算内核基础设施）

- **`internal/wasmkern`**：在进程内运行 Zig 编译的 WebAssembly 计算内核。运行时用 wazero（**纯 Go，无 cgo**），因此 `CGO_ENABLED=0`、纯静态单文件、跨发行版部署、Windows 交叉编译等前提**全部不变**。实测二进制增量 +2684 KB（67.85 → 70.47 MB，+3.86%），Windows/arm64 交叉编译均正常。
- **内嵌 + 惰性编译 + 实例池**：`.wasm` 用 `go:embed` 随二进制发布，运行时无需外部文件；编译结果进 `CompilationCache` 多实例共享；模块实例放 `sync.Pool`（wazero 实例非并发安全）。冷启动实测 2–4ms，单次调用固定开销约 3µs。
- **两段式调用 API**：`Load(data)` 一次写入线性内存 + `CallLoaded(fn, ptr, len)` 反复计算，避免大输入重复拷贝。线性内存按 64KiB 页自动扩容，已测 4MB 级输入。
- **`kernels/count_tokens.zig`**：与 Go 参考实现逐字节同口径的 token 估算内核（CJK 按字符、其余 4 字符/token），含 UTF-8 解码与边界码点处理，产物 6.3 KB。
- **宿主函数接入**：`count_tokens` 现在优先尝试 wasm 内核，失败自动回退纯 Go，功能零风险。
- **`make zig-kernels`**：重编内核的辅助目标。产物已提交，**正常构建/发布不依赖 zig**。
- **开关**：`MIZAR_WASM_KERNEL=force` 强制走 wasm、`=0` 全部禁用。

### ✨ 新增（`bigram` 分词内核 + 记忆检索批量打分）

- **`internal/wasmkern/bigram.zig`**：零分配 bigram/整词分词内核（11.9 KB）。token 以 `(offset,len)` u32 对输出，指回线性内存里的输入缓冲区，不复制内容；去重 + 停用词过滤在内核内的「代际戳」哈希表完成（每次调用只 `cur_gen++`，不清表），语义与 `memory.ts` 的 `tokenize()` 逐 token 一致。
- **修复内核静态数据边界 bug**：`kernel_data_end()` 原先只覆盖两张哈希表，漏算了排在后面的 `cur_gen` / `inited`，导致 Go 侧写输入时把它们踩掉——表现为**第一次调用正常、之后每次返回 0**（并发场景全失败）。现改为对所有全局变量取最大值，并加了回归测试。
- **`internal/engine/memscore.go`**：新增两个纯函数宿主函数
  - `mem_tokenize(text)`：按 memory 插件规则分词并用空格拼接（CJK unigram+bigram、ASCII 整词、停用词过滤、去重）
  - `mem_score(query, docs)`：对一批记忆的 tokens 列**批量**打分，一次跨边界返回分数数组
- **`memory.ts` 改造**：`mem_write` 的 tokens 生成走 `mem_tokenize`，`mem_search` 的打分循环走 `mem_score`；宿主函数缺失时自动降级回本地 `tokenize()`/`similarity()`，老宿主上行为不变。
- **开关统一**：`MIZAR_WASM_BIGRAM` 的判定收敛到 `wasmkern.BigramAvailable()`，宿主与上层只有一个真相来源。新增 `MIZAR_WASM_VERIFY=1` 做内核/Go 交叉校验。

### 📊 实测结论（记忆检索打分）

2000 条真实记忆（每条 tokens 约 120 字符），查询「中文分词记忆检索的性能测试」（i7-10700）：

| 路径 | 耗时 | 分配 |
|---|---|---|
| goja 里逐条 `similarity()`（改造前） | **102 ms** | 372k allocs |
| 宿主函数 `mem_score` 批量打分（改造后） | **10.8 ms** | 4.2k allocs |

**9.4×，且收益来自「把循环搬出 goja」而不是 wasm。**

分词两条路径对比（同一算法，纯 Go vs wasm 内核）：

| 输入规模 | 纯 Go | wasm 内核 |
|---|---|---|
| 1 段（约 120 字） | 9.5 µs | 37.6 µs |
| 3 段 | 28 µs | 69 µs |
| 10 段 | 79 µs | 127 µs |

**任何尺寸下内核都更慢**——要把整段输入写进线性内存再读回 span，两次拷贝的开销超过 Go `for range string` 的切分。因此 `memTokenize` 默认走纯 Go，内核仅在 `MIZAR_WASM_BIGRAM=force` 时启用（用于对照与压测）。

### 📊 实测结论（避免误判，记录在此）

「把纯计算下沉到 wasm 一定更快」是错觉。同一算法三方对比（i7-10700）：

| 实现 | 100KB 混合文本 | 说明 |
|---|---|---|
| goja 里 JS 循环（插件现状） | **95.4 ms** | 831556 allocs，真痛点 |
| wasm 内核 | **368 µs** | 比 goja 快 **259×** |
| 纯 Go 原生 | **137 µs** | 比 wasm 还快 2.7× |

- 跨边界调用 + 线性内存拷贝的固定成本（约 5µs/次）在小输入上完全吃掉语言差距：9 字节输入纯 Go 13.8ns vs wasm 5.2µs（差 370×）。
- 因此 `count_tokens` **默认走纯 Go**（`wantKernel()` 默认 false），wasm 通路仅在 `force` 模式下用于验证与压测。
- 真正的收益场景是「goja 里的重计算」——那是 **259×** 的差距。后续候选内核（`seg_cut` 大词典分词、严格 JSON 校验）须先用 `bench_test.go` 量化 Go 侧确实慢再下沉。

### 🧪 补充实测（wasm 除启动外的影响面，详见 [docs/zig-wasm-eval.md](zig-wasm-eval.md)）

回答「独立 wasm 是不是只慢在启动」这个问题——**不是**。逐项实测：

| 影响面 | 实测 | 严重度 |
|---|---|---|
| 单次调用 | 纯 Zig 原生 1.42 µs / 纯 Go 7.70 µs / **wasm 16.5 µs** | 🔴 慢 2–5× |
| 边界成本占比 | 空调用 132 ns + `mem.Write` 30B 9 ns，只占 16.5 µs 的 **0.8%** | — |
| 批量 2000 条 | wasm 96.6 ms vs Go 56.1 ms（**1.72× 慢**），但分配 18.3k vs 338k（**少 18×**） | 🔴/取tradeoff |
| 内存 | 单实例线性内存 **1152 KB**；64 并发池化峰值 ≈ 70 MB | 🟡 |
| 延迟稳定性 | 稳态 23 µs → `runtime.GC()` ×2 → **首次 2.06 ms** → 回 15 µs | 🟡 |
| 实例化 | 全新 runtime+实例化 **2.45 ms/次**（`CompilationCache` 省编译但省不了实例化） | 🟡 |
| 可调试性 | 无 Go 栈、pprof 全归 `wasmcall`、dlv 不能单步、改逻辑须重编 | 🔴 |
| 能力边界 | `wasm32-freestanding` 无 IO/无线程/栈受限/无 SIMD | 🟡 |
| 安全 | 越界写触发 trap（不再静默踩内存） | ✅ 唯一硬收益 |

**关键结论：16.5 µs 里只有 0.14 µs 是跨边界，剩下全是 Go 侧封装搬运成本**——
为安全封装付的胶水钱比 wasm 调用本身贵 100×。所以换内核写法救不了，
要么接受、要么别在这条热路径上用。

因此 `bigram` / `count_tokens` 内核**默认走纯 Go** 的决策经得起数据检验：
wasm 该用在「不可信计算 + 低频 + 单次 >10ms」的窄交集里（如用户上传的
沙箱计算逻辑、大词典分词），而不是每次记忆检索都跑的热路径。

### 📝 备注

- `cmd/mizar` 的 `TestModelPickerMoveKeysHandled` 在改动前后**均失败**（`k 后选中 = "m3", want m1`），与本变更无关，属既有问题。

---

## [v0.5.9]

### ✨ 新增（`!` 本地 bash 直执行）

- **输入框以 `!` 开头即本地 bash 直执行**：命令不经模型、不触发工具调用，`bash -c` 运行（30 秒超时，stderr 合并到 stdout），结果与错误都展示出来。
- **命令与输出纳入对话历史**：写入 `agent.Initial` 与会话文件（user=`!cmd`、assistant=`$ cmd\n<输出>`），下一轮模型能看到这次操作，可以基于结果继续推理。CLI / TUI 两条路径都覆盖。
- **TUI 异步渲染**：命令立即以 user 角色显示，输出以 `cmd` 角色异步追加（`cmd` 角色保留原始换行，不按 markdown 重排）。
- **空命令保护**：单独输入 `!`（或 `!   `）提示用法，不执行任何东西。
- **典型用途**：`!ls -la`、`!git status`、`!cat config.json | head -20`、`!df -h` 等快速查环境的命令；需要模型基于输出推理时直接在下一条消息里发任务即可。
- **banner 提示同步**：TUI 启动提示新增「本地 bash：!开头直接执行」一行。
- **实现**：`cmd/mizar/helpers.go` 新增 `runUserBash`（`bash -c` + 30s 超时 + env 继承）与 `buildBashEchoContent`（命令回显统一格式）；`cmd/mizar/interactive.go` 经典 readline 分支 + `cmd/mizar/tui.go::submitInput` 顶部拦截（在 `!` 判断里 `return`，避免被后续路径当成任务或 steer 注入）。

---

## [v0.5.8]

### ✨ 改进（Alt+C 拷贝模式重做）

- **支持跳行选不连续行**：`↑/↓` 移光标 → `v/空格` 标记/取消当前行（`✓` 显示）→ 跳到另一行再 `v` 累加，`y` 复制所有标记行。之前必须连续区间。
- **范围选区显式激活**：`r` 进入范围模式（锚点=当前行），`↑/↓` 扩展连续选区，`y` 复制。`y` 不再误触发范围复制——必须显式按 `r`，避免一按就把整屏复制走。
- **状态栏立即刷新**：复制成功后前后各调一次 `statusBarDirect()`，不再等下一帧。
- **↑↓ 不再误改输入框**：拷贝模式下 ↑/↓ 交给 `copyMove`，不触发历史浏览。
- **Ctrl+Q 统一复制**：输入框有选区时复制选区，无选区时复制最近一条 AI 回复（与 Alt+L 同路径）。
- **banner 提示更新**：复制粘贴行改为「Alt+C 拷贝模式 / Alt+L 复制最近回复 / 输入框 Ctrl+Q 复制 Ctrl+V 粘贴」。

---

## [v0.5.7]

### 🐞 修复（空工具名导致上游 11133）

- **根因**：模型丢失 `tool` 字段且 args 里无法猜出工具时，旧实现仍继续执行并把 `ToolCallRef{ID, Name:"", Args}` 写进历史；编码层原样发出 `tool_calls[].function.name == ""`，上游一律拒绝——workbuddy 回通用 `11133`（根因被网关吞掉）、stepfun/agnes 回 `tool_calls.function.name is required`。
- **源头拦截**（`agent/loop.go runOneToolCall`）：空工具名且猜不出时不再往下走，直接注入「第 i/n 个工具调用缺少工具名」纠正提示让模型重发。与既有空参数兜底同形态（普通 assistant 文本 + user 纠正，不标 `KindToolCall`，避免触发另一类 `tool calls and tool results do not match` 400）。
- **编码层兜底**（`llm/openai.go`）：`encodeToolCallMsg` 过滤空名调用（无法表达则不声明）；`pairedCallIDs` 同步排除空名调用，否则其结果会以孤立 `role:"tool"` 发出。
- **信息不丢**：空名调用对应的工具结果降级为普通 user 文本，历史仍可读。
- **测试**：`internal/llm/empty_toolname_test.go`（空名不发 / 混合场景只保留合法调用 / 结果降级不丢失）、`internal/agent/empty_toolname_test.go`（循环内不写空名 `ToolCallRef` 且注入纠正提示）。

### ✨ 新增（自定义 User-Agent）

- **`/config user_agent <字符串>`**：设置自定义 User-Agent，立即生效并持久化到 `~/.mizar/config.json` 的 `user_agent` 字段（支持含空格，如 `/config user_agent MyApp/1.0 (contact: me@example.com)`）。
- **清除**：`/config user_agent -`（或 `reset`/`default`）恢复 Go 默认 UA，并同步落盘。
- **全路径覆盖**：`internal/llm` 的 6 处出站请求统一经 `applyUA` 注入（ChatWithTools 非流式/流式、AIChat、AIChatStream、Chat、SummarizeMessages），未设置时不覆盖 Go 默认。
- **加载/同步**：启动时从配置注入；`/reload` 重新应用；`/save`、`/provider`、`/model`、`/apikey` 的持久化段同步 `user_agent`，不会因改其它项而丢失。

### 🐞 修复（压缩阈值）

- **`/config context_window` 改小窗口后压缩阈值不同步**：补齐与启动一致的 `KeepRecentTokens` 下限兜底（≥500），避免 keepRecent 过小导致压缩后仍超阈值、反复触发。

---

## [v0.5.6]

### ✨ 新增（`/checkupdate` 版本检查）

- **`/checkupdate`**：从项目主页 `https://icefairy.github.io/mizar/` 抓取最新版本号与更新内容，与当前版本比对后给出结论。
- **只提醒不自动更新**：明确告知用户需自行替换二进制，命令本身不下载、不修改任何文件。
- **三种结论都有明确输出**：发现新版（含标题 + 正文摘要 + 下载地址）、已是最新、本地版本更新（开发版）。
- **降级安全**：网络不可达、HTTP 非 200、站点结构变更导致解析不出——一律返回友好提示并附站点地址，绝不静默也不影响其他功能。
- 实现零新依赖：仅用 `regexp` 解析站点固定的两个位置（`class="badge"` 徽章、最新动态首条 `<h3>`+`<p>`），20 秒超时保护。

---

## [v0.5.5]

### ✨ 新增（`/chat` 直连对话）

- **`/chat <内容>`**：不注入系统提示词、工具定义、技能索引、会话历史，只把这句话直接发给当前模型，沿用当前 **模型 + 思考等级**。适合临时问答、模型自检、对照「无提示词」下的原始回答。
- **不污染会话**：不走 `Agent.Run()`、不读也不写 `a.Initial`、不落盘。纯旁路，聊完即忘。
- 实测对照：`/chat 你知道自己是什么系统吗？` → 模型回答自身原生身份（混元 / 腾讯），而非 Mizar，确认提示词注入为零。

---

## [v0.5.4]

### ✨ 新增（上下文自愈）

- **上下文溢出自动自愈**：当 `context_window` 配置得比模型真实上限大时，任何消息都会持续撞 400（最大上下文超限），此前只能手工删会话。现在检测到溢出后按 **10% → 20% → 40% → 60%** 递进裁剪并自动重试，最多四档；裁剪顺序为「超大工具结果（>4000 token，置占位保留调用配对）→ 最老的消息」，`system` 与最新消息永远保留。
- **自愈结果落盘**：裁剪后写入一条 `{"type":"compaction","emergency":true,...}` 记录，下次 `Load` 直接从保留起点重建上下文——用户退出再进来不会重新撞一次 400。原始消息一行不删，导出/查看仍是完整历史。
- **界面明确提示**：裁剪时输出「⚠ 上下文超限：已临时裁剪 N% 历史消息（保留 M 条）」，不静默降级。

### ✨ 新增（压缩持久化）

- **压缩记录落盘（对齐 pi 的 CompactionEntry）**：此前压缩摘要只存在于进程内存，会话文件仍是全量历史，导致**每次续接都重新压缩一遍**、压缩成果跨进程归零。现在压缩发生时追加一条 `{"type":"compaction","summary":...,"first_kept_index":N,"tokens_before":M}` 记录，加载时重建为「摘要 + 保留范围 + 压缩后新增消息」。
- **原始对话不丢**：压缩是**追加记录**而非改写历史，JSONL 中每一行原始消息都保留；新增 `Store.LoadRaw()` 供导出/诊断读取完整历史。
- **旧会话向后兼容**：无 `type` 字段的行仍按普通消息解析，存量会话无需迁移。

### 🔧 工具链

- **`--no-mcp`**：跳过 MCP registry 初始化，`mcp_call` 不可用（对齐 pi 的 `--no-mcp`）。
- **工具禁用支持 glob**：`SetDisabledTools` 接受 `mcp__redis__*`、`*` 等通配符，一次关掉某个 MCP server 的全部工具。
- **摘要输出预算跟随模型上限**：`EffectiveSummaryTokens` 取代硬编码 1500（默认 1500、封顶 8000、取模型 output limit 一半），修掉推理型模型把预算耗在 reasoning 上导致 `generation hit the token cap` 的问题；新增 `config.max_output`。

---

## [v0.5.3]

### ✨ 新增（时间感知）

- **会话消息带时间戳**：`~/.mizar/sessions/**/*.jsonl` 每条消息新增 `timestamp`（RFC3339 毫秒，本地时区），在 `Store.Append` 单点自动补写，所有调用方（TUI / interactive / `-task`）零改动；已设置则不覆盖。Web UI 会话（`~/.mizar/webui.json`）同步增加 `ts`，旧数据加载时继承会话创建时间兑底，消息气泡展示时间（当天只显时分，跨天带日期）。
- **模型能感知时间间隔**：长会话常常隔一天才回来继续，此前模型看不到任何时间信息，容易把隔天续接当成刚才的连续对话。现在 `Agent.Run` 每轮注入一条 system「当前实时时间」作为准确基准；历史最后一条消息距现在超过 **1 小时**时额外插入【时间提示】，显式说明已过去多久（如「3 天 2 小时」）并提示不要假定上下文连贯、涉及时效/文件状态/服务状态先重新核实。

### 🔧 设计取舍

- 当前时间**不进** `SystemPrompt()`：那里有系统提示词缓存且属于 prefix cache 区，逐轮变动会打穿缓存。改为作为增量追加在 system 之后。
- 注入只作用于本次请求的 msgs 副本，**不写回** `a.Initial`，避免时间提示逐轮累积。
- 短间隔（< 1h）静默：一问一答是常态，逐条提醒只是噪声。
- 无时间戳的旧会话不编造提示，行为与之前完全一致（存量会话无需迁移即可续接）。

---

## [v0.5.2]

### 🐛 修复（工具调用配对断裂 → 上游 400）

- **长会话中途 400「tool calls and tool results do not match」**：部分上游（实测 codebuddy，错误码 11148）严格要求每个 `tool_calls` 都有 `role:"tool"` 回应。触发路径是两条**纠正提示**分支——工具参数为空（`args` 为 `""`/`{}`）、`respond` 缺 `text`——它们注入的 assistant 消息被误标为 `tool_call` 却**没有调用记录、也没有工具结果**，编码层又从内容里还原出一个调用，于是发出「有调用无结果」的非法序列。
- **根因修复**：这两处纠正提示不再标记为工具调用（它们是提示，不是调用）。
- **编码层兜底不变式**：新增配对预扫描，**只有确实会收到结果的调用才写入 `tool_calls`**；反向孤儿调用降级为纯文本，绝不发出孤儿调用。旧会话（工具结果缺 `tool_call_id`）按出现顺序回退配对，不再整段降级丢上下文。
- **兼容存量会话**：26 个历史会话文件存在同类残留，修复后无需手工清理即可正常续接（57 个会话全部校验通过）。

### 🐛 修复（/model 选择器按键）

- **按 Enter 无反应、清单不消失**：选择器按键判断排在「Enter 发送」之后，而选择器打开时输入框已被清空 → 发送空消息被直接忽略，既不确认也不关闭。现已前置到所有 Enter/↑↓ 处理之前（含粘贴换行防护与历史浏览），`↑↓` 不会再被历史浏览吃掉，`Esc`/`q` 也能正常关闭。
- 选择器确认时命令注册表不可用不再 panic，改为明确报错。

---

## [v0.5.1]

### ✨ 新增（/model 上下键选择器）

- **TUI 下 /model 直接弹清单**：旧版只打印清单、还要手打一遍模型全名（长名字错一个字符就是 404）。现在输入 /model 后台拉取清单并弹出选择器，**↑/↓ 或 j/k 移动、Enter 确认、Esc/q 取消**；当前模型标 `*`，光标初始就落在当前模型上，超长清单有滚动提示。
- **唯一前缀匹配**：/model <名称> 支持少打几个字符的模糊匹配；歧义时宁可不切。
- 经典 readline / Web UI / `-task` 模式行为不变（无参仍打印清单）。

### 🐛 修复（TUI 渲染）

- **/help 换行丢失**：命令输出是纯文本清单却被塞进 markdown 渲染（glamour），被按段落重排合并换行、把 `<name>` 当 HTML 标签吞掉。命令输出改用独立 `cmd` 角色渲染（不走 glamour）。
- **末尾几行丢色**：正文里的 `[...]`（如描述里的 `[args]`）被 tview 当颜色标签解析，重置颜色状态后后续行全部变默认色（清单是随机序，所以丢色范围不固定）。user/bot/cmd/err/tool 正文统一 `tview.Escape` 后再上色。
- **两个非法 tview 色名**：`cyan`/`magenta` 不是合法色名，工具行/状态栏分隔符/等待进度一直渲染为默认色，已改为等价的 `teal`/`fuchsia`。

### 🔧 改进

- **token 估算非 CJK 从 4 字符/token 收敛到 3.5**（对齐 pi）：4 会低估 ASCII 密集内容（日志/JSON/源码）的 token，导致压缩触发偏晚、请求撞上下文上限。
- **/model 配置写入失败不再静默**：原来只 log 仍返回成功（切换成功但没落盘，重启静默回退），现在返回错误。

---

## [v0.5.0]

### ✨ 新增（插件启用/禁用/重载）

- **插件级启用/禁用**：新增 `/list_plugins`（列出插件及状态：✅ 已加载 / ⛔ 已禁用 / ⚠️ 加载失败）、`/disable_plugin <名>`（立即卸载并持久化到 `~/.mizar/extensions/.disabled.json`）、`/enable_plugin <名>`（取消禁用并加载）、`/reload_plugins`（重载全部，已禁用的保持禁用）。
- **持久化禁用清单**：禁用状态写入插件目录下的 `.disabled.json`，重启后依然生效；`/list_plugins` 支持省略扩展名（`memory` → `memory.ts`）。
- **用途**：一个二进制可同时满足多种记忆后端——内置本地 SQLite 版开箱即用，需要与其它 agent 共用记忆时，`/disable_plugin memory.ts` 换成自己的（如 HMEM 版）即可。

### ✨ 改进（记忆插件自托管化 + HMEM 版内置）

- **`memory.ts` 改为自托管 SQLite**：数据存在本地单文件 `~/.mizar/memory/mem.db`，**零外部服务、零依赖**，随二进制发布即用。此前是 HMEM C/S 版，离不开独立部署的 HMEM Server，不适合随包发布。
- **内置 HMEM 服务端版 `memory_hmem.ts`**：连接 [HMEM Server](https://github.com/icefairy/hmem_hermes_agent)（向量+关键词混合检索、反思引擎、知识图谱），实现**多 agent 共用一套记忆**。默认**禁用**（需自建服务），用 `/disable_plugin memory.ts` + `/enable_plugin memory_hmem.ts` 切换。两个插件导出同名 `mem_*` 工具，同时启用会冲突——加载器会打印冲突警告。
- **中文分词检索**（SQLite 版）：中文按**二元组（bigram）**切分 + 单字，英文/数字按整词，过滤停用词；用「覆盖率 75% + 精确度 25%」加权打分（按 token 长度加权），返回相似度最高的若干条（**默认 3 条**）。工具：`mem_write`/`mem_search`/`mem_list`/`mem_get`/`mem_delete`/`mem_stats`/`mem_clear`。
- **新增宿主函数 `env(name)`**：插件可读环境变量定位 `HOME`，不再硬编码 `/root`（`db.ts`、`image_vision.ts`、`memory_hmem.ts` 均用）。

---

## [v0.4.9]

### ✨ 新增（Markdown 渲染补全）

- **表格**：支持 GFM 表格（`| a | b |` + 分隔行），含左/中/右对齐（`:---`/`:--:`/`---:`）、表头样式、斑马纹、横向滚动。
- **删除线** `~~x~~`、**高亮** `==x==`、**图片** `![alt](url)`。
- **任务列表** `- [ ]` / `- [x]`（渲染为勾选框）。
- **嵌套列表**：无序/有序列表支持缩进嵌套（含混合嵌套）。

### ✨ 新增（内置插件与技能随二进制发布）

- **内置资产自动释放**：`assets/` 下的默认插件与技能用 `go:embed` 内嵌进二进制，**首次运行时自动释放**到 `~/.mizar/extensions` 与 `~/.mizar/skills`。**只补缺、不覆盖**（已存在的文件一律跳过，保护用户修改）；`--no-assets` 可关闭。
- **内置数据库插件 `db.ts`**：PostgreSQL / MySQL / SQLite 常用增删改查——`db_conn`（连接配置管理）/`db_tables`/`db_schema`/`db_query`/`db_exec`/`db_insert`/`db_update`/`db_delete`/`db_count`/`db_close`。连接信息由用户或其他技能提供（`~/.mizar/db_connections.json` 或内联 dsn）。`db_update`/`db_delete` 强制 `where`（防全表误操作）。
- **内置图片识别插件 `image_vision.ts`**：多模态模型识别图片（通用版，从 `~/.mizar/config.json` 读配置）。
- **内置技能**：`handoff`（交接）、`memory`（全局记忆）、`database`（数据库操作）。

### ✨ 改进（技能支持子目录）

- **技能加载支持子目录布局** `<name>/SKILL.md`（可携带 `references/` 等附属文件），与顶层单文件 `<name>.md` 兼容；同名时子目录优先。此前 `skill_manager` 工具按子目录写入，加载器却只认顶层文件——现在两者一致。

---

## [v0.4.8]

### ✨ 改进（Agent 模式过程展示）

- **工具调用分组折叠**：Agent 模式一轮对话现在组织为「用户提问 → 工作过程（默认折叠）→ 最终答复」三部分。思考、工具调用、工具结果全部收进「工作过程」分组，摘要栏显示步数（如「工作过程 · 7 步」），点击展开查看。最终答复独立成气泡，便于快速定位。
- **紧凑单行展示**：工作过程内每条工具调用压缩为单行（工具名 + 参数预览，超长省略），结果也只显示单行预览，不再产生大片空白。
- **去除空气泡**：工具返回空白内容时不再渲染空的「工具」「结果」气泡。

### 🐛 修复

- **多行内容挤成一行**：用户发送的带换行消息在气泡内被折叠为空格挤在一起；现用户消息气泡 `white-space: pre-wrap`，换行正常保留。

---

## [v0.4.7]

### ✨ 新增（Web UI 体验增强）

- **侧栏锁定常驻**：侧栏新增 📌 按钮，锁定后 PC 端侧栏常驻不被自动收起（状态存 localStorage）。
- **暗黑 / 明亮主题切换**：顶栏 🌙/☀️ 按钮一键切换，CSS 变量实现；首次访问跟随系统偏好，选择持久化。
- **快捷参数行**：输入框上方新增「模型 + 思考等级」快捷行，改完即时保存生效，无需进设置面板。
- **最大历史条数设置**：新增 `max_history`（默认 50），限制**普通对话模式**最多发送的历史消息条数，避免长会话无限追加导致出错；**Agent 模式不受此限制**（走完整工具循环）。
- **Markdown 渲染**：对话条目支持各级标题（h1-h6）、代码块（带语言标签 + 独立复制按钮）、行内代码、粗体/斜体、列表、引用、链接、分隔线。
- **逐条复制**：每条消息（用户与 AI）均有「复制」按钮；代码块另有独立复制按钮。

### 🎨 改进

- **消息左右对齐**：代表用户的「我」靠右，代表 AI 的「开阳」靠左。
- **输入框 5 行高度**：输入框默认 5 行，超出纵向滚动；全站滚动条美化（细圆角、主题配色）。

### 🐛 修复

- **思考框光标一直闪烁**：有思考的模型输出时，思考块的光标在正文开始后仍持续闪烁，且发新对话也不消失。现在正文开始即停止思考块光标，本轮结束清除全部光标状态。

---

## [Unreleased]

### 💥 破坏性变更

- **移除 `todo_write`，保留 pi 式 `todo`**：两者此前**同时注册**（`todo, todo_write`），语义不同（整表替换 vs 动作式 API）、状态各自独立、`/todos` 只读后者——模型随机选一个，造成待办状态与实际展示不一致。现只保留 `todo`（list/add/toggle/clear，状态随会话持久化并回放重建）。依赖 `todo_write` 整表替换语义的场景请改用逐项 `add`/`toggle`。

### ✨ 新增

- **Windows 恢复鼠标支持（滚轮滚动 / 拖选复制 / 右键粘贴）**：此前 Windows 默认关闭鼠标上报
  ——tcell v2.8.x 在 ConPTY 下会把鼠标事件双重编码成字符泄漏进输入框（`[<35;66;61M…`），
  且序列以 ESC 开头会被误判成「取消任务」（见 `platform_input.go` 注释）。
  - **根因已消除**：升级 `tcell v2.8.1 → v2.13.10`。新版在 Windows 上改用 terminfo 屏 +
    win32-input-mode，输入走 VT 字节流解析，X10/SGR 鼠标序列由 `inputProcessor` 正确还原为
    `EventMouse`；Windows Terminal 也把鼠标作为标准 VT 序列回传。故**各平台默认开启鼠标**，
    体验与 pi 等 agent 一致。
  - **保留全部兜底**：万一碰到仍会泄漏字符的老终端，`esc_guard.go` 吞掉泄漏序列（滚轮不误杀）、
    `esc_seq.go` 整段吞掉、Windows 的 Esc 取消默认两段式确认。
  - **新增 `/mouse` 命令**（`cmd/mizar/mousecmd.go`）：`/mouse` 查看状态、`/mouse on|off|toggle`
    立即切换并持久化到 `config.json` 的 `mouse` 字段；启动时恢复。仍支持 `MIZAR_MOUSE=0/1`。
  - 关闭鼠标后自动提示改用终端原生拖选 + `Ctrl+Shift+C/V`，键盘 `Alt+C` 拷贝模式与 `PgUp/PgDn` 不受影响。
  - 顺带修：`registerTUISetMouse` 在屏幕未装配（单测/Run 之前）时不碰 Application，
    避免 tview `QueueUpdate` 在事件循环未启动时永久阻塞（曾导致 `/mouse` 测试挂死）。

- **跨平台 shell 适配（Windows 命令行兼容性）**：此前 `bash` 工具、目标门禁（QualityGate）、
  TUI 的 `!` 前缀命令都硬编码 `bash -c` / `sh -c`，在 Windows（以 PowerShell 启动、未装
  WSL/Git-Bash 的机器）上直接 `exec: "bash": executable file not found`，AI 侧表现为「命令全挂」。
  现新增 `internal/shell` 包统一选择执行器：
  - **Unix**：`bash` → `sh`
  - **Windows**：`pwsh.exe`（PowerShell 7）→ `powershell.exe`（系统自带 5.1）→ `cmd.exe`
  - 可用环境变量 `MIZAR_SHELL` 覆盖（如 `MIZAR_SHELL=C:\Program Files\Git\bin\bash.exe` 走 Git-Bash）
  - **为什么优先 PowerShell 而非 cmd**：cmd 只有极简批处理语法（无变量表达式/无对象管道/错误处理弱），
    模型输出的稍复杂命令几乎必然失败；PowerShell 语义完整、Win10+ 系统自带，模型先验知识也更充分。
    cmd 仅作最后兜底。
  - **PowerShell 用 `-EncodedCommand`（base64/UTF-16LE）**：绕开 Windows 命令行参数二次转义，
    命令中含双引号、换行、中文、`&` 时不再被拆坏。
  - **输出编码统一 UTF-8**：PowerShell 前导 `[Console]::OutputEncoding=UTF8`、cmd 前导 `chcp 65001`，
    减少中文输出乱码。
  - **CLIXML 噪声清理**：`powershell.exe` 的错误流被重定向到管道时会序列化成
    `#< CLIXML … <S S="Error">…</S>`（难读且耗 token）。`shell.CleanOutput` 把其中的错误文本
    抽出、反转义成普通 `ERROR: …` 行，bash 工具与 `!` 命令的输出都经过它。
  - **退出码透传**：PowerShell 不把原生程序（git/go/npm）的退出码当作自身退出码，命令失败也返回 0。
    追加后置语句 `if ($null -ne $LASTEXITCODE) { exit $LASTEXITCODE }` 修正，AI 不再误判成功。
  - **插件 `shell_exec` 同样走平台 shell**：`HostFuncs.ShellExec` 在 `main.go` 里接线为
    `shell.Command`，插件在 Windows 上不必再依赖 bash。
  - **Windows 门禁超时整树终止**：`configureGateCmd`（windows）改用 `taskkill /T /F`，避免 PowerShell/cmd
    派生的子进程拖住输出管道导致超时失效。
  - **系统提示与工具描述随平台自适应**：稳定层新增「命令行环境」一节，`bash` 工具 Description 指向它，
    提示模型按当前执行器（PowerShell / cmd / POSIX）写命令，Windows 上不要写 bash 专有语法。
  - **`/shell` 命令（手动切换执行器）**：平台自动顺序不总合适（老脚本只认 cmd、装了 Git-Bash 想走
    POSIX、公司策略删了 PowerShell…），此前只能设环境变量 `MIZAR_SHELL`。现在：
    - `/shell` 查看当前执行器（含来源：自动探测 / `MIZAR_SHELL` / `/shell` 手动）与本机可用清单
    - `/shell <名字|路径>` 切换，如 `/shell cmd`、`/shell pwsh`、`/shell C:\Program Files\Git\bin\bash.exe`
    - `/shell auto` 恢复平台自动探测
    - 切换后**立即用探针命令验证**（`echo mizar-shell-ok` / `Write-Output mizar-shell-ok`），
      shell 起不来回显 ⚠ 而不是让 AI 后面才发现命令全挂；切换成功持久化到 `config.json` 的
      `shell` 字段（重启后仍生效），并刷新系统提示让模型改用对应语法。
    - 选择优先级：`/shell` 手动 > `MIZAR_SHELL` 环境变量 > 平台自动探测。

- **诊断日志（排查「任务莫名中止/卡死/退出」）**：新增 `internal/diag` 包，把关键事件落盘到 `~/.mizar/logs/mizar-YYYYMMDD.log`（单文件超 8MB 自动停写）。默认开启（TUI 下 stderr 就是终端，诊断信息不能写那儿）；`MIZAR_DIAG=0` 或 `config.json` 的 `"diag_log": false` 可关闭。日志标签与埋点：
  - `[tui ]` 启动参数/日志路径、TUI 进入与退出（含 `app.Run()` 的 error）、**ESC 取消的按键到达**
  - `[agent]` 每次 `Run` 的开始与结束（ok / aborted / err）、循环内两处 abort 检查点命中
  - `[llm ]` 请求失败（含 `aborted=` 标志）、流结束状态（`chunks` / `finish_reason` / content 长度）
  - `[panic]` agent 任务 goroutine 的 panic 全栈（此前 TUI 下 panic 会被 tview 恢复屏幕后重新抛出，终端上完全看不出发生了什么）
  排查「任务突然停住」的三步：看 RUN 开始后有无 `run end`（无则进程/gstack 卡住或崩溃）；看 `[tui ] ESC 收到`（用户/终端误发取消）；看 `[llm ] 流结束` 的 `finish_reason`（提前断开=上游/网络问题）。

- **非 `stop` 结束的 LLM 回复不再让循环空转**：`finish_reason` 为 `length`/`content_filter`/缺失时，不再直接返回裸文本，而是与正常路径一样包装为控制协议 JSON（或原样透传已提取的工具调用）。此前这种回复会被 agent 循环的 `parseCallJSON` 判为「无法识别的控制指令」→ 注入纠正提示、白耗一轮（弱模型/输出被截断时常见，表现为任务莫名停顿）。这条不变式（`wrapReply=true` 且内容非空 → 输出必须可被 `parseCallJSON` 消化）现收敛到单一共享函数 `wrapReplyJSON`，四条路径（流式 / `ChatWithToolsCtx` / `ChatWithTools` / `ChatStream`）共用，避免再次漂移；`finish_reason` 退化为纯诊断信息写入 `[llm ]` 日志。`wrapReply=false`（插件直连 `AIChat`/`AIChatStream`）与裸 `Chat`（AuxLLM 的 GoalLoop judge / BackgroundReview 需直接 `json.Unmarshal`，插件 `llm_chat`）一律不包装，保持原样返回。另补上两个漏写 `finish_reason` 的流式测试夹具字段（真实 SSE 必带，此前它们实际跑在「无 finish_reason」的异常分支上）。

### 🐛 修复

- **`/handoff` 交接文档信息太少（连当前任务都没写）**：`writeHandoff` 原先只写 git 分支/状态/提交记录 + 用户备注，**完全不包含会话内容**——新会话读完只知道「代码处于什么状态」，不知道「刚才在干什么、试过什么、下一步做什么」——而这恰恰是交接文档的核心。现新增会话上下文层（放在文档最前）：
  - **当前任务**（用户反馈缺失的那项）：`Agent` 新增 `currentTask` + `SetCurrentTask`/`CurrentTask`，`Run` 开始时记录——此前 `a.Initial` 只在 Run **结束后**才追加，运行中执行 `/handoff` 无从得知当前在做什么
  - **最近对话与工具轨迹**：最近 40 条消息，含工具调用（`🔧 工具 \`参数\``）与结果（`↳ 摘要`），新会话能看到「试过什么、结果如何」
  - **待办清单**（pi 式 todo）与**会话目标**（存在时）
  - 长工具输出折叠为单行并按 600 字符截断，避免单条消息撑爆文档

- **模型在长会话后退化为纯文本（发「继续」一条就结束）**：这是根因最深的一处。mizar 把工具交换历史一律压成 **普通文本** 发给 LLM：
  ```text
  assistant content={"action":"tool",...}     ← 文本，不是原生 tool_calls
  user      content=工具结果: {...}              ← 文本，不是 role:"tool"
  ```
  模型看到的历史是「有人一直在念 JSON」，它会**模仿这种模式**——用文字描述而不真的发 tool_call（实测：长会话后 `finish="stop"`、`toolCalls=0`、内容里写 `<tool name=...>` 或「我用 bash 直接写入」）。
  现对齐 pi agent（其 `convertToLlm` 原样透传 `toolResult`，provider 层再转成 `role:"tool"` + `tool_call_id`）：新增 `llm.encodeMessages`，**全程用 OpenAI 原生字段**：
  - assistant + `KindToolCall` → `content`(仅前导说明文字) + `tool_calls[]`(id/type/function)
  - `KindToolResult` → `role:"tool"` + `tool_call_id` + 结果正文（剥掉 `工具结果: {...}` 包装）
  - **孤儿结果保护**：历史被 `-history N` 截断时开头可能落在一条工具结果上，而 OpenAI 严格要求 `role:"tool"` 必须回应前面的 `tool_calls`（否则 400）。这类孤儿（含旧会话缺 `ToolCallID` 的）**降级为普通 user 文本**——保留信息又不违反协议。实测截断后的真实会话，修复前会发出 11 条 `role=tool`（全部孤儿，必然 400），修复后为 0。
  - 旧会话兼容：缺 `ToolCalls` 字段时从 `ToolName`/`ToolArgs` 或 `Content` 里的 JSON 回退，并分配稳定的合成 ID。

- **`-session` 恢复会话时历史不显示（要发一条消息才出现）**：`newTuiModel` 已把 `a.Initial` 的历史填进 `m.lines`（恢复逻辑本身正确），但 `Run()` 的初始渲染只 `SetText(banner())`，把 `m.lines` 抹掉了。于是用户必须发一条消息、触发 `renderAllDirect` 后才看到历史。现 `Run()` 改为调用 `renderAllDirect()`（它不访问 `m.app`，在事件循环启动前调用是安全的）。

- **模型输出「未闭合 XML 工具调用」时任务提前结束**（实测于 Windows 会话 idx134/136）：模型的真实输出是 `<tool name="bash">{"command":"…"}` —— **只写开标签、没有 `</tool>`**，JSON 参数本身完整，尾部甚至串出 `</system>`。旧模式1 正则 `<tool\s+name="([^"]+)">([^<]+)</tool>` 有两个硬条件不满足：① 必须出现 `</tool>`；② args 内**不能含 `<`**（`[^<]+`）。而真实 args 是 bash 命令，必含 `<<'EOF'` / `<#` 等。结果解析 0 个 → XML 被当纯文本 → 循环视为「任务完成」→ 一条回复就结束。
  现改为**逐候选提取 + JSON 完备性校验**：从头找 `<tool name="x">`，用 `json.Decoder` 吃下第一个完整 JSON 对象（`InputOffset` 即边界），成功即成调用——无需 `</tool>`，也不受 args 内 `<` 影响。同时保留 arg_key/arg_value 与 reply 分支。

- **模型输出 XML 工具调用时任务提前结束（一条回复就停）**：`IsToolCallText` / `ExtractActionJSON` 只认 JSON，完全不知道 XML 的存在，于是 LLM 层的 `wrapReplyJSON` 把 `<tool name="read">…</tool>` **包成了 `reply`** → 循环当成「任务完成」→ 立即返回，用户看到 XML 标签原文、工具根本没执行。实测于 Windows 会话（模型原生 tool_calls 与 XML 文本协议混用时会触发）。
  - `IsToolCallText` 增加 XML 形态识别，**复用 `extractActionXML` 而非另写正则**（两套判定必然漂移，正是本 bug 的根因）
  - `ExtractActionJSON` 增加 XML 分支，把 `<tool>` / `<reply>` **归一化为等价协议 JSON**，使 `wrapReplyJSON` 与循环共用同一套解析
  - 顺带修：`<reply>答案</reply>` 此前会被包成 `{text:"<reply>答案</reply>"}`，标签原样显示给用户

- **模型一轮发的多个工具调用被静默丢弃**：`toolCallsToText` 只取 `tcs[0]`（`callRequest` 是单数结构），其余工具调用直接丢弃且无任何痕迹——**模型的写操作会凭空消失**。OpenAI 原生 `tool_calls` 本就是数组，模型一轮并行发多个调用是合法行为。现已端到端支持按出现顺序依次执行：
  - **解析层**：新增 `ExtractAllActionJSON`（提取文本里全部控制 JSON，保序）与 `parseCallJSONs`（批量解析）；`ExtractActionJSON`/`parseCallJSON` 保留为「取首个」的兼容入口。
  - **LLM 层**：`toolCallsToText` 输出 `calls` 数组携带全部调用（按顺序），并**冗余保留** `tool`/`args` 单数字段携带首个——只认旧字段的读取方（如 subagent）不受影响。
  - **循环层**：`Run` 把工具执行段抽为 `runOneToolCall`，按序执行 `calls`；`respond` 与终止型工具出现时立即收尾并**跳过后继调用**，参数校验失败/guard 提醒则中断本批进入下一轮。单数字段（旧协议 / XML / bare）仍走兼容路径。

- **`ChatWithToolsCtx` 漏用 `wrapReplyJSON`**：上一轮收敛时漏了这一处，它仍手写包装（且注释引用已改名的 `parseCallJSON`）。现统一走 `wrapReplyJSON`。

- **模型“只宣布不执行”导致任务停滞**：实测连续三轮（会话记录 idx 116/118/122）模型只输出“我重写为纯注册表清理方式”这类预告就结束本轮——`action=reply` 在循环里就是“任务完成”，于是用户只能反复发“继续”，长任务实际停滞。根因是系统提示把“汇报进展”和“宣布任务完成”归到了同一个 `respond` 出口。现提示词明确区分：① 要动手就先把工具调用发出去；② `respond` 只用于回答提问或真正完成时交付；③ 明确反例。

- **`reason`（边做边说）从未被提示词告知**：mizar 的协议其实早就支持“文本 + 工具调用同一轮”——`toolCallsToText` 把模型同一轮的 `content` 写入协议 JSON 的 `reason` 字段，TUI 也会展示（`ToolIntro()` / `ctx.Reason`），但系统提示从未提及，模型无从知晓。现补上说明，并明确“只有说明文字、没有工具调用的那一轮会被当成任务结束”。

- **`reason` 无长度上限**：`reason` 接收模型整轮文本且不限长，既浪费 token，又让弱模型更容易在这个转义字符串里写畸形 JSON。现按 rune 截断到 500 字符（不切汉字）。

- **Windows 上「没按键却突然任务已取消」+ 输入框乱码**：根因是 `EnableMouse(true)` 在 Windows 上要求 conhost 向宿主终端请求鼠标上报，而 ConPTY 的 win32-input-mode 存在双重编码缺陷（microsoft/terminal#15083、#16343），鼠标移动/滚轮被还原成字符流灌进控制台输入缓冲；tcell 的 ConsoleScreen（`ReadConsoleInputW`，无 VT 序列解析）把它们当普通按键交给 tview → 输入框出现 `[<35;66;61M...` 乱码，且序列以 ESC 开头，被误判为用户按下 ESC → 无辜触发「任务已取消（当前步骤结束后停止）」。现 Windows 下默认不启用鼠标上报，整条链路断开；复制粘贴改用终端原生能力（拖选 + `Ctrl+Shift+C/V`、右键菜单），键盘侧 `Alt+L` / `Alt+C` 拷贝模式不受影响，聊天区滚动仍可用 `PgUp`/`PgDn`。需要鼠标的用户可设 `MIZAR_MOUSE=1` 强制开启。
- **Windows 粘贴多行文本被逐行提交**：tcell 在 Windows 上 `EnablePaste` 是空实现（无 bracketed paste），粘贴多行时换行符变成裸 Enter，导致半截内容被发送。现增加粘贴换行防护：毫秒级连发的 Enter 判定为粘贴换行（插入换行而非提交），人手打字间隔（≥8ms）仍正常提交；`MIZAR_PASTE_GUARD=0` 可关闭。
- **粘贴带 `@` 的文本被误解析成文件引用**：`resolveAtRef` 原先取行内最后一个 `@` 并把其后整段文字当路径，粘贴密码（`p@ssw0rd`）、邮箱（`user@example.com`）会被改写成「读取文件 xxx」。现对齐 pi 的边界规则：① `@` 必须处于 token 边界（行首或前一字符是空白/标点），词内 `@` 一律不解析；② 裸路径需真实存在或带路径形态（含 `/`、`./` `../` `~/` 开头）才解析；③ 显式前缀 `@cmd:` `@tool:` `@file:` `@read:` `@dir:` 表达明确意图，照旧解析；④ 带空格路径用 `@"my file.txt"` 引号形式；⑤ 引用后的自然语言不再被吞掉。补全侧同步只在边界处触发，粘贴密码不再弹候选。

---

## [v0.4.1] — 2026-09-04

### ✨ 新增

- **TUI 拷贝模式（任意区域复制）**：`Alt+C` 进入/退出，↑↓/PgUp/PgDn 移动光标，`v`/空格 标记选区起点，`y` 复制到剪贴板（内部缓冲 + OSC52 + xsel/xclip），`q`/Esc 退出。进入后暂停流式重绘避免闪烁。
- **一键复制最近一条 AI 回复**：`Alt+L`。
- **剪贴板输入框桥接**：`Ctrl-Q` 复制 / `Ctrl-V` 粘贴 / `Shift+Insert` 粘贴，右键输入框＝粘贴（跨 SSH 终端，对齐 pi）。
- **弱模型畸形工具调用重建**：识别“只剩 bash 参数对象 `{"command":...}`”的裸调用（无 action/tool/args 包裹）并重建为 `{"action":"tool","tool":"bash","args":"{...}"}` 真正执行，容忍 command 内字面换行，timeout 解析为 int。

### 🐛 修复

- 移除了聊天区边框竖线（`SetBorder(false)`），多行复制不再被竖线污染，风格对齐 pi。
- **TUI 排队消息无法快速介入**：任务运行中输入的消息立即 `Steer()` 进当前循环（下一次 LLM 调用前注入为 user 纠正，打断工具链），而非等整串工具调用跑完才发送；新增 `PendingSteer()` 兜底避免收尾瞬间的纠正消息丢失。
- **`tool "" not found`**：标准形态缺 tool 字段但 args 含 command 时齐底推断为 bash 执行。

---

## [v0.4.0] — 2026-08-28

### ✨ 新增

- **计划模式（Plan Mode）**：`/plan` 进入规划模式，模型先探索设计方案并通过 `exit_plan_mode` 工具提交计划，TUI 模式下弹出用户审批界面；`/plan off` 退出。系统提示词中注入规划引导语（可自定义）。
- **会话目标（Goal）**：`get_goal` / `create_goal` / `update_goal` 三个工具，支持生命周期 `pending → in_progress → completed/blocked/paused`；create/edit/pause/resume 需人类直接消息权限；complete/blocked 可由模型自动报告（blocked 需满足连续 3 轮阈值）。
- **定时提醒（Schedule）**：`schedule_create` / `schedule_list` / `schedule_delete` 工具，支持三种模式：`after <n>秒`（延迟）、`at <RFC3339>`（绝对时间）、`every <n>秒`（固定间隔，最小 5 分钟）。后台 ticker 每 10 秒检查到期项，到期后终端输出 + 日志通知。
- **会话标题（Session Titles）**：会话列表 `/sessions` 展示自动推导标题（首条用户消息截断 60 字符），持久化到 `~/.mizar/sessions/<scope>/titles.json`，支持用户重命名钉住。
- **循环卫生守卫（Loop Guard）**：复刻 deepseek-harness 的 repeat-tool-reminder，JSON deep key-sort 参数规范化后比较，同一工具+参数连续重复时在阈值 [3, 5, 8] 处渐进注入提醒（gentle → detailed，含工具名/次数/参数预览），超 8 次终止任务。比原 WeakModelTuner 直接 kill 更宽容。
- **todo_write 工具**：结构化任务清单，支持 `pending/in_progress/completed` 状态，whole-list replacement 语义，单次调用替换整个列表。
- **后台任务（Jobs）**：`job_start` / `job_list` / `job_output` / `job_kill` 工具 + `bash run_in_background`，进程退出后自动注入完成通知到对话上下文。
- **ask_user_question 工具（文本编号选项）**：问题渲染为带编号的文本选项（`1) xxx`），用户直接回复编号即完成选择。TUI、经典 readline、`-task` 单次任务三种模式均可用（多选 `1,3`；直接回车 = 第 1 项）；无交互界面（Server/管道）时降级为「把选项写进正文，用户下一条消息回编号」，而非只说“请自行决策”。同时修复 `SetAskUser` / `SetPlanAskUser` 零调用导致 TUI 提问也走降级、`exit_plan_mode` 静默 approve 的问题。
- **借鉴 pi agent v1.1.0（5 项）**：
  - **压缩摘要保真**：工具调用序列化为单行（`edit(path="/x", edits=[2 item(s)])`）、工具结果截断、累计 `<read-files>`/`<modified-files>` 清单；`SummaryPrompt` 补 `## Constraints & Preferences` 节。入口统一为 `agent.BuildSummaryInput`。
  - **压缩切点修复**：去掉压缩后插入的空 `system` 占位（白占 prompt 且干扰缓存前缀）；切点落在单个 user span 内部时额外生成「span 前缀摘要」与历史摘要合并（对齐 pi split user-message span）。
  - **显著 cache miss 提示**：命中率从高位下跌 ≥30 个百分点且落到 50% 以下时在聊天区提示一行，说明「上下文前缀已失效，本轮更慢更贵」；prompt < 5000 tokens 不判定（噪音），恢复后可再次提示。
  - **bash 增量输出流式**：命令运行中在聊天区尾部实时显示最近 12 行（80ms 节流，缓冲上限 64KB）；超时/结束时 Flush 保证尾部输出不丢；无回调（Server/CI）时退化为原行为。
  - **通用工具 terminate**：`plugins.Tool.Terminate` 声明终止语义，执行成功后以返回值收尾、省一次 follow-up LLM 调用；失败时忽略声明让模型纠正。
- **skill 按需加载工具**：通过 `skill <name>` 一次性返回 SKILL.md 全文，替代原有的索引注入 + read 文件方式。
- **插件直连 LLM**：`ai_chat` / `ai_chat_stream` 宿主函数，插件可直接调用 LLM 而无需经过 Agent 循环（v0.3.0 引入）。
- **流式输出**：LLM SSE → agent 流式回调 → TUI/Server 增量渲染，支持实时打字机效果。
- **100 场景验证框架**：开发 70 场景 + 运维 30 场景，支持 task / interactive / rpc 三种模式，全量日志 + Pi 对比测试。
- **Path-Scoped 会话记忆**：按工作目录自动恢复/创建会话（类似 Pi 的 workspace-scoped memory）。
- **中文分词宿主函数**：`seg_cut` / `seg_pos`（结巴分词 Go 移植）。
- **文件模糊搜索**：`files_fuzzy` 宿主函数，基于路径子串匹配。
- **弱模型宽容调优**：死循环检测 + 解析失败降级 + LLM 故障重试三合一策略。

### 🐛 修复

- TUI 小键盘数字键映射错误（多个提交修复，含 `numpad` 专用处理）。
- TUI 输入框高度异常（bracketed paste 支持后修复）。
- /help 输出颜色统一为绿色。
- bash 异步命令完成后结果未正确合并（修复合并逻辑）。
- edit 工具多编辑偏移错配（倒序应用 edits）。
- bash 进程树击杀平台兼容（unix Setpgid / windows taskkill /T）。

### 📝 文档

- `docs/architecture.md` 补充深度复刻对比章节（Section 15，含 dsh vs mizar vs Pi 对比表）。
- README.md 同步更新新增功能描述及 Pi 对比表。
- 添加项目介绍语音版（`docs/mizar-intro.ogg`，TTS 合成）。
- README 双语化（英文简介适配 GitHub 开源展示）。
- 添加 Apache License 2.0。

### 🔧 重构

- 插件架构：JS 插件注册 Provider 接口，支持 LSP/Diagnostic/Completion 扩展。
- `/sessions` 命令支持 UUID 会话 ID 和标题展示。
- `build.sh` → `Makefile`（支持 `make build` / `make release` / `make upx`）。

---

## [v0.3.0] — 2026-08-12

### ✨ 新增

- 插件直连 LLM：`ai_chat` / `ai_chat_stream` 宿主函数，插件可绕过 Agent 循环直接调用 LLM。
- 网络层：TCP server/client、FTP client、WebSocket client。
- Panic 隔离 + 执行超时（提升稳定性）。

### 🐛 修复

- 插件工具可用性全链路修复。
- bash 异步命令结果合并。

---

## [v0.2.x] — 2026-08-12 ~ 08-13

### ✨ 新增

- 初始化向导 + 斜杠命令注册表 + 配置持久化。
- 技能使用统计 + 周报 + 禁用（不破坏 System prompt 缓存）。
- 技能索引注入（缓存友好，对齐 Pi pi-cache-guardian）。
- WebSocket 事件能力（rpc_* + ws_emit）。
- .js 插件免编译直跑 goja + readline 交互升级（Tab 补全/退格/历史）。
- @ 路径自动补全。
- Sequential / CircularBuffer / StableJSON / RaceAbort 工具库。

### 🐛 修复

- P0: edit 多编辑倒序应用（防 offset 错配）+ bash 进程树击杀（Setpgid 防孤儿化）。
- P1: read 双限截断（2000 行/50KB/续读提示/10MB 预检防 OOM）+ bash 输出截断（50KB 落盘 temp）。
- 全代码内存风险扫描（FSRead 宿主函数 10MB 预检 + HTTP 响应体 LimitReader + toolRead 10MB 预检）。
- fs_read_range 宿主函数（插件大文件有界 seek 读，单次 4MB，循环分片）。
- bash 进程树击杀平台抽象（exec_unix / exec_windows）。
- TTS 语音改为中文 voice（zh-CN-XiaoxiaoNeural）。
- TUI 小键盘数字键支持。
- /help 输出颜色统一。
- 输入框高度修复。
- bracketed paste 支持多行粘贴。

---

## [v0.1.x] — 2026-08-12

自举闭环骨架：goja 引擎 + esbuild 编译 + 插件加载器 + Agent 循环（文本 JSON 工具调用协议），全部测试通过 + 真实 LLM 端到端验证（17×23=391 场景）。

---

*注：版本号遵循 [Semantic Versioning](https://semver.org/lang/zh-CN/)。*
