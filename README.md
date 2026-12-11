# Mizar (开阳)

> 北斗第六星 · 双星系统 —— 主星与辅星，互为陪伴，缺一不可

**当前版本：`v0.8.24`**

[![Version](https://img.shields.io/badge/version-v0.8.24-blue.svg)](#版本号从哪来)
[![License](https://img.shields.io/badge/License-AGPL%20v3-blue.svg)](LICENSE)

**开阳 (Mizar)** 是一个极简、零依赖、单文件、可自举的 AI Agent 框架。

- **核心**：单个静态 Go 二进制（内嵌 Zig 工具链，未压缩约 120~170MB，GitHub Release 提供 xz 预编译包；无运行时依赖，无需 npm / Python / Docker）
- **插件**：TypeScript / JavaScript 文件 —— 内嵌 esbuild 编译 TS，JS 免编译直跑 goja，支持热重载
- **技能**：纯文本 SKILL.md 文件（兼容 Anthropic/Hermes 第三方技能生态）
- **工具**：MCP 协议 —— 接入任意语言实现的 MCP 服务器
- **可自举**：Agent 自行编写插件并扩展自身能力

**适用场景**：内网 / 离线 / 私有化部署 —— 拷一个文件到目标机器即可运行，零依赖、零 npm、零外网。

```
安装  = 下载一个文件
插件  = 一个 .ts/.js 文件
技能  = 一个 .md 文件
工具  = 一个 MCP 服务器
```

---

## 为什么是"开阳"

北斗七星：天枢、天璇、天玑、天权、**开阳**、玉衡、瑶光。

开阳是北斗第六星，肉眼可见的分光双星，伴星名为"辅"（Alcor），古人以能否辨出辅星测试视力。这个双星结构恰是本项目的灵魂：

| 星 | 角色 | 项目对应 |
|---|---|---|
| 开阳（主星） | Agent 本体 | Go 核心二进制 |
| 辅（伴星） | 扩展能力 | TS 插件 / SKILL.md 技能 / MCP 工具 |

主星负责运转，辅星负责扩展；主星定义了辅星的接口，辅星让主星不断变强——这正是"自举"的星象学表达。

> 🎧 项目介绍语音版：[docs/mizar-intro.ogg](docs/mizar-intro.ogg)（TTS 合成，约 20 秒）

姊妹项目 [璇玑 (Xuanji)](https://github.com/icefairy/xuanji) 取北斗一二星（枢纽之意），负责 AI 网关汇聚与路由；Mizar 取北斗第六星（辅星相伴之意），负责 Agent 本体与自举扩展。一枢纽，一自举，同源同构。

---

## v0.8.24 亮点：MCP 接入从「写插件」变成「改一行配置」

此前接入一个 MCP server（比如 ONES）只有两条路：手工把 access_token 抄进
`mcp.json` 的 `headers`（24h 一过期就全员失效），或者给每个 server 单独写一份插件。
现在两条都不需要了：

- **OAuth 自动授权**：`mcp.json` 里加 `"auth": "oauth"`，Mizar 自己走完标准流程——
  401 线索 → RFC 9728 资源元数据（**按规范有序 fallback**：先
  `{origin}/.well-known/oauth-protected-resource{path}`，再裸路径）→ RFC 8414 授权服务器
  元数据 → 动态注册 (DCR) → PKCE S256 → 换 token → 落盘 `~/.mizar/mcp_oauth/<server>.json`(0600)。
  到期前 60s 主动 refresh，服务端 401 时刷新一次并重试；刷新失败会明说「执行 `/mcp auth`」，
  不再让用户对着一句 `mcp rpc error` 瞎猜。
- **授权只由 `/mcp auth` 触发，绝不放进 `mcp_call`**：否则一次工具调用要挂着等用户去
  浏览器点几分钟。默认模式起本地回调服务（优先 `localhost:14550`，占用则随机端口）、
  自动开浏览器，收到 code 就换 token 并顺手 `initialize + tools/list` 自检报工具数。
- **两种兜底**：`--manual` 只给授权地址 + 落盘 PKCE 不启回调；`--code '<回调URL或code>'`
  拿它换 token。起因是 ONES 授权页是纯前端 SPA（`/mcp/oauth/authorize` 只做 302 透传，
  真正签发在 `/project/api/.../mcp_authorize`），CLI 自动模式在它上面只会收到
  `?error=unsupported_response_type`，等回调永远等不到。
- **agent 侧原生工具 `mcp_call` / `mcp_tools`**：配置好的 server 直接以内置工具形式交给
  agent——`mcp_tools {"server":"ones"}` 列工具、`mcp_call {"server":"ones","tool":"who_am_i"}`
  调用。**接入一个 server = 改一次 `mcp.json`，不再写 per-server 插件**；纯转发插件还会
  导致 refresh_token 双份刷新互相顶掉。`ones_mcp.ts` 已按此退役。
- **非交互入口**：`mizar -mcp "list|add|auth|verify|unauth|remove|reload"`，与 REPL 的
  `/mcp` 共用同一实现，脚本和 agent 都能自己完成接入。
- **内置技能 `mcp-connect`**：内嵌进二进制，随启动释放到 `~/.mizar/skills/`（用户改过的保留），
  内容涵盖判型 → 写配置 → 授权 → 自检 → 三种失败的救法，换机器开箱可用。

**实测**：ONES（68 个工具）从「插件硬编码 token」迁到原生通路，`mcp_call` 直调
`who_am_i` 正常返回；该服务端 401 不带 `resource_metadata` 且裸路径 404，
靠规范的有序 fallback 兜住。

- **压缩超限自愈（v0.8.21）**：自动压缩不再裸发全量。`SummarizeSafe` 先试全量，撞 400 时从上游错误体里
  **解析真实上下文上限**（`> N maximum` / `maximum context length is N`），按 `上限×80%` 一次截断重试，
  彻底与本地虚高的 `context_window` 配置解耦——本地标 1M、网关实际 100k 也能压成功。
- **历史 tool_call 自愈（v0.8.19）**：历史里被截断的非法 `arguments` 在**编码层**自愈
  （不声明为 `tool_calls`，其工具结果降级为普通文本），续接不再被上游 `must be valid JSON` 拒成 400；
  裸字符串参数放行，避免误杀插件工具。三类历史防御（孤儿配对 / 空工具名 / 非法 args）互不覆盖。
- **WebUI 流式节流（v0.8.20）**：长回复流式时每个 token 都把整段文本重跑 `md()` + `innerHTML=` 重建 DOM，
  成本 O(n²)。改 50ms 尾沿节流后 innerHTML 赋值 **401 次 → 6 次（-98.5%）**，64K 字解析 823ms → 92ms，
  标签页 CPU 从 50%+ 回落；后端/协议零改动。
- **会话历史分页（v0.8.18）**：`/web/api/conversation` 加 `limit`/`offset`/`before`（绝对索引锚点，
  运行中新增消息不影响翻页），刷新只拉最近 50 条，滚到顶自动续载，1304 条的会话首屏不再卡死。
- **文件工具无边界（v0.8.17）**：WebUI 取消 workdir 强制隔离，`read/write/edit/ls/grep/find` 绝对路径
  可访问磁盘任意文件；提示层同时明确「工作目录只是相对路径基准，**不是访问边界**」，消除模型自我设限。
- **缓存命中优化（v0.8.16）**：旁路请求降本 + 请求来源用量日志 + 一轮结束判定，长会话不再反复打穿前缀缓存。
- **授权不再卡死（v0.8.15）**：MCP HTTP 401/403 返回结构化 `AuthError` 并带出授权地址，配 `open_url`
  一步交给你本人登录——**不替用户自动登录，也不反复重试**。

---

## v0.8.8 亮点：能力对标路线图闭环（C-7 ~ C-9 / P-5 ~ P-7）

一口气补齐与 CodeBuddy / Pi 的剩余差距，路线图清空：

- **结构化长期记忆（C-7）**：`~/.mizar/memory/MEMORY.md` 四分类事实清单，**每会话自动注入**系统提示；`memory` 工具 / `/memory` 命令写入当轮即生效。
- **git worktree 隔离（C-8）**：`worktree_create/leave/list` 三工具 + `delegate_task.working_dir` **真正锚定**子代理的 bash/read/write/grep/find/ls（此前只写提示锚点、隔离形同虚设）。
- **延迟工具加载（C-9）**：`tool_inject_mode=index` 时工具 schema 按需加载，`tool_search` 一句话捞出来，长尾工具不再占满上下文。
- **项目信任（P-5）**：首次进入含项目级 `AGENTS.md` / `.cursorrules` / `USER.md` / `.mizar/prompts` 的目录询问一次，未信任直接跳过，防克隆仓库提示注入；`/trust` 管理。
- **会话导出 HTML（P-6）**：`mizar -export` / `/export` 生成单文件自包含 HTML（无 CDN、代码高亮、工具折叠、XSS 转义），内网离线可看。
- **图片读取（P-7）**：`image_read` 开启后 `read` 遇图片文件转成视觉附件随下一条消息发送（多模态网关）。

配套：权限门禁四模式、子代理进度推送/落盘回放、`/fork` 分支、用户级 hooks、per-subagent token 计量等既定能力见下文详述。

---

## v0.7.7 亮点：任务可控可感知 + 跨平台环境自适应

### 一、`/stop` 一键停止任务（TUI + WebUI）

`/stop`（别名 `/abort`、`/停止`、`/取消`）立即停止当前运行：

- **TUI**：与 ESC 取消同一条路径，但**无需两段式确认**；同时清空「待注入的纠正」与
  「排队消息」——既然要停，这些不该在本轮结束后又被自动补发；未运行时明确提示。
- **WebUI**：输入框直接输 `/stop`，或点右上角「中止」按钮。停止后保留已输出的部分内容，
  末尾标注「⏹ 任务已停止」，不再显示为红色错误（`/web/api/run` 返回 `200 {aborted:true}`）。
- 新增 `Agent.ClearSteer()`：`/web/api/abort`、JSON-RPC `agent.abort` 都会调用，修复
  「停止后残留纠正被下一次 Run 消费，新任务偷偷换了方向」。

### 二、WebUI 等待期间发的消息看得见

后台其实一直在处理（打断模式=注入当前循环，排队模式=本轮结束发送），但界面上毫无痕迹。
现在对话区下方出现**待处理消息栏**：

```
待处理消息 · 1 条已注入当前任务 · 2 条等待本轮结束后发送
  已注入  换个方向，用 grep 工具    ✕
  排队    再看看那个配置文件        ✕
```

- 「已注入」= 已作为纠正注入当前循环（本轮结束后不再补发，避免重复）；
  「排队」= 本轮结束后自动发送为新任务。每条可点 ✕ 单独取消。
- steer 消息也**同步落盘**到会话历史，刷新页面不会丢。

### 三、`ask_user_question` 在 WebUI 里弹窗选（无超时）

以前 Server/WebUI 模式这两个工具只能降级成「无交互界面，请自行决策」。现在：

- 模型提问 → WebUI **弹窗**：单选圆点 / 多选复选框 / 无选项时自由输入；
- **不设超时**：你可以离开很久再回来选，题目不会过期（唯一退出是作答或停止任务）；
- 刷新页面 / WebSocket 断线重连后，未答弹窗**自动恢复**（`GET /web/api/ask`）；
- `exit_plan_mode` 的计划审批同样走弹窗；
- 顺带修掉 `agent/plan.go` 里 `jsonUnmarshal` 的占位实现（此前永远报「解析审批答案失败」，
  用户批了也走不下去）。

### 四、跨平台环境自适应（Android / Termux / root / 精简容器）

`su -c`、Magisk、受限容器常把 `PATH` 重置成极简集甚至空，`/system/bin/sh` 明明存在却探测不到
（表现为「命令全挂」）。新增 `internal/caps` 能力探测：

- shell 候选按**绝对路径兜底**（`/system/bin/sh`、`/system/xbin`、`/vendor/bin`、Magisk、
  KernelSU、APatch、Termux），有 busybox 时按 `busybox sh -c` 调用；
- 探测实际可用的用户态工具（awk/sed/grep/tar…）与**真实可写**的临时目录；
- 结论写进系统提示的「命令行环境」：Android 上是 mksh+toybox、禁 bash 专有语法、缺 awk 等；
- `/shell` 显示能力矩阵；大输出截断落盘改用可写目录，不再死磕 `/tmp`。

### 五、WebUI 内容区不再有横向滚动条

Markdown 渲染（长代码行 / 宽表格 / 超长单词）以前会撑出横向滚动条。现在内容区
`overflow-x: hidden` + 表格 `table-layout: fixed` + 代码块 `white-space: pre-wrap`，
超宽一律折行，**只保留纵向滚动**。

---

## v0.7.6 亮点：多供应商收藏夹 + WebUI 对齐 TUI + 多会话串台修复

### 一、多供应商收藏夹（TUI + WebUI）

家里直连、外面走隧道代理、其它上游渠道，都能记住随时切换，两端共用一份配置：

```
/provider list                                列出已记住的供应商（* 标记当前）
/provider add home http://127.0.0.1:3002/v1 sk-xxx deepseek-flash
/provider add tunnel https://tunnel.example.com/v1 sk-yyy
/provider use tunnel                          一条命令切过去
/provider del home
```

WebUI 设置面板里也有同样的「供应商」下拉 + 收藏表单。旧的 `/provider <url> [key]` 仍可用
（切换同时自动收藏）。

### 二、配置自动升级（旧版无缝）

首次用新版读取旧配置（只有单个 `base_url`）时，会自动把当前供应商登记为收藏夹第一条并设为
active，原地写回，且备份原文件为 `config.json.bak`。旧版读取新文件也只是忽略新增字段，
随时可回退。

### 三、WebUI 对齐 TUI

- **标题显示版本号**，登录页与标题栏一致；
- **状态栏**：输入框上方一行显示 `tokens(in/out) | 上下文% | 缓存命中% | tok/s | 模型 | 思考`，
  运行中自动加快刷新；
- **发送开关**：发送按钮上方新增开关，默认「打断」（等待期间发送=注入当前循环纠偏），
  取消勾选变「排队」（本轮结束后自动发送）。

### 四、多会话串台修复

流式事件现在带 `conversation_id`，前端只渲染与当前打开会话匹配的事件；
忙碌状态与排队队列都按会话归属；服务端校验 steer 归属，跨会话的纠正不会串进别人的循环。

---

## v0.7.5 亮点：动手前先问清楚 + 拖选即复制 + 状态栏自适应

三件事分别对应「怎么想」「怎么用」「怎么看」。

### 一、`/grill` 拷问模式

`/plan` 解决「怎么做」，`/grill` 解决「到底要做什么」。进模式后模型先复述理解，再逐层追问：

- 每轮**最多 3 问**，每题给 2~4 个编号选项，走 `ask_user_question`（点编号即答）；
- 只问**能改变结论**的问题：目标/验收 > 非目标 > 约束 > 失败回滚 > 权限；措辞命名类禁止问；
- **拷问期间禁止改代码**（只允许只读探查），避免「问着问着顺手写了一半」；
- 收敛条件：能写出**可验证的完成定义** / 用户说够了 / 已问 3 轮；
- 收敛后输出「确认清单 + 风险与默认假设 + 下一步建议」，然后停下等指令。

与 `/plan` 可叠加，注入顺序固定为「拷问 → 计划」。另有 `/grill status`、`/grill off`。

顺带修掉一个隐性坑：**模式开关原先不让 system prompt 缓存失效** —— 退出模式后模型可能
仍按「先出方案」的老提示运行。现在 `PlanMode`/`GrillMode` 带版本号，`SystemPrompt()`
按版本命中缓存。退出参数统一由 `agent.IsModeExitArg` 收口（`exit/off/stop/quit/end/close/
退出/关闭/结束/取消`），不会「又进入了一次」。

### 二、鼠标直接拖选即复制

不再需要 Shift+拖拽，也不再依赖终端原生选择：

| 行为 | 说明 |
|---|---|
| 左键拖动 | 选中即高亮，**松开自动复制**到剪贴板 |
| 双击 | 选中整行 |
| Esc | 只清选区（不取消任务） |
| 拖出边界 | 自动滚动 |
| `Shift+拖拽` | 一律放行给终端原生选择（鼠标上报模式下唯一的逃生通道） |

实现要点：选区按**屏幕坐标**记录并按**屏幕单元格**取字（tview 的 uniseg 折行 + CJK 双宽
自己再算必然差一列，差一列就少选一个字）；高亮用 `AfterDrawFunc` 反色叠加
（流式输出每 60ms 全量重绘，塞进文本会被冲掉）；内容滚动时按 `GetScrollOffset` 差值补偿选区。
Windows 仍默认不开鼠标上报（ConPTY 会把鼠标事件误编码成字符），需 `MIZAR_MOUSE=1`。

### 三、状态栏跟着终端宽度走

不再写死两行：`measureRows` 借 tview 自己的排版结果量行数（避免自己实现 CJK 双宽/单词边界
折行对不上），`syncBarHeight` 只在行数变化时 `ResizeItem`；终端缩放由 `SetBeforeDrawFunc`
检测后重算；单条最多 3 行且不超过屏高 1/6。

第一行新增**常驻模式指示**（正常编码 green / 计划 aqua / 拷问 yellow / 叠加 fuchsia）——
模式会让模型行为整体改变，没有常驻指示时用户只能从模型话术猜自己卡在哪个模式里。
同时新增 **MCP 统计** `MCP 2/3`（已连/配置，连接是惰性建立的）与 `/mcp list`。

### 四、顺带修掉的真实缺陷

- **拖选抬起鼠标时死锁**：`MouseCapture` 本身跑在 tview 事件循环内，早期实现用
  `QueueUpdateDraw` 请求重画会「自己等自己」。现返回 consumed 交给 tview 自行重画。
- **外部剪贴板工具可能挂住事件循环**：`xsel`/`xclip`/`powershell.exe` 在无显示服务
  （SSH / headless / WSL 未配 X 转发）时可能既不报错也不返回，而复制是同步调用 → 界面冻死。
  现所有调用带 **2s 超时 + `cmd.WaitDelay`**（后者是关键：工具 fork 的子进程持有 stdin
  管道时，光 kill 主进程 `Wait` 仍会挂住）。超时只是这次不写系统剪贴板，内部缓冲与
  OSC52 通路照旧可用。

## v0.7.4 亮点：工具失败不再拖垮进程 + 读不了就自己造工具

起因很具体：一份 WPS 导出的中文简历 PDF 读不出来，结果**整个 mizar 进程直接退出**。
排查下来不是 PDF 一个点的问题，而是整条工具链缺少崩溃隔离 —— Go 里有两类错误
`recover()` 根本救不了：**goroutine 内 panic** 和**栈溢出**。

### 一、堵住所有崩溃面

| 位置 | 原风险 | 处理 |
|---|---|---|
| `plugins.CallCommand` / RPC 调用 | 命令/RPC 实现 panic | 新增 `recover` |
| `jobs.Registry.Start` | 后台任务 panic → 进程退出 | 新增 `recover` + 状态置 `errored` |
| `mcp.StdioTransport.readLoop` | 畸形 MCP 响应 panic | 新增 `recover` |
| `agent.Hooks.fire` | 插件 hook panic 中断整个循环 | 单 hook 隔离，转 error 继续 |
| `agent.Agent.Run` | 任意内部 panic | 唯一收口点兜底 + 落盘堆栈 |

PDF 解析器里还藏着 6 个真·杀手：

| 缺陷 | 后果 | 修复 |
|---|---|---|
| `readArray` 把 `io.EOF` 当普通元素 | **死循环 + 内存无限增长**（未闭合数组 `[1 2 3` 即可触发） | 显式处理 EOF |
| 对象递归无深度限制 | 深层嵌套 → 栈溢出（**fatal，recover 无效**） | `maxObjectDepth=64` |
| predictor 用 goroutine + `io.Pipe` | 生产者 panic 无法被 recover | **改同步实现** + 行宽/字节上限 |
| `/Kids` 自引用 | 页面树无限递归 | 深度 64 / 节点 20 万上限 |
| `Value.Reader()` 未知滤镜直接 panic | 一条坏流拖垮整份文档 | 返回错误 reader |
| `/W`、`/Size`、`/Length` 可伪造 | 巨量内存分配 | 宽度 0~8 校验 + 条目/字节上限 |

DOCX/XLSX 同时补了 `recover`、zip 炸弹 64MB 上限、超大表格输出截断。

**实测**：10 类恶意 PDF + 200 份随机变异样本，全部「要么返回文本、要么返回 error，
30s 内必须返回」；那份让测试进程卡死 8 秒以上的样本现在 249µs 返回。

### 二、重写 PDF 解析（双引擎）

中文 PDF 读不出来/乱码的根因有 5 条，逐条修：

1. `ToUnicode` 在 PDF 里是 **Stream**，原实现只认 `Dict` → 中文全乱码
2. `Identity-H`（双字节 CID）没有解码器 → 输出原始字节
3. CMap 只解析 `bfrange` 不解析 **`bfchar`** → WPS 导出的文件等于无映射
4. `/Contents` 是**流数组**时按单流读 → 报 `stream not present`
5. 不递归 **Form XObject** → 文字藏在表单里时整页为空

现在两条独立实现互为后备：

```
MIZAR_PDF_ZIG=/path/to/pdftext   （或放在 mizar 二进制同目录）
        ↓ 命中
  tools/pdftext-zig  纯 Zig 单文件，2100 行，256KB 静态二进制，0.04s/份
        ↓ 未配置 / 失败 / 空输出
  internal/pdftext   rsc.io/pdf 修复分支，无外部依赖，1.27s/份
```

Zig 版从零实现词法/语法分析、xref 表与 xref 流、ObjStm 压缩对象、页面树、
Flate+PNG/TIFF predictor、Form XObject、ToUnicode CMap、CID 字宽、水印 OCG 过滤。
`zig build-exe pdftext.zig -OReleaseSmall` 一行构建，可交叉编译到
`aarch64-linux`（244KB）/ `x86_64-windows`（PE32+）。

4 份中文简历实测：3.0k~4.9k 字符，**零乱码、零水印残留**；TeX 生成的英文 PDF
与 `pdftotext` 逐行一致。

### 三、能力不足时有明确阶梯

系统提示词新增「能力不足时：换语言 / 造工具」：

1. 先看错误本身，修参数重试一次
2. 换系统里已有的语言 —— `python3` / `node` / `awk` / `jq` / `pdftotext`（没装先尝试装）
3. 用内置 Zig 工具链自己造工具（`zig build-exe tool.zig -OReleaseSmall`）
4. 用 `skill_manage` 沉淀成技能，下次直接命中

硬性要求：**禁止因为某个工具报错就宣称「做不到」**，至少试过 2、3 条再说；
仍失败须说明「试了什么、卡在哪、还差什么」。

配套落了两个技能：`pdf-text-extract`（四级降级 + 常见坑对照表）、
`build-tool-with-zig`（造工具流程 + Zig 0.15+ API 陷阱表 + 防崩溃写法）。

## v0.7.3 亮点：ask 真正能用 + 状态栏两行化

这一版先让 `ask_user_question` 端到端可用，再给状态栏补上「我在哪个项目里」。

| 问题 | 根因 | 修复 |
|---|---|---|
| 一提问就整轮失败 | 工具 Description 没写 `Args` 段，schema 兜底成 `{args:string}`，模型只能猜参数形状 | 补全 Args 说明 + `parseQuestions` 宽容归一化（裸数组/包装/字符串化 JSON/缺 id 都能吃下），报错改为给出正确调用示例 |
| 提问后界面没反应，等一会自己走了 | 提问块拼在 `SetText()` **之后**，永远不被绘制；`askViaChat` 还有 5 分钟固定超时 | 移到 `SetText` 之前并抽成 `renderAskPrompt`；**去掉 5 分钟超时**，退出路径只剩「作答」或「ESC 取消」 |
| 回完编号按回车**彻底卡死**（键盘全哑） | `submitInput` 跑在 tcell 事件循环线程，回答分支却用 `QueueUpdateDraw`（投递后阻塞等回调在事件循环执行完）→ 自死锁 | 事件循环内直接 `addChatLine`/`renderAllDirect`；AST 扫描测试锁住「`submitInput` 同步路径不得出现 `QueueUpdate`」 |

同一死锁模式在 v0.7.2 的 **Ctrl+L / `/redraw`** 上先出现过一次，本版一并把它按「事件循环内同步重绘 / goroutine 投递队列」两个入口显式拆开，根治这一类问题。

状态栏新增项目行：`📁 codes/mizar  ⎇ main ✱3  │ 会话 a1b2c3d4  │ 已运行 12m` —— 路径只取末两级、家目录折叠 `~`；带 git 分支（detached 显示短 SHA）与未提交改动数；路径超宽时只对目录段横向滞动，分支/会话/时长固定，窗口末端对齐路径末尾并停留，**项目名始终看得全**；git 命令只在启动与任务结束时各跑一次，渲染只读缓存。

## v0.7.2 亮点：Windows 交互再修一轮

v0.7.1 的两处修复在 Windows 实机上仍能复现，这一版把根因补全：

| 问题 | 根因 | 修复 |
|---|---|---|
| 滚轮**仍然**会提示「任务已取消」 | ConPTY 把泄漏的鼠标序列拆成多条输入记录**分批** flush，间隔可达几百毫秒，90ms 窗口等不到 `[` 就当成真按了 Esc | Windows 确认窗口 90ms→300ms；最近见过泄漏时放宽到 1.2s 且到点仍在泄漏就不取消；**两段式 Esc**（第一次只提示，2.5s 内再按一次才取消） |
| 粘贴多行文本「一个字一个字地蹦」 | 没有 bracketed paste，每个字符都是独立按键：`replace()` → `changedFunc` 全文扫描 → 一次全屏重绘 | **攒批**（间隔 <8ms 判定粘贴）→ 空闲 30ms 一次性 `SetText`；期间跳过 `root.Draw()` 并吞掉屏幕输出，只重画一次 |
| 聊天区留下**擦不掉的残留文字**（右侧/上半区） | ① `log`/`fmt.Printf`/OSC52 绕过 tcell 直写终端；② CellBuffer 宽度落后于终端实际宽度，右侧永不重绘 | TUI 下 log 改道诊断日志、提醒改走聊天区、OSC52 不直写；看门狗每 2s 比对尺寸变化即整屏重画 + 空闲兜底；`Ctrl+L` / `/redraw` 手动强制重绘 |
| 按左方向键出现 `[D`（同理 `[A`/`[H`/`[3~`） | 终端把原始 VT 序列逐字符送上来，tview 只认 Key，`[` 与 `D` 被当成普通文本 | 新增 raw-VT 解码层：`ESC[A/B/C/D`、`ESC[1~`…`ESC[24~`、`ESC[1;5C`、`ESC O A`、`ESC`+字符→Alt+字符；认不出/半截超时的序列按原文补回，绝不吞输入 |

Unix 有 bracketed paste，粘贴本来就是整段处理，不受影响。

## v0.7.1 亮点：手感修复

| 问题 | 根因 | 修复 |
|---|---|---|
| Windows 聊天区滚一下滚轮就提示「任务已取消」 | ConPTY 把泄漏的鼠标事件还原成 `ESC[<35;66;61M`，tcell 把开头 `ESC` 当成真 Esc | Esc 先挂起并等待坐标序列（v0.7.2 补全为多批兜底） |
| 长任务跑着时输入框发涩 | 每 60~100ms 全量重绘，Markdown 渲染 52.7ms/次、状态栏重算 4.8ms/次 | 渲染/状态栏缓存 + 重绘合并 → 0.49ms / 1.4µs |

另外：**发布资产一律 xz 压缩**（128/121/170 MB → 72/66/107 MB），因为未压缩包在本地上传链路上几乎传不完。

## v0.7.0 亮点：把「计算」和「编译」都装进一个文件

这一版只有两件事，但都指向同一个目标——**内网离线机器上，除了拷一个二进制，什么都别装**。

| 能力 | 形态 | 解决什么 |
|---|---|---|
| **Zig→wasm 计算内核** | 进程内 wasm（wazero 纯 Go 运行时） | 需要一段可跨平台分发的「计算字节码」，且绝不能引入 cgo |
| **内嵌 Zig 工具链** | 官方归档 `go:embed`，`/zig init` 释放 | 目标机没有编译器/编译器太老，却要**现场编 C/Zig 并 exec 运行** |

两条路径都不破坏 `CGO_ENABLED=0`、纯静态单文件、跨发行版（CentOS 7 / glibc 2.17）部署：

- **wasm 内核**：`internal/wasmkern/`，`.wasm` 用 `go:embed` 随二进制走，惰性编译 + `CompilationCache` + `sync.Pool` 实例池，二进制增量约 2.6 MB。已落地 `count_tokens`（token 估算）与 `bigram`（分词）两个内核。**但实测纯 Go 更快，所以默认仍走 Go**——内核的价值是沙箱与字节码分发，不是性能（详见 [docs/zig-wasm-eval.md](docs/zig-wasm-eval.md)）。
- **内嵌 Zig 工具链**：`zig cc` 本身就是完整的 C 编译器，单包自带各版本 glibc stub，`-target x86_64-linux-gnu.2.17` 直接产出能在 CentOS 7 上跑的产物。产物是**独立二进制**，Mizar 只通过 `bash`/`exec` 调用，进程边界通信（stdin/stdout/exit code），与 cgo 完全无关。
- **一包一架构**：`go:embed all:zigdist` 是目录级的，没法按 `GOARCH` 排除。所以发版前用 `scripts/zigdist-select.sh` 重排目录，**每个发布二进制只带自己那份归档**（linux/amd64→x86_64、linux/arm64→aarch64、windows/amd64→x86_64-windows），不多背 50 MB。
- **不污染系统**：只释放到 `~/.cache/mizar/zig/<平台>/`，绝不写 `/usr/local/bin`、不建系统级软链接。

---

## 核心特性

### 1. 交互式 TUI
基于 tview 构建的终端界面，支持：
- 鼠标滚轮滚动 + 点击不窃取焦点（Windows 下鼠标上报默认关闭，见 `platform_input.go`）
- 状态栏两行：第一行项目信息（路径 / git 分支与改动数 / 会话短号 / 运行时长），第二行模型名、思考等级、上下文占用等（详见 v0.7.3 亮点）
- 输入框多行编辑 + Tab 自动补全
- **本地 bash 直执行**：`!` 开头的输入直接在本地执行 bash 命令，命令与输出都纳入对话历史（详见 [快速开始](#快速开始)）
- 执行中消息排队，Alt+↑ 取回
- 聊天区翻页：`PgUp`/`PgDn`，vim 风格 `Ctrl+U`/`Ctrl+D`、`Alt+K`/`Alt+J`（上/下 10 行）、`Alt+G`/`Alt+Shift+G`（到顶/底）
- 流式输出 + 等待进度指示（LLM SSE → Agent 流式回调 → TUI/Server 增量渲染）

### 2. 内置工具（30+ 个）
基础工具 `bash` / `grep` / `find` / `read` / `write` / `edit` / `ls` / `skill_manage`，+ dsh 复刻新增：
- **`todo`**：会话待办清单（动作式 API：list / add / toggle / clear，支持 `blocked_by` 串行依赖——完成前置自动解锁后继）。状态随会话持久化——内嵌在工具返回文本的标记段中，会话恢复/分支时按历史回放重建（对齐 pi 的 `examples/extensions/todo.ts`）；用 `/todos` 查看
- **`ask_user_question`**：向用户提问并等待回答。问题以文本编号选项呈现，用户回复编号即完成选择（TUI / 经典 / `-task` 模式均可用，多选 `1,3`）；无交互界面时自动降级为「选项写进正文 + 用户下一条回编号」
- **`delegate_task`**：子代理并行委派（`tasks[]` fan-out，role 四选一 leaf/implement/explore/review，只读角色强制摘除写工具）。运行中进度：`/subagents` 查看、TUI 状态栏与 WebUI `/ws` 实时推送（对齐 hermes delegate_tool）
- **`skill`**：按名加载技能全文（渐进式披露，避免系统提示过长）
- **`job_list` / `job_output` / `job_kill`**：后台任务管理（bash 支持 `run_in_background`，任务完成后自动注入通知）
- **`memory`**：结构化长期记忆读写（add / list / remove / count，四分类 user/feedback/project/reference，写后立即注入系统提示）
- **`worktree_create` / `worktree_leave` / `worktree_list`**：git worktree 隔离，配合 `delegate_task` 的 `working_dir` 在独立工作树里跑实验性改动
- **`tool_search`**：延迟工具加载——`tool_inject_mode=index` 时按名称/关键词加载被推迟注入的工具 schema
- **`session_search`**：跨全部历史会话的全文检索（SQLite FTS5 增量索引；搜索/上下文/整段/列表四模式）
- **`open_url`**：用系统默认浏览器打开授权/登录 URL（`{url, print_only?}`）。遇到 OAuth 授权场景（MCP server 401、CLI 打印设备码链接）时，把地址一步交给用户，而不是让 agent 去开浏览器自动化替用户登录
其他能力：文件模糊搜索（`files_fuzzy`）、大文件有界分段读取（`fs_read_range`，单次 4MB）、文档格式解析（PDF/DOCX/XLSX）、图片读取（多模态网关，`image_read` 开）、Bash 详细截断警告、原生 OpenAI function calling 工具调用。

### 3. 宿主函数（Host Functions）
通过 Go 暴露给插件使用的内置能力：
- **文件系统**：`fs_read_range` 大文件分片读取
- **数据库**：`db_query` / `db_exec_batch` / `db_close`（SQLite3 / MySQL / PostgreSQL）
- **网络**：`tcp_server` / `tcp_client` / `ftp_client` / `ws_client`
- **浏览器**：`browser_open/goto/eval/click/type/snapshot/html/screenshot/tabs/new_tab/wait/close`
  —— 零依赖 CDP 直连**客户机已有的** Chrome/Chromium/Edge/Brave（自动发现，不下载内核；
  Firefox 走 WebDriver BiDi 与 CDP 不兼容，明确不支持），通过内置 `browser_use` 插件以 `action` 调用；
  `attachPort` 可接管用户自己带调试端口启动的浏览器
- **HTTP**：`http_request` 统一请求
- **中文分词**：`seg_cut` / `seg_pos`
- **纯函数**：`time` / `uuid` / `base64` / `sha256` / `path` / `url`
- **Token 计数**：`count_tokens`
- **MCP 调用**：`mcp_call` 调用外部 MCP 服务器（配置在独立的 `~/.mizar/mcp.json`）。
  鉴权失败时会把线索带进错误信息——HTTP 401/403 附 `WWW-Authenticate`/`Link` 头并解析出授权地址，
  stdio server 保留 stderr 尾部（授权 URL 常打在这里）；子进程退出会立刻让调用失败而不是干等 30s 超时。
  配合 `open_url` 工具，遇到 OAuth 时直接让用户本人打开链接授权
- **MCP 服务端**：`--serve --token` 后 `POST /mcp` 把 Mizar 的工具暴露给 Claude/CodeBuddy/Cursor 等 MCP 客户端（见 [`docs/mcp-server.md`](docs/mcp-server.md)）

### 4. 插件系统
- **热重载**：修改 `.ts` / `.js` 文件后自动生效，无需重启
- **生命周期钩子**：`plugin_init` / `plugin_cleanup`，文件删除时自动卸载
- **JS 插件免编译直跑**：`.js` 文件直接由 goja 解释执行
- **LSP 插件扩展**：JS 插件可注册 Provider，支持诊断 / 定义跳转 / 引用查找 / 补全
- **统一入口 `/plugins`**：`/plugins` 列出（✅ 已加载 / ⛔ 已禁用）、`/plugins disable <名>` 卸载并持久化、`/plugins enable <名>` 启用、`/plugins reload` 重载全部、`/plugins info <名>` 看该插件导出的工具与命令。禁用状态存于 `~/.mizar/extensions/.disabled.json`，重启后保持。用于切换插件后端（如用 HMEM 记忆插件替代内置 SQLite 版，与其它 agent 共用记忆）。旧命令 `/list_plugins`、`/enable_plugin`、`/disable_plugin`、`/reload_plugins` 保留为兼容别名。
- **内置插件清单**（随二进制 `go:embed`，首次运行自动释放到 `~/.mizar/extensions/`）：

| 插件 | 工具 | 作用 |
|---|---|---|
| `browser_use.ts` | `browser_use` | 真实浏览器自动化：驱动客户机**已有的** Chrome/Chromium/Edge/Brave（零依赖 CDP，不下载内核）打开网页、点击、填表、读正文、截图、多标签页。`action` 取 open/goto/snapshot/text/click/type/eval/html/screenshot/wait/tabs/new_tab/close |
| `db.ts` | `db_query` 等 | PostgreSQL / MySQL / SQLite 增删改、查看表结构 |
| `image_vision.ts` | `image_describe` | 多模态图片识别 |
| `memory.ts` / `memory_hmem.ts` | `mem_*` | 长期记忆（见下节，二选一） |
| `skill_market.ts` | `market_skill_*` + `/market` | 云技能市场（SkillHub，免鉴权）：`/market <关键词>` 搜到带编号清单 → `/market install <编号>` 装到 `~/.mizar/skills/` |

- **内置资产自动释放**：以上插件与技能（交接 / 记忆 / 数据库 / 浏览器）用 `go:embed` 内嵌，**首次运行自动释放**到 `~/.mizar`，**只补缺不覆盖**（保护用户修改），`--no-assets` 可关闭。

### 4.1 记忆后端（本地 SQLite / HMEM 服务端，二选一）

内置两个记忆插件，导出同名 `mem_*` 工具，**同时只启用一个**：

| 插件 | 后端 | 特点 | 默认 |
|------|------|------|------|
| `memory.ts` | 本地 SQLite | 零外部服务、零依赖，开箱即用；中文 bigram 分词检索 | ✅ 启用 |
| `memory_hmem.ts` | [HMEM Server](https://github.com/icefairy/hmem_hermes_agent) | 向量+关键词混合检索、反思引擎（经验→洞察）、知识图谱，**多 agent 共用一套记忆** | ⛔ 禁用 |

```bash
# 切换到 HMEM 版（需先部署 HMEM Server）
/disable_plugin memory.ts
/enable_plugin memory_hmem.ts
```

HMEM 连接配置：环境变量 `MIZAR_HMEM_API_URL` / `MIZAR_HMEM_API_KEY` / `MIZAR_HMEM_NAMESPACE`，或 `/mem config set apiUrl http://localhost:8000`。

### 5. 技能系统
- SKILL.md 纯文本技能，frontmatter 解析后注入上下文
- 技能索引注入（缓存友好，正文变化不破坏 System prompt 前缀缓存）
- 技能使用统计 + 周报 + 禁用功能
- `skill_manage` 工具自动沉淀经验

**注入策略（`skill_inject_mode`）**

技能按「索引 + 按需读取正文」注入，避免技能库随项目数量增长把上下文吃光：

| 值 | 行为 | 适用 |
|---|---|---|
| `index`（默认） | 系统提示只放**索引**（技能名 + 描述 + 路径），正文由模型用 `read` / `skill` 工具按需加载 | 日常使用（缓存友好） |
| `full` | 所有技能正文全量注入系统提示 | 技能很少（<5 个）且希望模型不看工具直接知道细节 |

index 模式下的具体规则：

- **开局**（首条消息之前）：只注入 `always: true` 的常驻技能 + 当前项目的 `project-<目录名>` 技能。不按名字序凑数——那只会塞进无关条目，还和本轮按相关性注入的那段重复。
- **每轮**：再按本轮任务文本打分（技能名 6 分、触发词 4 分、分类 3 分、描述词重叠 0~3 分），只补 **top-8** 相关技能；其余用一行「另有 N 个技能未列出」提示，模型需要时调 `skill_search {"query":"关键词"}` 检索。
- **项目隔离**：`project-<目录名>` 技能只在你**当前所在目录**就是那个项目、或本轮任务文本提到该项目名时注入；其它项目的 `project-*` 只认强信号（名字/触发词/分类），不吃描述里的泛词。目录名比较前两边都做 slug 归一化，所以 `My_Project` 目录也能命中 `project-my-project` 技能。当前项目的那个技能始终保留（它就是这个仓库的构建/发布/约定笔记）。
- **入选门槛**：强信号命中，或描述重叠 ≥2 分（≈ 描述里 1/3 以上的词命中）。只靠一个泛字（「项目/需要/使用」）蹭到 1 分的技能不注入——这类噪声曾把 top-8 名额占满。
- **常驻**：SKILL.md frontmatter 写 `always: true` 即每轮都在视野里，适合「一直在用、错过就麻烦」的基础技能（例如 handoff、anysearch）。
- 文件读写、文件检索、shell 是**内置工具**（`read` / `write` / `edit` / `grep` / `find` / `ls` / `bash`），始终随工具定义注入，不需要也不应该写成技能。
- 技能增删后通过 `ReloadTools` 失效系统提示缓存；正文变化不影响索引，前缀缓存不失效。

```jsonc
// ~/.mizar/config.json
{
  "skill_inject_mode": "index"   // index（默认）| full
}
```

**分类目录**（对齐 Hermes 的 `skills/<category>/<name>/SKILL.md`）：
```
~/.mizar/skills/
├── handoff/SKILL.md              # 未分类
├── devops/
│   ├── docker-ops/SKILL.md       # 分类 devops
│   └── k8s-debug/SKILL.md
└── reverse/ida-tips/SKILL.md
```
- 分类 = 技能目录的父目录名，不写进 frontmatter（单一事实源）
- 创建时自动归类：`skill_manager {"action":"create","name":"docker-ops","category":"devops"}` → 落到 `devops/docker-ops/SKILL.md`
- 读取时支持：`list` 按分类分组、`list {category:"devops"}` 只列该分类、索引注入带 `[devops]` 前缀
- 定位支持简写：`edit/patch/delete {"name":"docker-ops"}` 自动在分类目录里找；也可写 `devops/docker-ops`
- 分类目录本身不含 SKILL.md，不会被误当成技能；删空技能后自动清理空分类目录
- 不传 `category` 时行为与旧版完全一致（落到顶层 `~/.mizar/skills/<name>/SKILL.md`）

### 6. Server 模式（持久运行 + 三种接入协议）
```bash
./mizar --serve --addr :3003 --token your-token \
  --base-url http://127.0.0.1:3002/v1 --model deepseek-flash
```

| 接入方式 | 端点 | 用法 |
|---|---|---|
| OpenAI 兼容 | `POST /v1/chat/completions` | 任意 OpenAI SDK 改 `base_url` 即可 |
| JSON-RPC 2.0 | `POST /rpc` | `agent.run` / `agent.steer` / `agent.abort` / `tools.list` / `system.ping` |
| 插件 REST | `GET/POST /ext/<name>` | 插件导出的 `rpc_<name>` 直接当 REST 调（Bearer） |
| WebSocket | `GET /ws` | 实时事件流 + 中途快速纠正（steer） |
| Web UI | `GET /web/` | 浏览器界面：多会话 / 模型切换 / 对话参数 / 流式输出 / 粘贴图片随消息发送 / 工作空间占用与清理 |
| 路由清单 | `GET /admin/routes` | 机器可读端点总表（含插件动态端点） |

> 📖 **完整 API 文档（所有端点、请求/响应、示例）：[`docs/api.md`](docs/api.md)**
> 🧾 机器可读 schema：[`docs/openapi.json`](docs/openapi.json)（`mizar -gen-openapi` 生成）

**自定义 Web UI 前端**（v0.8.4+，改前端不用重编译）：
```bash
mizar -webui-out -        # 释放前端到 ~/.mizar/webui/（index.html / app.js / style.css）
# 编辑后直接 mizar -serve，外部目录优先于内嵌版本；改文件即时生效
```
详见 [`docs/api.md` 6.4 节](docs/api.md)。

运行期动态开关服务：
```bash
curl -X POST localhost:3003/admin/switch -d '{"service":"ws","enabled":false}' \
  -H "Authorization: Bearer your-token"
```

### 7. 会话记忆（Path-Scoped）
- 按工作目录自动恢复/创建会话（类似 Pi 的 path-scoped session memory）
- JSONL 格式会话日志：追加 / 加载 / 列表 / 删除 / 续接
- **退出记账**：每次退出（TUI/经典模式）自动把当前会话 ID 记到会话根目录的
  唯一状态文件 `~/.mizar/sessions/last-session.json`（含 `{id, scope}`）；下次用
  **`mizar -c`**（或 `-continue`）即可直接续接「**全局**最后一次退出的会话」，
  自动切到该会话所在的作用域，无需记住 UUID。没有记录时回退为新建会话。
- 每条消息带 `timestamp`（RFC3339 毫秒），落盘即打点，无需调用方关心
- AbortReason 归一化与分类（8 种原因）

#### 7.1 时间感知（Time Awareness）
长会话经常会"隔一天再回来继续"，但模型此前看不到任何时间信息，容易把隔天的续接当成刚才的连续对话。现在：

- **当前实时时间**每轮注入一条 system 消息作为准确时间基准（不写进系统提示词——那里是前缀缓存区，逐轮变动会打穿缓存）
- **间隔提醒**：历史最后一条消息距现在超过 **1 小时**时，插入一条【时间提示】，显式说明已过去多久（"3 天 2 小时"），并提示不要假定上下文仍然连贯、涉及时效/文件状态/服务状态先重新核实
- 短间隔静默：一问一答是常态，逐条提醒纯属噪声
- 旧会话（无时间戳）不编造提示，行为不变

效果示例（隔 3 天续接）：

```
[system] 当前实时时间：2026-10-21 11:31:26（周三，+08:00）。请以此为准确时间基准；往轮消息时间仅为历史参考。
[user]   【时间提示】注意：距会话上一条消息（2026-10-18 09:00）已过去 3 天 2 小时（周日），
         用户可能已切换任务或环境状况已变。请勿假定上下文仍然连贯；如涉及时效、文件状态、
         进程/服务状态等，先重新核实再作答。
```

#### 7.2 会话压缩与持久化（Compaction）

上下文接近窗口上限时自动压缩旧消息为结构化摘要（Goal / Progress / Decisions / Next Steps），释放上下文但保留关键信息。

- **压缩记录落盘**：压缩发生时向会话文件追加一条 `{"type":"compaction","summary":...,"first_kept_index":N}` 记录（对齐 pi 的 `CompactionEntry`）。加载时重建为「摘要 + 保留范围 + 压缩后新增消息」——压缩成果跨进程有效，不会每次续接都重新压一遍。
- **原始对话不丢**：压缩是**追加记录**而非改写历史，JSONL 每一行原始消息都保留。导出/查看仍是完整历史，`Store.LoadRaw()` 可取全量。
- **摘要输出预算跟随模型**：取模型 output limit 的一半（默认 1500、封顶 8000），避免推理型模型把预算耗在 reasoning 上导致摘要失败（`generation hit the token cap`）。
- **旧会话兼容**：无 `type` 字段的行按普通消息解析，存量会话无需迁移。

**压缩必须真的有效**——三种「假成功」都已堵掉，宁可放弃也不写有害记录：

| 情况 | 以前 | 现在 |
|---|---|---|
| 无合法切点（保留预算内全是不可切消息） | 原样返回，日志仍打 `result=` 且钩子报 `Compacted:true`，token 完全没变 | 报 `compact_skip reason=no-cut-point`，`Compacted` 如实为 `false` |
| 摘要为空（模型只产出 reasoning 或被输出上限截断） | 压缩记录照写，加载后等于**静默丢弃前面所有消息**且无摘要补偿 | 直接报错放弃本次压缩 |
| 压缩后 token 反而变大（小窗口下 `keep` 与固定开销叠加所致） | 照写记录，白花一次 LLM 调用 | 校验「压缩后必须变小」，退化即放弃 |

> 判据不是「保留了多少 token」，而是**压缩后是否真的变小**——任何比例启发式在小窗口或大 system prompt 场景都会失效，结果校验才是可靠的不变量。

#### 7.3 上下文自愈（Self-Healing）

最常见的故障是 `context_window` 配得比模型真实上限大（比如配 128000 但模型实际只支持 32K）。此时本地估算看不出问题，但**发任何消息都会持续撞 400**（最大上下文超限），此前只能手工删会话。

现在会自动自愈：

| 阶段 | 动作 |
|---|---|
| 1 | 强制压缩（`CompactForce`），保留最近约一半历史 |
| 2 | 仍失败 → 按窗口 1/4 硬截断 |
| 3 | 仍失败 → **递进裁剪**：10% → 20% → 40% → 60%，每档重发一次请求 |

裁剪优先级：

1. **超大工具结果**（>4000 token）—— 一条日志顶几十条聊天，置占位符保留调用配对
2. **最老的消息** —— 从头部按需丢弃
3. `system` 与**最新消息永远保留**

裁剪结果**落盘**（`{"type":"compaction","emergency":true,...}`），用户退出再进来直接从保留起点重建，不会重新撞 400。界面上明确提示：

```
⚠ 上下文超限：已临时裁剪 40% 历史消息（保留 12 条），原始记录仍完整保存在会话文件中
```

#### 7.4 直连对话（`/chat`）

有时你只想直接问模型一句话，不想要系统提示词、工具定义、技能索引、会话历史任何干扰：

```
/chat 你好，用一句话介绍你自己
```

- **零注入**：不注入 system prompt / 工具 / 技能 / 历史，只发这一句话
- **沿用当前设置**：模型与思考等级与你平时用的完全一致
- **纯旁路**：不走 Agent 主循环、不读写会话历史、不落盘，聊完即忘
- **典型用途**：临时问答、模型自检、对照「有无提示词」时的原始回答差异

实测可以验证注入确实为零：问「你知道自己是什么系统吗」，模型回答的是它自己的原生身份，而不是 Mizar。

#### 7.5 版本检查（`/checkupdate`）

```
/checkupdate
```

从项目主页读取最新版本与更新内容，与当前版本比对：

```
🔔 发现新版本: v0.7.1（当前 v0.5.9）

  更新内容: 交互修复：滚轮不再误取消任务 + 长任务输入不再发涩
  ...
  本命令不会自动更新。请自行获取新版本后替换二进制：
    详情/下载: https://icefairy.github.io/mizar/
```

- **只提醒，不自动更新**：命令不下载、不改任何文件，是否升级由你决定
- **三种结论**：发现新版 / 已是最新 / 本地版本更新（开发中会比站点新）
- **失败不打扰**：网络不可达或站点改版，给出提示并附站点地址，不影响使用

#### 7.6 本地 bash 直执行（`!` 前缀）

有时你只是想跑一条 shell 命令，看一眼结果、再让模型基于输出继续推理，而不想让模型自己调 `bash` 工具绕一圈：

```
!ls -la
!git status
!cat config.json | head -20
```

- **输入框直接以 `!` 开头**：命令交给平台默认 shell 执行（Unix=`bash -c`，Windows=`PowerShell`/`cmd`，可用 `MIZAR_SHELL` 覆盖），30 秒超时，stderr 合并到 stdout
- **CLI 模式**：命令与输出直接打印到终端，同时写入会话历史与内存 `Initial`，下一轮模型能看到
- **TUI 模式**：命令以 `user` 行立即显示，输出以 `cmd` 角色异步显示（保留原始换行，不按 markdown 重排），同步写入会话历史与内存
- **会话续接**：命令与输出都会落盘，会话重启后仍可续接
- **典型用途**：查环境状态（`!df -h`、`!ps aux`）、快速读文件（`!cat x.json`）、git 查询（`!git log -5`）
- **空命令**：输入单独的 `!` 会提示用法，不执行任何东西

注意：`!` 命令不经模型，也不会触发工具调用；需要模型基于输出推理时，直接在下一条消息里发任务即可。

#### 7.8 模型提问（`ask_user_question`）在 WebUI 里弹窗选

模型需要确认/选择时（如「用哪个方案」、计划审批），TUI 是在聊天区列出编号选项让你回数字；
**WebUI 现在是直接弹窗**：

- 单选 = 圆点选项，多选 = 复选框，模型没给选项时是自由输入框；
- 每题显示题干 + 选项描述，未选必填项会提示而**不会静默卡住**；
- **没有超时**：你可以离开很久再回来选，题目不会过期；
- 刷新页面 / WebSocket 断线重连后，未答的弹窗会**自动恢复**；
- 点「中止」或输入 `/stop` 会关闭弹窗（服务端返回「用户未作答」，模型自行决策）。

实现：`Server.AskUser` 阻塞等待 + WS `ask_user`/`ask_close` 事件 +
`POST /web/api/answer` 回填；`GET /web/api/ask` 供刷新后恢复。

#### 7.7 停止任务（`/stop`）与等待期间的消息

**停止任务**：`/stop`（别名 `/abort`、`/停止`、`/取消`）立即停止当前运行的任务：

- **TUI**：与 ESC 取消同一条路径，但**无需两段式确认**；同时清空「待注入的纠正」和
  「排队消息」——用户既然要求停止，这些消息不应在本轮结束后又被自动补发。
  未在运行时提示「当前没有正在运行的任务」。
- **WebUI**：输入框直接输入 `/stop`，或点右上角「中止」按钮。停止后保留已输出的部分内容，
  末尾标注「⏹ 任务已停止」，不再显示为红色错误。
- **其它入口**：`POST /web/api/abort`、JSON-RPC `agent.abort` 都会同时清空残留 steer。

**等待期间发的消息在 WebUI 里可见**：任务运行中继续发消息（打断模式=注入当前循环纠正，
排队模式=本轮结束后发送），现在会在对话区下方出现一条**待处理消息栏**：

```
待处理消息 · 1 条已注入当前任务 · 2 条等待本轮结束后发送
  已注入  换个方向，用 grep 工具    ✕
  排队    再看看那个配置文件        ✕
  排队    顺便把注释补上            ✕
```

- 徽标「已注入」= 已作为纠正注入当前循环（本轮结束后不再补发，避免重复）；
  「排队」= 本轮结束后自动发送为新任务。
- 每条可点 ✕ 单独取消；切/建会话时按会话过滤。
- steer 消息也会**同步落盘**到会话历史，刷新页面不会丢。


**鼠标（Windows 同样支持）**：TUI 里鼠标上报默认开启——滚轮滚动、左键拖选即复制（双击选整行、
Esc 取消选区）、右键粘贴都可用。若碰到旧终端把鼠标事件泄漏成 `[<35;66;61M` 之类的乱码，可随时关掉：

```
/mouse              # 查看当前状态
/mouse off          # 关闭（改用终端原生拖选 + Ctrl+Shift+C/V）
/mouse on           # 重新开启
/mouse toggle       # 反转
```

也可用环境变量 `MIZAR_MOUSE=0` 或 `config.json` 的 `"mouse": false` 设默认值；键盘快捷键
（`PgUp/PgDn`、`Ctrl+U/D`、`Alt+K/J`、`Alt+C` 拷贝模式）始终可用。

**Windows 用户的命令执行器**：`bash` 工具、`!` 命令、目标门禁、插件 `shell_exec` 统一走
「平台默认 shell」——Unix 是 `bash`/`sh`（PATH 里找不到时按绝对路径兜底
`/system/bin/sh`、Termux、Magisk/KernelSU 的 busybox），Windows 依次尝试 `pwsh`（PowerShell 7）→
`powershell`（系统自带 5.1）→ `cmd`（PowerShell 优先，因为 cmd 的批处理语法太弱，
模型写稍复杂的命令几乎必失败）。可随时手动切换：

```
/shell                                   # 查看当前执行器 + 本机可用清单 + 能力矩阵
/shell cmd                               # 切到 cmd（老脚本只认批处理语法时）
/shell pwsh                              # 切到 PowerShell 7
/shell C:\Program Files\Git\bin\bash.exe   # 装了 Git-Bash 想走 POSIX 语法
/shell mksh                              # Android/su 环境切到系统 mksh
/shell auto                              # 恢复平台自动探测
```

- 切换会**立即探针验证**（跑一条 `echo`），并把选择写入 `config.json`（重启后仍生效）；
- 也支持环境变量 `MIZAR_SHELL`（一次性覆盖，优先级低于 `/shell`）；
- 切换后系统提示的「命令行环境」一节会跟着更新，模型会改用对应语法。

**Android / Termux / root 与精简容器**：`su -c`、Magisk、受限容器常把 `PATH` 重置成极简集
甚至空，导致 `/system/bin/sh` 明明存在却探测不到（表现为「命令全挂」）。Mizar 现在：

- 候选 shell 按**绝对路径兜底**（`/system/bin/sh`、`/system/xbin`、`/vendor/bin`、Magisk
  `/data/adb/magisk`、KernelSU `/data/adb/ksu/bin`、APatch、Termux `$PREFIX/bin`），
  有 `busybox` 时按 `busybox sh -c` 调用；
- `internal/caps` 实测环境能力（缺失 awk、是否可写临时目录等）并把结论写进系统提示的
  「命令行环境」，避免模型写 `awk` / `sed -i` / bash 专有语法而后失败；
- 大输出截断落盘自动改到**真实可写**的临时目录（不再死磕 `/tmp`）；
- `/shell` 会显示能力矩阵，一眼看清本机到底有什么工具。

### 8. LSP 支持
- **作为客户端**：通过 stdio 启动语言服务器（gopls/tsserver），提供 `lsp_diagnostics` / `lsp_definition` / `lsp_references` / `lsp_completion` 工具
- **作为服务器**：`--lsp-server` 模式，通过 stdio 接收 JSON-RPC 请求
- **RepoMap 工具**：`repo_map` 注册，帮助 Agent 理解项目结构

### 9. 网络层
- TCP 服务端 / 客户端
- FTP 客户端
- WebSocket 客户端
- Panic 隔离 + 执行超时，提升稳定性

### 10. 循环卫生守卫（Loop Guard）
复刻 deepseek-harness 的 **repeat-tool-reminder**：同一工具 + 规范化参数（JSON deep key-sort）连续重复时，在阈值 [3, 5, 8] 处渐进注入提醒（gentle → detailed，点名工具/次数/参数预览），最后才终止任务。相比原 WeakModelTuner 直接 kill 的死循环检测，更能给弱模型纠偏机会，提高任务完成率。

### 11. 会话标题（Session Titles）
会话列表 `/sessions` 展示自动推导标题（首条用户消息截断 60 字符）。标题持久化到 `~/.mizar/sessions/<scope>/titles.json`，支持用户重命名钉住。

### 12. 计划模式（Plan Mode）
复刻 deepseek-harness 的 plan-mode：`/plan` 进入计划模式，模型先探索设计方案并通过 `exit_plan_mode` 提交计划，用户审批后继续执行；`/plan off` 直接退出。系统提示词中注入规划引导语（可自定义），TUI 模式下弹出审批界面。

### 13. 会话目标（Goal）
复刻 deepseek-harness 的 goal 工具 + pi-goal 的 `/goal` 斜杠命令：
- 工具：`get_goal`/`create_goal`/`update_goal`（edit/pause/resume/complete/blocked）
- 命令：`/goal <目标>` 创建、`/goal status` 查看、`/goal pause`/`resume`/`complete`/`blocked <原因>`/`clear`
- create/edit/pause/resume 需人类直接消息权限；complete/blocked 可由模型自动报告（blocked 需满足连续阈值）
- 适用于长期多步骤任务的目标管理

### 14. 定时提醒（Schedule）
复刻 deepseek-harness 的 schedule：`schedule_create`/`schedule_list`/`schedule_delete`。支持三种模式：`after <n>秒`（延迟提醒）、`at <RFC3339>`（绝对时间）、`every <n>秒`（固定间隔，最小 5 分钟）。到期后以终端输出 + 日志方式通知。

### 15. 100 场景验证框架
开发 70 场景 + 运维 30 场景，支持 task / interactive / rpc 三种模式，全量日志 + Pi 对比测试。

### 16. 结构化长期记忆（四分类 + 自动注入，C-7）
对齐 CodeBuddy 的 MEMORY.md 设计：小而精、**每会话自动进入系统提示**的固定分类事实清单，与记忆插件（HMEM 语义检索）分工互补。

- **存储**：`~/.mizar/memory/MEMORY.md`，四个固定章节 `## user / ## feedback / ## project / ## reference`，一行一条事实（人类可读可手改）。
- **自动注入**：启动时渲染注入段（上限 200 条 / 8000 字节，超限截断并提示），模型无需检索即可看到已知偏好/约定。
- **写入即生效**：`memory` 工具（`add` / `list` / `remove` / `count`）或 `/memory` 命令写入后立即刷新系统提示，新事实**当轮即可见**。
- **容错**：未知分类归 `reference`，章节外散条目忽略，换行折叠为单行（保持「一行一事实」结构），同分类重复条目幂等。
- **开关**：`config.json` 的 `memory_enabled`（默认开启）可关闭自动注入（工具仍可用）。

```
/memory                                   # 查看全部
/memory add user 用户偏好结论先行           # 记一条
/memory add project 所有 Go 代码走 gofmt
/memory rm user 1                          # 按列表序号删
/memory clear [类别]                        # 清空
```

### 17. git worktree 隔离（C-8）
为实验性改动提供独立 git worktree，**大改/重构/试错失败可整体丢弃**，不污染主工作区。

- 工具 `worktree_create` / `worktree_leave` / `worktree_list`，全走 git 官方命令（`add -b` / `remove [--force]` / `list --porcelain`），**只删目录不删分支、不自动 merge**；默认路径 `<repo>.worktrees/<branch>`。
- **与 delegate_task 联动**：`working_dir` 现在**真正生效**——子代理的 `bash`/`read`/`write`/`grep`/`find`/`ls`/`repo_map` 都锚定到该目录（此前只写提示锚点、仍按进程 cwd 跑，隔离形同虚设；现由 `internal/agent/workdir_wrap.go` 按目录包装工具，仅作用于子代理，不影响主代理与并发会话）。

```
# 在隔离环境里干一段实验性改动
worktree_create {"branch":"exp-refactor"}
delegate_task   {"goal":"重构 X ...", "working_dir":"<上一步返回的路径>"}
# 满意后自行 git merge；不要则
worktree_leave  {"path":"exp-refactor","force":true}
```

### 18. 延迟工具加载（C-9）
照抄技能渐进披露思路，工具定义也能「按需加载」，几十个工具不再每次请求都全量注入 schema。

- **开关**：`config.json` 的 `tool_inject_mode`（`full` 默认 = 现行为零破坏；`index` = 按需）。
- **index 模式**：系统提示与发给 LLM 的 tools 清单只含**核心工具**（bash/read/write/edit/grep/find/ls/respond/todo/ask_user_question/skill/skill_search/委派系列/tool_search），其余工具只列「名称 + 一句话描述」的静态索引（缓存友好）。
- **tool_search**：模型需要时先调 `tool_search {"names":["db_query"]}` 或 `{"query":"数据库"}`, 加载后本会话保持可用，下一轮即可正常调用。
- **隔离**：已加载集合随 Agent 实例（会话）隔离，Web 多会话互不串台。

### 19. 项目信任（P-5）
克隆来的仓库可借 `AGENTS.md` / `.cursorrules` / `USER.md` / `.mizar/prompts/*.md` 注入任意指令（提示注入）。首次进入含项目级资源的目录时询问一次是否信任：

- 记录在 `~/.mizar/project_trust.json`（path → trusted/denied），之后不再追问。
- **未信任**：跳过项目级上下文文件注入与项目级 `.mizar/prompts` 加载（全局 `~/.mizar` 下的文件始终可信）。
- **非交互环境**（管道/CI/headless）：按「拒绝」处理，不阻塞启动。
- `/trust` 查看记录、`/trust reset [路径]` 重新询问。

### 20. 会话导出 HTML（P-6）
把整段会话导出成**单文件自包含 HTML**（内联 CSS、无外部 JS/CDN，内网离线可用）：用户/助手/工具/摘要分区渲染，工具调用与结果折叠为 `<details>`，代码块极简关键字高亮，全部文本 HTML 转义（防 XSS）。

```bash
mizar -export -session <id> -export-out sess.html   # 指定会话（支持跨作用域短 ID）
mizar -export -c -export-out last.html             # 导出全局最后一次会话
# 交互中：
/export ~/session.html                             # 导出当前会话
```

### 21. 图片读取（P-7，需多模态网关）
`config.json` 设 `image_read: true` 后，`read` 工具遇到图片文件（png / jpg / jpeg / gif / webp / bmp，≤8MB）不再走文本，而是把图片作为**视觉附件**随下一条消息发送（LLM 层编码为 OpenAI 多模态 `content` 数组，`data:` URI）。默认关闭，避免向非多模态端点发 content 数组；单轮上限 8 张。

### 22. 学习闭环：技能图谱 + 反思（H-7）
对齐 Hermes 的 learning graph：把「学到的东西」变成看得见的图谱，并把图谱翻译成可执行的改进建议。

- **图谱**（`/learn graph`）：节点 = 技能（带使用次数/分类/创建者）+ 结构化记忆条目；边 = SKILL.md frontmatter 的 `related_skills`（显式关联）+ 记忆↔技能的**中英混合词法重叠**（2-gram，阈值 ≥2 分，滤掉单字偶然重叠）。附带密度统计：孤立节点占比、分类分布、agent 创建数。
- **反思**（`/learn reflect`）：纯启发式、不依赖 LLM，四类可执行洞察——孤岛技能 / 高频工具模式值得沉淀 / 记忆与技能脱节 / 大量技能从未使用。
- **JSON**（`/learn json`）：给前端或其他工具消费。
- 技能 frontmatter 新增两个字段：`related_skills: [a, b]`、`created_by: agent|user|learn`。图谱只收录「有学习信号」的技能（被使用过 或 agent/learn 创建），预置但从未用的技能不进图。

```
/learn graph      # 技能与记忆的关联图谱 + 孤立节点
/learn reflect    # 我该补哪些关联 / 哪些技能该删 / 哪些习惯该沉淀
```

### 23. 会话全文搜索（H-1）
`session_search` 工具 + `/search` 命令：跨全部历史会话按内容检索（此前只能 `/sessions` 看列表再手动 grep 文件）。

- **SQLite FTS5 增量索引**（`~/.mizar/sessions/search.db`），`tokenize=trigram`——中文、英文都能子串命中；按文件字节偏移只索引新增行，删除的会话自动清索引。
- 只索引读得懂的部分（用户/助手消息、摘要、工具调用参数），跳过工具长输出与压缩/分叉/子代理元数据行。
- 查询词 <3 字符（trigram 索引不到）时自动退化为 LIKE，短词也能搜。
- 四种用法：`{query}` 搜索 ｜ `{session_id, seq}` 看上下文 ｜ `{session_id}` 整段回看 ｜ `{}` 列出已索引会话。

```
/search hermes          # 找「之前聊过 hermes 的会话」
/search                 # 列出已索引会话
```

### 24. 待办压缩后重注入（H-2）
上下文压缩会把 `todo` 工具的历史结果摘要掉，模型随即「忘记」还有哪些事没做完——表现为压缩后突然说「已完成」或重复开工。现在压缩成功后立刻把**未完成的待办**重新注入消息流（只注 pending，完成项不注以免模型重做），对齐 Hermes 的 `format_for_injection`。

---

## 快速开始

```bash
# 内网服务器，无外网、无 Node、无 Python
curl -O http://192.168.1.10:8080/mizar-linux-amd64   # 或 scp 一个文件
chmod +x mizar

# 直接启动，进入交互式 TUI 后配置供应商与模型
./mizar
  # /provider list                 列出已记住的供应商（家里直连 / 隧道代理 / 其它上游）
  # /provider add <名> <url> [key] [model]  收藏一个供应商
  # /provider use <名>             切换供应商（TUI / WebUI 通用）
  # /provider del <名>             删除收藏
  # /provider <baseURL> <apiKey>   临时切换（并自动收藏，兼容旧用法）
  # /model <name>                   切换模型（自动列出供应商可用模型）
  # /think <level>                  设置思考等级（auto/off/low/medium/high）
  # /config                        查看当前配置（max_steps / context_window / user_agent）
  # /config user_agent MyApp/1.0   自定义 User-Agent，立即生效并持久化（覆盖对话/列模型/MCP/插件请求）
  # /mcp list                      列出已配置的 MCP server 及其连接状态（别名 /mcp ls）
  # /mcp add <name> <url|command>  添加 MCP server（http 或 stdio，写入 ~/.mizar/mcp.json）
  # /mcp test <name>               测试连接并列出工具
  # /mcp reload                    改完 mcp.json 后重载（重建连接，无需重启）
  # MCP 配置独立存放: ~/.mizar/mcp.json（写错也不影响 config.json 的渠道配置）
  # /templates                     列出可用 prompt 模板及其可填占位符（$1 / ${1:-默认} / ${@} …）
  # /template <name> [args]        展开模板（直接在对话里输入 /<name> [args] 亦可）
  # 鼠标拖选即复制（双击选整行，Esc 取消；Shift+拖拽用终端原生选择）
  # /grill                         拷问模式：动手前用 ask_user_question 把需求问到没歧义（/grill off 退出）
  # /plan                          计划模式：先出方案再动手（模型调 exit_plan_mode 提交；/plan off 强制退出）
  # /permission                    权限门禁：/permission default 后写类与危险命令执行前弹确认（auto|default|acceptEdits|plan）
  # /subagents                     查看子任务列表与状态（delegate_task 派发的子代理，运行中含最近一步）
  # /compact                       立即压缩上下文（可附摘要指引）
  # /chat <内容>                    直连对话：不注入任何提示词直接问模型
  # !ls -la                         本地 bash 直执行：!开头直接运行，命令+输出纳入对话历史
  # /checkupdate                   检查是否有新版本（只提醒，不自动更新）
  # /zig                           查看内嵌 Zig 工具链状态（版本/是否内嵌/是否已释放）
  # /zig init                      释放内嵌 Zig 到 ~/.cache/mizar/zig/，之后可现场编 C/Zig
  # /zig path                      打印 zig 可执行文件路径
  # /zig new-mcp ./myserver        生成 Zig MCP server 骨架（形态B：独立二进制子进程）
  # /zig new-wasm ./mykernel       生成 Zig wasm 内核骨架（形态A：内嵌计算内核）

# 也可通过命令行 flag 一次性指定（跳过交互配置）
./mizar -base-url http://127.0.0.1:3002/v1 -api-key sk-xxxx -model deepseek-flash
```

```bash
# Agent 自举：让它写一个插件
./mizar "写一个插件：每天 9 点检查磁盘占用，超过 80% 发飞书告警"

# 插件已生成并热加载
ls extensions/
#   disk_watch.ts
```

### WebSocket 快速纠正示例
看到输出不对立刻纠正（类似 Pi 的 steer）：

```python
import websocket, json
ws = websocket.create_connection(
    "ws://localhost:3003/ws",
    header=["Authorization: Bearer your-token"]
)
ws.send(json.dumps({
    "jsonrpc": "2.0", "id": "r1",
    "method": "agent.run",
    "params": {"task": "..."}
}))
# 收到事件流，发现不对 →
ws.send(json.dumps({
    "jsonrpc": "2.0", "id": "s1",
    "method": "agent.steer",
    "params": {"message": "方向错了，改成..."}
}))
# ack 秒回，纠正注入下一轮循环
```

---

## 项目结构

```
mizar/
├── cmd/mizar/              # 入口
├── internal/
│   ├── agent/              # Agent 循环（任务规划/工具调用/错误修复/压缩自愈）
│   ├── assets/             # go:embed 内置插件与技能（首次运行自动释放）
│   ├── builtins/           # 内置工具实现（文件/搜索/任务/goal/schedule/GUI）
│   ├── config/             # 配置加载（~/.mizar/config.json）
│   ├── context/            # 上下文估算与裁剪
│   ├── diag/               # 诊断日志（query.* 结构化事件）
│   ├── engine/             # goja 内嵌 JS 引擎 + esbuild 编译管线 + 宿主桥（DB/TCP/FTP/WS/浏览器 CDP）
│   ├── jobs/               # 后台任务管理（job_list / job_output / job_kill）
│   ├── lifecycle/          # 生命周期钩子管理
│   ├── exporter/           # 会话导出 HTML（自包含单文件，-export/`/export`）
│   ├── llm/                # LLM 客户端（OpenAI 兼容协议）
│   ├── lsp/                # LSP 客户端 + 服务器
│   ├── learninggraph/      # 技能图谱（H-7：技能/记忆节点 + 关联边 + 密度统计）
│   ├── memory/             # 结构化长期记忆（四分类 MEMORY.md，自动注入）
│   ├── mcp/                # MCP 客户端（stdio/HTTP）
│   ├── needle/             # needle 协议支持
│   ├── plugins/            # 插件加载器（扫描 .ts → 编译 → 注册工具）
│   ├── prompts/            # Prompt 模板加载与展开
│   ├── reflect/            # 反思引擎（H-7：孤岛技能/高频工具/记忆脱节洞察）
│   ├── repo/               # 仓库地图（repo_map 工具）
│   ├── schedule/           # 定时提醒
│   ├── server/             # HTTP/RPC/WebSocket 服务器
│   ├── session/            # 会话管理（JSONL 持久化 + 压缩记录）
│   ├── sessionsearch/      # 会话全文搜索（H-1：FTS5 增量索引）
│   ├── skills/             # SKILL.md 加载器（解析 frontmatter → 注入上下文）
│   ├── trust/              # 项目信任（project_trust.json，首次进入询问）
│   ├── utils/              # 通用工具函数
│   ├── wasmkern/           # Zig→wasm 计算内核（wazero 纯 Go 运行时，无 cgo）
│   │   ├── *.zig           # 内核源码
│   │   ├── *.wasm          # 编译产物（已提交，构建不依赖 zig）
│   │   └── wasmkern.go     # 加载/实例池/两段式调用 API
│   ├── worktree/           # git worktree 隔离（worktree_create/leave/list）
│   └── zigboot/            # 内嵌 Zig 工具链（/zig 释放到本地缓存，供内网现场编译）
│       ├── zigboot.go      # 内嵌归档的定位/原子解压/状态
│       ├── templates.go    # /zig new-mcp、/zig new-wasm 的脚手架生成
│       ├── templates/      # 内嵌骨架（zig-mcp/server.zig、zig-wasm/kernel.zig）
│       └── zigdist/        # 归档目录（默认空，.gitignore 忽略，--embed 生成）
├── extensions/             # 插件目录（Agent 自写的 .ts 文件）
├── skills/                 # 技能目录（SKILL.md）
├── scenarios/              # 验证场景（开发 70 / 运维 30）
├── docs/                   # 设计文档
└── go.mod
```

详细设计见 [docs/architecture.md](docs/architecture.md)。

> 🧪 **Zig→wasm 内核的实测开销**（单次调用、内存、GC 尖刺、可调试性）见
> [docs/zig-wasm-eval.md](docs/zig-wasm-eval.md)：wasm 的收益是**沙箱与跨平台
> 字节码**，不是性能——性能上它是净损失，因此内核默认走纯 Go。

---

## 版本号从哪来

**唯一真源**：`cmd/mizar/main.go` 第 57 行

```go
var version = "v0.8.24"
```

改版本**只改这一处**，其余各处要么自动派生、要么需要手动同步：

| 位置 | 如何获取 | 是否需要手改 |
|---|---|---|
| `mizar --version` / TUI 横幅 / WebUI（顶栏、左侧栏底部、页面标题） | 二进制内置的 `version` 变量 | ❌ 自动 |
| `Makefile` 的 `VERSION`（发布包命名 `mizar_v0.8.24-<平台>.tgz`） | `sed` 从 `main.go` 解析 | ❌ 自动 |
| `/web/api/version` 与 `/web/api/me` 返回的 `version` 字段 | `server.cfg.Version` ← `versionString()` | ❌ 自动 |
| 本 README 顶部的「当前版本」与 Version 徽章 | — | ✅ **需手改** |
| `docs/changelog.md` 的版本标题 | — | ✅ **需手改** |

> ⚠️ 发版三步：① 改 `main.go` 的 `version` ② 在 `docs/changelog.md` 顶部新增 `## [vX.Y.Z] — 日期` 段
> ③ 同步本 README 顶部那两行（正文 + 徽章）。漏了第③步不影响功能，但会让人从文档看到的版本过时。

---

## 构建与发布

```bash
# 构建（默认 strip，不压 UPX）
make build

# 发布版（strip + UPX 压缩）
make release

# 单文件可执行，无需任何运行时依赖
./mizar --help
```

**可选：重编 wasm 计算内核**（仅当修改 `internal/wasmkern/*.zig` 时需要）

```bash
make zig-kernels     # 需要 zig；未安装则跳过，仍用仓库里已提交的 .wasm
```

内核产物已提交到仓库，因此**正常构建与发布不依赖 zig**。
wazero 是纯 Go 实现的 wasm 运行时，所以 `CGO_ENABLED=0`、纯静态、
Windows 交叉编译等前提完全不受影响（实测二进制增量约 2.6 MB / +3.9%）。

内核开关（默认全部走纯 Go）：
- `MIZAR_WASM_KERNEL=force` 强制 `count_tokens` 走 wasm，`=0` 全部禁用
- `MIZAR_WASM_BIGRAM=force` 让 bigram 分词走 wasm（默认关，实测纯 Go 更快）
- `MIZAR_WASM_VERIFY=1` 内核结果与 Go 参考逐 token 交叉校验

> 实测结论：这两种算法的**纯 Go 实现都比 wasm 内核快**（详见
> `internal/engine/memscore_bench_test.go`）。内核保留为可复用基础设施与
> 对照基准，默认不接管热路径——诚实的默认值比「看起来用了黑科技」更重要。

真正带来数量级收益的是**把循环搬出 goja**：记忆检索的 2000 条打分从
goja 逐条的 102 ms / 372k 分配，改为宿主函数 `mem_score` 批量计算后
10.8 ms / 4.2k 分配（**9.4×**）。

---

## 内嵌 Zig 工具链（内网现场编译 C/Zig）

内网离线场景下，目标机不一定自带编译器。Mizar 可以把官方 Zig 工具链
**内嵌进二进制**，目标机拷一个文件即可现场编译 C/Zig（`zig cc` 也是 C 编译器），
产物是独立可执行文件，再由 `bash` 工具以 `exec` 方式运行——**不涉及 cgo，
不破坏「纯静态单文件」的部署模型**。

### 两种「用 Zig 扩展 Mizar」的形态

| | 形态 A：wasm 计算内核 | 形态 B：MCP server 子进程 |
|---|---|---|
| 产物 | `.wasm`，编译期 `go:embed` 进 Mizar | 独立静态二进制，由 Mizar `exec` 拉起 |
| 插件里怎么用 | `wasm_invoke(kernel, fn, "文本")` | `mcp_call(server, tool, args)` |
| 能力边界 | 纯计算、沙箱、无系统调用 | 全部系统能力（IO/网络/多线程） |
| 改代码后 | 重新构建 Mizar | 重新 `zig build-exe` + `/mcp reload`（无需重启 Mizar） |

一条命令生成可编译的骨架：

```bash
# 出现提示符后
/zig new-wasm ./mykernel     # 形态A：kernel.zig（通用 ABI：in_ptr/in_len → 响应头）
/zig new-mcp  ./myserver     # 形态B：server.zig（JSON-RPC 2.0 按行协议，含 echo/hostname 示例）
```

Zig 二进制本身**不能**像 .ts 插件那样在进程内热替换（Linux 上运行中的可执行文件被覆盖，
旧进程仍跑旧 inode）；但 `/mcp reload` 会杀掉旧子进程按同路径重启，因此是「重编译 + reload」
级别的近似热加载。完整解释与逐步教程见 [docs/zig-plugin-forms.md](docs/zig-plugin-forms.md)。

### 发版侧（有网的机器）

```bash
make zig-fetch      # 按当前架构下载到 ~/.cache/zig（缓存优先，可复用）
make zig-embed      # 下载并复制到 internal/zigboot/zigdist/，随后 make build-zig 内嵌
make zig-clean      # 清理缓存
```

等价于直接调用脚本（支持 `--arch` / `--version` / `--offline-check`）：

```bash
scripts/fetch-zig.sh --arch x86_64-linux        # 内网主力
scripts/fetch-zig.sh --arch aarch64-linux       # arm64（aarch64 与 arm64 是同一架构）
scripts/fetch-zig.sh --arch x86_64-windows      # Windows 版（.zip 归档）
```

**注意 `arm64` 与 `aarch64` 是同一架构的两个叫法**（Linux/Go 叫 arm64，
Zig/LLVM 叫 aarch64），官方归档名统一是 `zig-aarch64-linux-*.tar.xz`，
不需要下载两份。真正不同的只有 32 位 ARM（`arm-linux`）。

### 一包一架构：每个二进制只嵌自己那份（重要）

`go:embed all:zigdist` 是**目录级**的，无法按 `GOARCH` 条件排除。若把三个
归档都扔进 `zigdist/`，那不管编哪个平台，二进制都会平白增大 ~200 MB。
因此发版流程用 `scripts/zigdist-select.sh` 在**每次构建前重排目录**：

```bash
scripts/zigdist-select.sh x86_64-linux      # 只留 x86_64 归档（缓存没有再下）
scripts/zigdist-select.sh aarch64-linux     # 只留 aarch64 归档
scripts/zigdist-select.sh x86_64-windows    # 只留 Windows 归档
scripts/zigdist-select.sh none              # 清空，不嵌任何 Zig
scripts/zigdist-select.sh all               # 全放进去（做通用大包时用）
scripts/zigdist-select.sh host              # 只留本机当前平台（按 uname 自动判断）
# 也支持简写 amd64 / arm64
```

**本地构建默认不嵌 Zig**：`make build` 会先 `zigdist-select.sh none`，产物约 71 MB；
需要「单文件自带 Zig、目标机离线 `/zig init`」时才用 `make build-zig`（产物约 126 MB）。
这样即使之前跑过 `make release`，本地日常构建也不会被 200 MB 的归档撑大。

> **体积异常（本地二进制 270+ MB）怎么查**：先看 `du -sh internal/zigboot/zigdist/`。
> `make build` 不嵌 Zig 时应为 0；只有在跑 `build-zig` / `release-*` 期间才会临时放归档，
> 随后自动恢复为 `none`。历史上 `make release` 结尾会把三个平台全量 `select all`，
> 导致之后每次 `make build` 都吞下 201 MB 归档（71 + 201 ≈ 272 MB），现已改为 `none`。

`make release` 已自动串好这套流程：

```bash
make release           # 一次编三个平台，各自内嵌对应 Zig
make release-xz        # 同上，并额外生成 dist/*.xz（发布上传用这个）
make release-amd64     # 只编 linux/amd64（内嵌 x86_64-linux）
make release-arm64     # 只编 linux/arm64（内嵌 aarch64-linux）
make release-windows   # 只编 windows/amd64 官方版（Win8.1/10/11，build: win10-native）
make release-windows-win7    # 只编 Windows 7 兼容版（补丁 SDK，build: win7-compat）
make release-windows-both    # 一次出两份 Windows 产物（内网同时有 Win7 + Win10 时用）
make release-xz-arm64  # 只编 arm64 并压成 dist/mizar-linux-arm64.xz
```

> **发布到 GitHub 的资产一律压缩**：release 上只放 `.xz`，不放未压缩的裸二进制。
> 未压缩 128/121/170 MB 在本地上传链路（经常被 RST 或触发「60 秒无数据」超时）
> 几乎传不上去；`xz -T0 -6` 后约 72/66/107 MB，成功率高得多。
> 下载后解压：`xz -d mizar-linux-amd64.xz && chmod +x mizar-linux-amd64`。

实测产物（0.17.1，Zig 只嵌自己那份）：

| 产物 | 大小 | 内嵌归档 | 下载体积（xz -6） |
|---|---|---|---|
| `mizar-linux-amd64` | 128 MB | `zig-x86_64-linux-0.17.1.tar.xz`（55 MB） | 72 MB |
| `mizar-linux-arm64` | 121 MB | `zig-aarch64-linux-0.17.1.tar.xz`（51 MB） | 66 MB |
| `mizar-windows-amd64.exe` | 170 MB | `zig-x86_64-windows-0.17.1.zip`（96 MB） | 107 MB |
| `mizar-win7.exe` | 170 MB | 同上 | 107 MB |

### Windows 两份产物（Win7 / Win10+ 分开）

Go 1.21 起官方最低要求 Windows 10，官方 SDK 编出的 exe 在 **Win7 上启动即崩**
（runtime 用 `ProcessPrng`，Win8+ 才有）。因此 Windows 出两份，业务代码完全一致，
只换编译器：

| 目标系统 | 产物 | `-version` 显示 | 长路径行为 |
|---|---|---|---|
| Windows 7 SP1 / Server 2008 R2 | `mizar-win7.exe` | `(win7-compat)` | 手动加 `\\?\` 前缀 |
| Windows 8.1 / 10 / 11 | `mizar-windows-amd64.exe` | `(win10-native)` | 系统原生处理 |

两份产物的 `-version`、启动诊断日志、Web UI 状态栏都会显示构建标识，
现场装错包一眼可见。Win7 上还想额外说明：**TUI 需要支持 VT 转义的终端**，
Win7 自带 conhost 不支持，启动时会明确提示并降级经典模式（
`mizar -tui=false`）或用 `mizar -serve` 走网页界面。

归档目录 `internal/zigboot/zigdist/` 已被 `.gitignore` 忽略（属构建产物）。
**未内嵌时二进制照常构建**，只是 `/zig` 会提示未内嵌。

### 目标侧（内网机器）

```
/zig            # 状态：版本 / 是否内嵌 / 是否已释放 / 缓存路径
/zig init       # 释放内嵌归档到 ~/.cache/mizar/zig/<平台>/（幂等，原子解压）
/zig init -f    # 强制重新释放
/zig path       # 打印 zig 可执行文件路径
/zig clean      # 删除运行时释放目录
```

释放后即可在任务里直接让 Agent 用 `bash` 调 zig：

```bash
~/.cache/mizar/zig/x86_64-linux/zig cc -O3 -march=native calc.c -o calc
./calc 1000
```

**释放路径与软链接**（明确一下，避免误解）：

- 释放目录：`~/.cache/mizar/zig/<平台>/`，如 `~/.cache/mizar/zig/x86_64-linux/`。
  可用环境变量 `MIZAR_ZIG_CACHE` 整体改到别处（例如放到空间更大的分区）。
- 平台子目录名与官方归档一致：`x86_64-linux` / `aarch64-linux` / `x86_64-windows`。
- Windows 上 zig 可执行文件是 `zig.exe`，其余平台是 `zig`。
- **不会写 `/usr/local/bin` 或 `/usr/bin`，也不会建任何系统级软链接。**
  原因：内网机器常是多用户/无 sudo/受限容器，污染系统 PATH 风险大且难清理；
  而且同一台机器可能同时存在多个 Mizar 版本。需要 PATH 里直接敲 `zig` 时，
  自己在 shell 里加即可：

  ```bash
  export PATH="$HOME/.cache/mizar/zig/x86_64-linux:$PATH"
  ```

  （归档内的 `lib/`、`doc/` 是 zig 自己按相对路径查找的，跟着 `zig` 二进制走，
  所以复制/移动整个 `<平台>` 目录仍然可用。）

### 实测（x86_64-linux，0.17.1）

| 项目 | 数值 |
|---|---|
| 内嵌归档 | 54.8 MB（sha256 `3581863e…b17a`，官方校验通过） |
| 二进制增量 | 86 MB → 141 MB（+55 MB，仅当 `--embed` 时） |
| `/zig init` 首释 | 12 s（纯 Go `ulikunitz/xz` 解压，`CGO_ENABLED=0`，不依赖系统 `xz`） |
| 释放后体积 | 181 MB（`zig` 单文件 177 MB + `lib/std` 与 C 头文件） |
| `zig cc` 编 C | 5 s，产物 7.3 KB，`GLIBC_2.2.5` 起可用（CentOS 7 无障碍） |
| 原生 Zig 编译 | `zig build-exe -O ReleaseSmall -fstrip` → 134 KB，**静态、无任何动态依赖** |
| 交叉编译 | `-target aarch64-linux-gnu.2.17` 出 arm64 动态产物；`-target aarch64-linux` 出 arm64 静态产物 |

> **下载慢的坑**：ziglang.org 对单连接限速极狠（实测 ~15 KB/s，57 MB 要一小时），
> 但对**并发 Range 请求**宽松得多。`scripts/fetch-zig.sh` 因此默认用 32 路分片
> 下载（`--jobs N` 可调，`--single` 回落单连接），实测 15 s 拿完 17 MB 等效速率，
> 约 1 分钟下完整个归档。

> **为什么不是 gcc / 为什么不 cgo**：内网机器自带的 gcc 往往很老（CentOS 7 是
> 4.8.5），且 glibc 版本与编译机不一致会直接跑不起来；而「产物是独立进程、
> 用 exec 调用」的方案让 glibc 天然一致（现场编现场跑），也没有 cgo 的
> `CGO_ENABLED=1` 依赖。Zig 单包自带 C 编译器与各版本 glibc stub，
> 一个 55 MB 压缩包就能覆盖全平台交叉编译（`zig cc -target x86_64-linux-gnu.2.17`）。

---

## 与 Pi 的对比

Mizar 参考了 [Pi Agent](https://github.com/mariozechner/pi) 的设计理念，但采用 Go 语言重写，目标是在**零依赖离线环境**中实现同等能力。

| 特性 | Pi | Mizar |
|---|---|---|
| 核心语言 | TypeScript (Node.js) | Go |
| 运行时依赖 | npm + node_modules | 零依赖 |
| 插件格式 | TS 扩展 | TS / JS（goja + esbuild） |
| 技能格式 | SKILL.md | SKILL.md（兼容） |
| 工具协议 | 内置 + 扩展 | MCP 协议 |
| 离线部署 | ❌ | ✅ |
| 会话记忆 | 全局 JSONL | Path-Scoped JSONL |
| LSP | 内置 | 客户端 + 服务器双模式 |
| 循环卫生 | — | RepeatGuard（渐进提醒，复刻 dsh） |
| 会话标题 | 自动推导 | 首条用户消息 fallback |
| ask_user | — | TUI 模式支持暂停等回答 |
| 后台任务 | — | job_list/job_output/job_kill |
| todo | — | 会话待办清单（动作式 API，状态随会话持久化） |
| 计划模式 | /plan + exit_plan_mode | /plan + exit_plan_mode（TUI 审批） |
| 会话目标 | create/get/update_goal | get_goal/create_goal/update_goal（权限约束） |
| 定时提醒 | schedule_create/list/delete | schedule_create/list/delete（after/at/every） |
| 验证框架 | — | 100 场景验证 |

完整对比分析见 [docs/pi-comparison.md](docs/pi-comparison.md)。

---

## 与 Hermes Agent 的对比

[Hermes Agent](https://github.com/NousResearch/hermes-agent)（Nous Research）是另一个定位的参考对象：**云端常驻的多平台消息机器人 + 自进化研究代理**（Python，191k 行，22 个消息平台，学习闭环）。Mizar 与它**不是同一赛道**——一个要「拷一个文件到内网就跑」，一个要「在云端 VM 上 7×24 服务 22 个聊天平台」。

| 维度 | Hermes | Mizar |
|---|---|---|
| 定位 | 云端常驻 / 多平台消息 / 研究代理 | 离线内网 CLI 编码 Agent |
| 部署 | Python + venv + node_modules（3.2G） | 静态 Go 二进制，零依赖 |
| 内嵌编译器 | — | ✅ Zig 工具链（`/zig init` 现场编 C/Zig） |
| WASM 计算内核 | — | ✅ Zig→wasm（wazero 纯 Go） |
| 插件 | Python + manifest | TS/JS 单文件热重载 |
| 消息平台网关 | ✅ 22 个（telegram/discord/slack/whatsapp/…） | ❌ 定位外（可用 MCP/插件外挂） |
| 会话全文搜索 | ✅ SQLite FTS5（4 种模式） | ✅ FTS5 增量索引 + 四模式（H-1） |
| 学习闭环 | ✅ 自动建技能 + 记忆图谱 + 反思 | ✅ 技能图谱 + 反思（H-7）+ background_review |
| 终端后端 | ✅ 6 种（local/docker/ssh/daytona/modal/singularity） | 🟡 仅本地 shell（docker/ssh 值得补） |
| 多模态 | ✅ vision/image_gen/video_gen/tts(18)/asr/computer_use(18) | 🟡 图片识别 + 图片读取，其余靠 MCP |
| 多凭据池 | ✅ 同 provider 多 key 轮换 + 模型冷却 | ❌ 仅多供应商收藏夹 |
| 子代理委派 | ✅ delegate_task（10+ 文件） | ✅ delegate_task（单文件，含进度/落盘/嵌套/steer） |
| 工具按需加载 | ✅ tool_search/describe/call 三桥接 + BM25 | ✅ tool_search（关键词匹配） |
| 代码量 | 191k 行 Python | 76k 行 Go |

**结论**：Mizar 在「极简 / 离线 / 自举（内嵌编译器 + wasm）」上更彻底；Hermes 在「生态广度（消息平台、多模态、学习闭环）」上是另一个量级。**已落地三项**：会话全文搜索（H-1）、todo 压缩后重注入（H-2）、技能图谱+反思（H-7）；memory 字符预算细分（H-3）经评估收益低，**已决定不做**。

完整逐项对比见 [docs/hermes-comparison.md](docs/hermes-comparison.md)。

---

## 关联项目

开阳生态下的配套项目，可独立部署或组合使用：

| 项目 | 仓库 | 说明 |
|------|------|------|
| **开阳 Agent** | [icefairy/mizar](https://github.com/icefairy/mizar) | 本项目：终端 AI 编码助手，单个静态二进制，零依赖离线运行 |
| **璇玑网关** | [icefairy/xuanji](https://github.com/icefairy/xuanji) | API 网关，为开阳 Agent 提供多供应商模型路由、鉴权与流量管理 |
| **飞鹤输入法** | [icefairy/feihe](https://github.com/icefairy/feihe) | 开源输入法，支持自定义词库与插件扩展 |
| **HMEM 记忆系统** | [icefairy/hmem_hermes_agent](https://github.com/icefairy/hmem_hermes_agent) | 分布式长期记忆后端，为开阳 Agent 提供 HMEM 服务端记忆模式（见 §4.1） |

### 25. 项目技能沉淀（聊过的项目自动总结成技能）
和某个项目聊过之后，后台复盘会把**这个项目的相关内容**沉淀成一条技能；下次再在这个项目里干活，这条技能一加载就等于恢复了该项目的相关记忆。

- **写在全局技能库**：`~/.mizar/skills/project-<目录名>/SKILL.md`（不写进项目目录，换机器/换 checkout 都还在）
- **增量更新而非覆盖**：复盘时先把该技能的**现有内容**喂给模型（read-before-write），已存在的走 `update_skill`（合并、不丢旧内容）；不存在才 `new_skill`。用户手写的技能绝不会被后台覆盖
- **只记耐用的东西**：项目用途/目录结构/构建测试命令/必须遵守的约定/踩过的坑/外部端点路径；一次性任务结果与流水账不记
- **当轮即生效**：写入后自动重载技能索引并失效提示缓存，不用等重启
- 触发节奏：技能侧按**工具调用迭代数**（默认每 3 次工具调用评估一次），记忆侧按**用户轮数**

```
# 首次在某项目里聊几轮后
ls ~/.mizar/skills/project-<目录名>/SKILL.md   # 自动生成
/skills                                        # 列表里能看到它
# 下次同项目开工，它已在系统提示的技能索引里
```
