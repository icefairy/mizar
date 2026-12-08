package engine

import (
	"fmt"
	"strings"
)

// HostDoc 宿主函数文档（两级：Brief 供精简清单，Full 供 doc_get 按需查询）。
// 这里是宿主函数的权威文档来源——新增/修改宿主函数时同步维护本条。
type HostDoc struct {
	Name  string // 函数名
	Brief string // 精简版一句话（自动生成清单用）
	Full  string // 完整文档（参数/返回/示例/常见坑）
}

// hostDocs 全部宿主函数文档表（顺序即清单顺序）。
// 精简清单与 doc_get 均以此为唯一数据源，杜绝文档与代码脱节。
var hostDocs = []HostDoc{
	// ---- 文件 ----
	{Name: "fs_read", Brief: "读取文件全文（限 10MB）", Full: `fs_read(path) -> string
读取文件全文，返回文件内容字符串。
参数: path — 绝对或相对路径
限制: 超过 10MB 报错；大文件用 fs_read_range 分片
示例: fs_read("/data/app.db")`},
	{Name: "fs_read_range", Brief: "有界 seek 读取（单次 4MB）", Full: `fs_read_range(path, offset, length) -> [content, totalSize]
按偏移量读取文件片段，返回 [内容, 文件总大小]。
参数: offset — 起始字节；length — 读取字节数（上限 4MB）
用途: 大文件分片读取，配合 totalSize 循环取完
示例: const [c, total] = fs_read_range("/big.log", 0, 1024*1024)`},
	{Name: "fs_write", Brief: "写入文件（覆盖）", Full: `fs_write(path, content) -> void
写文件，不存在则创建，存在则覆盖。自动建父目录。
示例: fs_write("/tmp/x.txt", "hello")`},
	{Name: "fs_list", Brief: "列出目录内容", Full: `fs_list(dir) -> string[]
返回目录下所有条目名（不含路径前缀），非递归。
示例: fs_list("/data/codes")`},

	// ---- 网络 ----
	{Name: "http_get", Brief: "GET 请求", Full: `http_get(url) -> string
发起 GET 请求，返回响应体字符串。无超时参数（默认 30s）。
示例: http_get("https://api.example.com/v1/status")`},
	{Name: "http_post", Brief: "POST 请求（JSON body）", Full: `http_post(url, body) -> string
POST 请求，body 为 JSON 字符串，自动设置 Content-Type: application/json。
示例: http_post("https://api.example.com/v1/create", json_encode({name: "x"}))`},
	{Name: "http_request", Brief: "通用 HTTP 请求（任意方法/头）", Full: `http_request(method, url, body, headersJSON) -> string
通用 HTTP：method 任意（GET/POST/PUT/DELETE/PATCH），headersJSON 为 JSON 字符串对象。
示例: http_request("PUT", "https://api.example.com/v1/up", "{\"a\":1}", "{\"X-Token\":\"abc\"}")`},

	// ---- 数据 ----
	{Name: "json_encode", Brief: "对象转 JSON 字符串", Full: `json_encode(v) -> string
任意 JS 值转 JSON 字符串。
示例: json_encode({a: 1, b: [2, 3]})  // "{\"a\":1,\"b\":[2,3]}"`},
	{Name: "json_decode", Brief: "JSON 字符串转对象", Full: `json_decode(s) -> object
JSON 字符串解析为 JS 对象。非法 JSON 抛错。
示例: json_decode("{\"a\":1}").a  // 1`},
	{Name: "shell_exec", Brief: "执行 shell 命令", Full: `shell_exec(cmd) -> string
执行 shell 命令并返回 stdout。stderr 合并到输出。
安全: 命令字符串会被 shell 解析——禁止拼接不可信输入；优先用 fs_*/http_* 宿主函数
示例: shell_exec("df -h | tail -5")`},

	// ---- 基础 ----
	{Name: "log", Brief: "写日志", Full: `log(msg) -> void
写入主进程日志（stdout，带时间戳）。调试用。
示例: log("plugin started")`},
	{Name: "sleep", Brief: "休眠毫秒", Full: `sleep(ms) -> void
阻塞休眠指定毫秒。轮询场景配合使用。
示例: sleep(1000)  // 等 1 秒`},
	{Name: "llm_chat", Brief: "调用大模型对话", Full: `llm_chat(messagesJSON) -> string
调用配置的大模型，messages 为 OpenAI 格式 JSON 数组，返回 assistant 文本。
示例: llm_chat(json_encode([{role: "user", content: "你好"}]))`},
	{Name: "ai_chat", Brief: "直连大模型对话（非流式，全参数）", Full: `ai_chat(reqJSON) -> string
复用主程序 LLM 通道的直连对话，不走 agent 循环（无工具、无控制 JSON 包装）。
reqJSON 字段（均可选，除 messages 外）:
  model        覆盖默认模型（空 = 用当前模型）
  system       系统提示词
  messages     [{"role":"user","content":"..."}] 数组
  temperature  温度 0-2
  max_tokens   最大输出 token
  thinking     思考等级: auto/off/low/medium/high/xhigh/max
  images       [{"url":"..."}] 或 [{"base64":"...","mime":"image/png"}]（多模态图片）
  video        视频 URL（多模态视频）
返回 assistant 纯文本。长调用注意插件 30s 执行超时。
示例: ai_chat(json_encode({messages:[{role:"user",content:"总结这个文件"}], temperature:0.3, max_tokens:500}))`},
	{Name: "ai_chat_stream", Brief: "直连大模型对话（流式）", Full: `ai_chat_stream(reqJSON, onDelta) -> string
与 ai_chat 相同的参数，但流式返回。onDelta 为 JS 回调函数，
逐分片收到 {"thinking":"...","content":"..."} JSON 字符串。
阻塞直到流结束，返回完整回复文本。
示例: ai_chat_stream(json_encode({messages:[{role:"user",content:"写首诗"}]}), (d) => { log(d) })`},

	// ---- 数据库 ----
	{Name: "db_query", Brief: "数据库查询（sqlite3/mysql/postgres）", Full: `db_query(driver, dsn, sql) -> string
内置数据库访问，驱动白名单: sqlite3 / mysql / postgres（纯 Go 免 CGO）。
SELECT/SHOW/PRAGMA 返回 JSON 行数组 [{"col":val},...]；写语句返回 {"rowsAffected":N}。
连接按 driver|dsn 池化复用；会话状态（PRAGMA/SET/临时表）跨调用保留，需干净会话用 db_close。
SQL 注入: db_query 只接字符串，拼接前必须转义（见坑）
示例: db_query("sqlite3", "/data/app.db", "SELECT id FROM users LIMIT 5")
坑: ①逐条 INSERT 慢（每条重建事务），批量用 db_exec_batch；②字符串参数用 .replace(/'/g, "''") 转义`},
	{Name: "db_exec_batch", Brief: "事务批量执行 SQL 数组", Full: `db_exec_batch(driver, dsn, sqlsJSON) -> string
SQL 数组一个事务执行，任一失败整体回滚。返回 {"rowsAffected":N,"statements":M}。
每条可含分号多语句（自动拆分）。写多行优先用它（比逐条 db_query 快 10x+）。
示例: db_exec_batch("sqlite3", "/d.db", json_encode([
  "CREATE TABLE IF NOT EXISTS t (id INTEGER)",
  "INSERT INTO t VALUES (1); INSERT INTO t VALUES (2);"
]))`},
	{Name: "db_close", Brief: "关闭连接丢弃会话残留", Full: `db_close(driver, dsn) -> string
关闭 driver|dsn 的连接池连接，丢弃该连接上的会话状态（PRAGMA/SET/临时表）。
下次 db_query 自动重建连接。幂等。:memory: 库 close 后数据消失。
示例: db_close("sqlite3", "/data/app.db")`},

	// ---- 外部能力 ----
	{Name: "mcp_call", Brief: "调用外部 MCP server 工具", Full: `mcp_call(server, tool, argsJSON) -> string
调用配置的 MCP server 工具。server 须在 ~/.mizar/mcp.json 里配置（stdio 命令或 HTTP URL）。
覆盖 db_query 白名单外的长尾能力（Redis/Kafka/MongoDB/ClickHouse 等）。
鉴权失败（HTTP 401/403、server 返回 isError、或 stderr 里出现授权提示）时，错误信息会带出
WWW-Authenticate / stderr 尾部等线索：此时**不要**反复重试、**不要**用浏览器自动化替用户登录，
直接把授权 URL 交给用户（或用 open_url 工具在默认浏览器打开）。
示例: mcp_call("redis", "get", json_encode({key: "foo"}))`},
	{Name: "hook_on", Brief: "注册生命周期回调", Full: `hook_on(event, callback) -> void
注册 Agent 生命周期挂载点回调。callback 签名 (ctxJSON: string) => string。
事件: RunStart/RunEnd/StepEnd/ToolPreprocess/ToolResult/ToolResultPostprocess/CompactionBefore/CompactionAfter/PlanUpdated/PlanExecuted/PlanRejected
ctxJSON 为事件上下文 JSON（含 task/tool/result 等字段），回调返回字符串被记录。
示例: hook_on("RunEnd", (ctx) => { db_query("sqlite3", "/d.db", "INSERT ..."); return "ok"; })`},

	// ---- 纯函数标准库 ----
	{Name: "time_now", Brief: "当前 UTC 时间 RFC3339", Full: `time_now() -> string
当前 UTC 时间，RFC3339Nano 格式（含纳秒）。
示例: time_now()  // "2026-08-14T12:00:00.123456789Z"`},
	{Name: "time_unix", Brief: "当前 Unix 秒", Full: `time_unix() -> number
当前 Unix 时间戳（秒）。
示例: time_unix()  // 1786668000`},
	{Name: "uuid", Brief: "生成 UUID v4", Full: `uuid() -> string
生成 UUID v4（crypto/rand，非伪随机）。
示例: uuid()  // "3f2a..."`},
	{Name: "base64_encode", Brief: "Base64 编码", Full: `base64_encode(s) -> string
标准 Base64 编码（含填充）。
示例: base64_encode("hello")  // "aGVsbG8="`},
	{Name: "base64_decode", Brief: "Base64 解码", Full: `base64_decode(s) -> string
标准 Base64 解码。非法输入抛错。
示例: base64_decode("aGVsbG8=")  // "hello"`},
	{Name: "hash_sha256", Brief: "SHA-256 十六进制摘要", Full: `hash_sha256(s) -> string
SHA-256 哈希，输出 hex 小写。
示例: hash_sha256("abc")  // "ba7816bf8f01cfea..."`},
	{Name: "path_join", Brief: "拼接路径", Full: `path_join(...parts) -> string
POSIX 路径拼接，自动处理分隔符。变参。
示例: path_join("/a", "b", "c.ts")  // "/a/b/c.ts"`},
	{Name: "path_base", Brief: "取文件名", Full: `path_base(p) -> string
返回路径最后一段（文件名）。
示例: path_base("/a/b/c.ts")  // "c.ts"`},
	{Name: "path_dir", Brief: "取目录名", Full: `path_dir(p) -> string
返回路径目录部分。
示例: path_dir("/a/b/c.ts")  // "/a/b"`},
	{Name: "url_parse", Brief: "解析 URL 返回 JSON", Full: `url_parse(u) -> string
解析 URL，返回 JSON {scheme,host,path,query,fragment,user}。
示例: url_parse("https://u@x.com:8080/api?q=1#top")`},
	{Name: "count_tokens", Brief: "估算文本 token 数", Full: `count_tokens(text) -> number
估算 token 数（CJK 按字符、其他按 4 字符/token）。与 Agent 压缩触发同口径。
估算用；精确值以 LLM API usage 为准。
示例: count_tokens("你好hello")  // 4`},

	// ---- WebSocket ----
	{Name: "ws_emit", Brief: "向 WS 客户端推送事件", Full: `ws_emit(event, dataJSON) -> void
向所有 WebSocket 客户端推送自定义事件（Server 模式）。
示例: ws_emit("plugin_update", json_encode({v: 1}))`},

	// ---- LSP ----
	{Name: "lsp_register_diagnostic", Brief: "注册 LSP 诊断提供者", Full: `lsp_register_diagnostic(name, fn) -> error
注册诊断提供者，fn(uri) => string（诊断 JSON）。
仅 LSP 相关插件使用。`},
	{Name: "lsp_register_completion", Brief: "注册 LSP 补全提供者", Full: `lsp_register_completion(name, fn) -> error
注册补全提供者，fn(uri, line, col) => 补全项 JSON。
仅 LSP 相关插件使用。`},

	// ---- TCP 网络 ----
	{Name: "tcp_listen", Brief: "启动 TCP 服务器", Full: `tcp_listen(addr, onAccept) -> serverID
启动 TCP 服务器。onAccept(connID, remoteAddr) 每接入一个连接回调一次。
connID 是服务端对这条连接的句柄，可用 tcp_send/tcp_onrecv/tcp_close 操作。
示例: tcp_listen(":9000", (id, addr) => tcp_onrecv(id, (data) => log(data)))`},
	{Name: "tcp_dial", Brief: "TCP 客户端连接", Full: `tcp_dial(addr) -> connID
建立 TCP 客户端连接，返回连接句柄。示例: tcp_dial("192.168.1.5:9000")`},
	{Name: "tcp_send", Brief: "TCP 发送数据", Full: `tcp_send(connID, data) -> void
向连接发送文本数据（不自动换行/分隔，协议自己定）。
错误（连接关闭）会抛异常，插件用 try/catch 处理。`},
	{Name: "tcp_onrecv", Brief: "注册 TCP 接收回调", Full: `tcp_onrecv(connID, cb) -> void
注册接收回调，cb(data) 每收到一段数据回调一次。
同一个连接只保留一个回调，重复注册会替换旧的。`},
	{Name: "tcp_close", Brief: "关闭 TCP 连接", Full: `tcp_close(connID) -> void
关闭连接。对已关闭的连接再次调用会抛异常（幂等由插件自己保证）。`},
	{Name: "tcp_stop", Brief: "停止 TCP 服务器", Full: `tcp_stop(serverID) -> void
停止监听并关闭 server 持有的所有连接。`},

	// ---- FTP 客户端 ----
	{Name: "ftp_connect", Brief: "FTP 登录", Full: `ftp_connect(host, port, user, pass) -> ftpID
FTP 客户端登录（仅客户端，不提供服务器）。超时 10s。`},
	{Name: "ftp_list", Brief: "FTP 列目录", Full: `ftp_list(ftpID, dir) -> string
列出远程目录，返回 JSON 数组（每项含 Name/Size/Type/Time 等字段）。`},
	{Name: "ftp_upload", Brief: "FTP 上传", Full: `ftp_upload(ftpID, localPath, remotePath) -> void
本地上传到远程（STOR）。`},
	{Name: "ftp_download", Brief: "FTP 下载", Full: `ftp_download(ftpID, remotePath, localPath) -> void
远程下载到本地（RETR）。`},
	{Name: "ftp_mkdir", Brief: "FTP 建目录", Full: `ftp_mkdir(ftpID, dir) -> void
远程创建目录。`},
	{Name: "ftp_rmdir", Brief: "FTP 删目录", Full: `ftp_rmdir(ftpID, dir) -> void
远程删除目录。`},
	{Name: "ftp_delete", Brief: "FTP 删文件", Full: `ftp_delete(ftpID, path) -> void
远程删除文件。`},
	{Name: "ftp_rename", Brief: "FTP 重命名", Full: `ftp_rename(ftpID, from, to) -> void
远程重命名文件/目录。`},
	{Name: "ftp_close", Brief: "FTP 登出关闭", Full: `ftp_close(ftpID) -> void
登出并关闭 FTP 连接。`},

	// ---- WebSocket 客户端 ----
	{Name: "ws_connect", Brief: "WS 客户端连接", Full: `ws_connect(url, headersJSON) -> connID
连接 WebSocket 服务器。headersJSON 形如 {"Authorization":"Bearer x"}（可空）。
示例: ws_connect("ws://x.com/sock", "{}")`},
	{Name: "ws_send", Brief: "WS 发送消息", Full: `ws_send(connID, data) -> void
向 WS 连接发送文本消息。`},
	{Name: "ws_onmessage", Brief: "WS 注册消息回调", Full: `ws_onmessage(connID, cb) -> void
注册接收回调，cb(data) 每收到一条消息回调一次。`},
	{Name: "ws_close", Brief: "WS 关闭连接", Full: `ws_close(connID) -> void
关闭 WS 连接。`},

	// ---- 浏览器驱动（CDP）----
	{Name: "browser_open", Brief: "启动/附加真实浏览器，返回会话 ID", Full: `browser_open(optsJSON) -> sessionID
用客户机**已有的** Chrome/Chromium/Edge/Brave（自动发现 PATH 与常见安装路径，
不下载内核；Firefox 走 WebDriver BiDi，与 CDP 不兼容，会明确报错），启动后新建标签页并返回会话 ID；后续 browser_* 命令都传这个 ID
（只有一个会话时可传 ""）。
optsJSON 字段（全部可选）:
  browser: auto|chrome|chromium|edge|brave|firefox   默认 auto（按上面的顺序探测）
  headless: bool（默认 true）
  executable: 自定义浏览器路径
  userDataDir: 用户数据目录（默认临时目录，会话关闭时删除）
  width/height: 视口尺寸（默认 1280x900）
  args: 追加参数（字符串或数组）
  attachPort: >0 时附加到已运行的浏览器（该端口需以 --remote-debugging-port=N 启动）
  timeoutMs: 启动等待上限（默认 30000）
示例: browser_open("{\"headless\":false}")
注意: 找不到浏览器时会返回明确提示，请让用户安装 Chrome/Chromium 或传 executable。`},
	{Name: "browser_goto", Brief: "导航到 URL 并等待页面就绪", Full: `browser_goto(id, url, timeoutMs) -> JSON {url,title,readyState}
导航并轮询 document.readyState，直到 complete/interactive 或超时（默认 20000ms）。`},
	{Name: "browser_eval", Brief: "在页面中执行 JS 并返回值", Full: `browser_eval(id, expr) -> JSON 值
执行 JS 表达式（returnByValue + awaitPromise），返回值的 JSON 文本。
页面抛异常时返回错误信息（含异常描述）。
示例: browser_eval(id, "document.title")
      browser_eval(id, "fetch('/api').then(r=>r.status)")`},
	{Name: "browser_click", Brief: "点击元素（CSS 选择器或 text=文字）", Full: `browser_click(id, selector) -> JSON {ok,tag,text}
selector 为 CSS 选择器；写成 "text=登录" 时按可见文本模糊匹配最短的可点击元素。
自动 scrollIntoView + click。`},
	{Name: "browser_type", Brief: "填写输入框（可选提交）", Full: `browser_type(id, selector, text, submit) -> JSON {ok,value}
设置 input/textarea/contenteditable 的值，触发 input/change 事件；
submit=true 时调用 form.requestSubmit()（无表单则派发 Enter 键）。
密码框返回值会打码。`},
	{Name: "browser_snapshot", Brief: "页面结构摘要（文本/链接/表单）", Full: `browser_snapshot(id, selector) -> JSON
返回 {url,title,text,links,fields,scrollHeight}；text 截断 8000 字，links/fields 各取前 80 个。
selector 为空时取 body，可传 CSS 选择器只看某块区域。给模型看页面首选此命令。`},
	{Name: "browser_html", Brief: "获取页面/元素 outerHTML", Full: `browser_html(id, selector) -> string
selector 为空返回整页 outerHTML，否则返回该元素 outerHTML。`},
	{Name: "browser_screenshot", Brief: "截图保存为 PNG", Full: `browser_screenshot(id, path, fullPage) -> JSON {path,bytes}
Page.captureScreenshot 存到本地 path（自动建父目录）。fullPage=true 截整页。`},
	{Name: "browser_tabs", Brief: "列出标签页", Full: `browser_tabs(id) -> JSON {active,tabs:[{id,title,url,active}]}`},
	{Name: "browser_new_tab", Brief: "新建标签页并切换", Full: `browser_new_tab(id, url) -> JSON {targetId,page}
新建标签页并把它设为当前操作页（后续 click/eval 作用于新页）。`},
	{Name: "browser_wait", Brief: "等待元素出现", Full: `browser_wait(id, selector, timeoutMs) -> JSON {found}
轮询 document.querySelector，直到出现或超时（默认 15000ms）。`},
	{Name: "browser_close", Brief: "关闭会话（标签页+浏览器）", Full: `browser_close(id) -> void
关闭标签页；若是本插件启动的浏览器进程则一并结束并清理临时 profile。
附加（attachPort）模式只关标签页，不动用户浏览器。`},

	// ---- 中文分词 ----
	{Name: "redact_text", Brief: "敏感信息脱敏：把文本里的 API key/令牌/私钥/密码替换成掩码", Full: `redact_text(text) -> string
redact_text_phone(text) -> string   // 额外脱敏手机号

何时用：插件工具结果里可能含密钥（命令行参数、配置片段、报错信息）时，
先过一遍再返回，避免明文进模型上下文 / 文件 / 日志。

覆盖：sk-/ghp_/AKIA/AQ./xoxb-/AIza/glpat- 等 26 类厂商前缀、api_key=/password=
这类键值对（保留键名只掩值）、PEM 私钥整段。掩码保留前 4 后 4 位便于排查。

示例: redact_text("key=sk-proj-AbCdEf0123456789GhIjKl")
      // "key=sk-p***GhIjKl"`},
	{Name: "seg_cut", Brief: "中文+英文分词，返回词列表", Full: `seg_cut(text) -> string[]
对中英文混排文本做精确+HMM分词，过滤标点/空白/空串，返回词列表。
英文按单词切分（小写），中文按词典切词。
示例: seg_cut("我爱Go语言") // ["我","爱","go","语言"]`},
	// ---- 记忆检索 ----
	{Name: "mem_tokenize", Brief: "记忆检索专用分词（CJK bigram + ASCII 整词）", Full: `mem_tokenize(text) -> string
按 memory 插件的分词规则切词并用空格拼接，供 memories.tokens 列使用。
规则: 先整体小写；CJK 输出 unigram，紧邻 CJK 再输出 bigram；连续 ASCII 字母/数字
长度>=2 输出整词，长度 1 且是 [a-z0-9] 也输出；去停用词、去重（保留首次顺序）。
纯 Go 实现，与 memory.ts 的 tokenize() 逐 token 一致。
示例: mem_tokenize("Go语言") // "go 语 语言 言"`},
	{Name: "mem_score", Brief: "批量计算记忆与查询的相似度", Full: `mem_score(query, docs) -> number[]
对一批记忆的 tokens 列批量打分，一次返回分数数组（与 docs 等长，取值 [0,1]）。
打分 = 覆盖率*0.75 + 精确度*0.25，token 按长度加权。空串/不命中记 0。
为什么存在: 2000 条记忆逐条在 JS 里打分实测 102ms/372k 分配，
批量下沉到 Go 后 10.8ms/4.2k 分配（9.4×）。
示例: mem_score("中文分词", ["中 中文 文 分 分词 词", "记 忆"]) // [0.85, 0]`},
	{Name: "seg_pos", Brief: "分词并标注词性（名词/动词/形容词等）", Full: `seg_pos(text) -> string
分词并返回带词性标注的 JSON 字符串: [{"text":"北京","pos":"ns","freq":34488},...]
pos 标注: n名词 / v动词 / a形容词 / ns地名 / t时间 / d副词 等（英文词可能为空）。
用途: 检索记忆时可按名词/动词/形容词等词性过滤关键词。
示例: const toks = JSON.parse(seg_pos("我爱北京"));
// toks -> [{"text":"我","pos":"r"},{"text":"爱","pos":"v"},{"text":"北京","pos":"ns"}]`},

	// ---- PC-use（Windows 桌面自动化）----
	{Name: "pc_list_windows", Brief: "枚举顶层窗口（标题/类名/PID/矩形）", Full: `pc_list_windows(argsJSON) -> string(JSON)
枚举当前可见顶层窗口。参数: {title?:string 子串过滤, class?:string 类名精确过滤, pid?:number}
返回: [{"hwnd":number,"title":string,"class":string,"pid":number,"x":number,"y":number,"w":number,"h":number,"visible":bool}]
示例: pc_list_windows('{"title":"记事本"}')
注意: 仅 Windows 构建可用；其他平台返回错误。`},
	{Name: "pc_list_controls", Brief: "枚举窗口的子控件（含类名/控件ID/矩形）", Full: `pc_list_controls(argsJSON) -> string(JSON)
用 EnumChildWindows 枚举后代控件（含各级子窗口）。参数: {hwnd:number 必填, title?:string, class?:string, max?:number 默认500}
返回: [{"hwnd":number,"title":string,"class":string,"id":number,"x":number,"y":number,"w":number,"h":number,"visible":bool,"enabled":bool}]
示例: const cs = JSON.parse(pc_list_controls('{"hwnd":123456}'))`},
	{Name: "pc_window_info", Brief: "查询窗口信息（省略 hwnd 则取前台窗口）", Full: `pc_window_info(argsJSON) -> string(JSON)
参数: {hwnd?:number} —— 0 或省略表示当前前台窗口。
返回: {"hwnd":number,"title":string,"class":string,"pid":number,"x":number,"y":number,"w":number,"h":number,"visible":bool,"foreground":bool}
示例: pc_window_info('{}')  // 当前前台窗口`},
	{Name: "pc_activate_window", Brief: "激活/前置指定窗口", Full: `pc_activate_window(argsJSON) -> string(JSON)
参数: {hwnd:number} —— ShowWindow(SW_RESTORE)+SetForegroundWindow，必要时 AttachThreadInput 兜底。
返回: {"ok":true}
示例: pc_activate_window('{"hwnd":123456}')`},
	{Name: "pc_click", Brief: "在屏幕坐标模拟鼠标点击", Full: `pc_click(argsJSON) -> string(JSON)
参数: {x:number,y:number,button?:"left"|"right"|"middle",doubleClick?:bool}
返回: {"ok":true}
示例: pc_click('{"x":100,"y":200,"button":"left"}')`},
	{Name: "pc_send_key", Brief: "发送按键或组合键（CTRL+A / ALT+F4 / ENTER）", Full: `pc_send_key(argsJSON) -> string(JSON)
参数: {key:string} 支持用 + 连接的修饰键：CTRL/ALT/SHIFT/WIN，主键可为 ENTER/ESC/TAB/方向键/F1-F12 或单个字符。
返回: {"ok":true}
示例: pc_send_key('{"key":"CTRL+A"}'); pc_send_key('{"key":"ALT+F4"}')`},
	{Name: "pc_type_text", Brief: "输入文本（支持中文，SendInput Unicode）", Full: `pc_type_text(argsJSON) -> string(JSON)
参数: {text:string} —— ASCII 走 keybd_event，非 ASCII 走 SendInput KEYEVENTF_UNICODE，支持中文。
返回: {"ok":true}
示例: pc_type_text('{"text":"你好 Mizar"}')`},
	{Name: "pc_screenshot", Brief: "屏幕截图并保存 PNG，返回文件与字节数", Full: `pc_screenshot(argsJSON) -> string(JSON)
参数: {path:string 必填, x?:number, y?:number, w?:number, h?:number}；w/h 省略=主屏全屏。
返回: {"path":string,"w":number,"h":number,"bytes":number}
示例: pc_screenshot('{"path":"C:/temp/shot.png"}')`},
	{Name: "pc_ocr", Brief: "OCR 识别图片/屏幕，返回文本与文字坐标", Full: `pc_ocr(argsJSON) -> string(JSON)
参数: {path?:string 省略则自动截图, x?:number,y?:number,w?:number,h?:number, language?:string 如 zh-Hans-CN, backend?:"windows"|"vlm"|"auto"}
返回: {"backend":string,"language":string,"text":string,"words":[{"text":string,"x":number,"y":number,"w":number,"h":number}]}
backend=auto（默认）先试 Windows 内置 OCR，失败/空结果时自动切 VLM（需配置多模态模型）。
示例: pc_ocr('{"backend":"auto"}')`},
	{Name: "pc_ocr_vlm", Brief: "用多模态大模型识别截图文字（OCR 兜底）", Full: `pc_ocr_vlm(argsJSON) -> string(JSON)
参数: {path?:string 省略则自动截图, prompt?:string}
返回: {"backend":"vlm","language":string,"text":string,"words":[{"text":string,"x":number,"y":number,"w":number,"h":number}]}
需要当前配置的模型支持图片输入；不支持时返回明确错误。
示例: pc_ocr_vlm('{"path":"C:/temp/shot.png"}')`},
	{Name: "pc_find_text", Brief: "在屏幕上找文字并返回坐标（用于点击定位）", Full: `pc_find_text(argsJSON) -> string(JSON)
参数: {text:string 必填, path?:string, backend?:"windows"|"vlm"|"auto", x?:number,y?:number,w?:number,h?:number}
返回: {"backend":string,"matches":[{"text":string,"x":number,"y":number,"w":number,"h":number}]}；坐标为命中文本的外接矩形。
找不到时 matches 为空数组——调用方不应在空结果上盲目点击。
示例: const m = JSON.parse(pc_find_text('{"text":"确定"}')); if (m.matches.length) pc_click(JSON.stringify({x:m.matches[0].x+m.matches[0].w/2,y:m.matches[0].y+m.matches[0].h/2}))`},
}

// hostDocIndex name -> HostDoc 查询索引（构建一次）。
var hostDocIndex = func() map[string]HostDoc {
	m := make(map[string]HostDoc, len(hostDocs))
	for _, d := range hostDocs {
		m[d.Name] = d
	}
	return m
}()

// HostDocGet 返回函数完整文档（doc_get 宿主函数）。
func HostDocGet(name string) (string, error) {
	d, ok := hostDocIndex[name]
	if !ok {
		return "", fmt.Errorf("doc_get: 未找到函数 %q", name)
	}
	return d.Full, nil
}

// HostDocNameList 返回宿主函数名清单（逗号分隔，一行）。
// 用于 system prompt：只列名字（体积极小、缓存友好），完整参数/示例让模型按需
// 用 doc_get(函数名) 查——避免把全部 brief（含签名+描述）塞进每个请求的 system。
func HostDocNameList() string {
	names := make([]string, 0, len(hostDocs))
	for _, d := range hostDocs {
		names = append(names, d.Name)
	}
	return strings.Join(names, ", ") + "\n"
}

// HostDocBriefs 返回精简清单（name + brief，自动生成插件开发提示词用）。
func HostDocBriefs() string {
	var sb strings.Builder
	for _, d := range hostDocs {
		sb.WriteString("- ")
		sb.WriteString(d.Name)
		sb.WriteString("(")
		sb.WriteString(signatureOf(d.Full))
		sb.WriteString(") — ")
		sb.WriteString(d.Brief)
		sb.WriteString("\n")
	}
	sb.WriteString("- 写插件前如需某函数的完整参数/返回值/示例，用 doc_get(函数名) 查询完整文档（避免猜参数）\n")
	return sb.String()
}

// signatureOf 从 Full 文档首行提取参数签名（如 `http_post(url, body)`）。
// 宿主函数清单带签名后，模型写插件时不会凭直觉猜参数（此前 http_post 被误传第 3 个
// headers 参数导致 401——清单只有名称+一句话描述，参数只能靠猜）。
func signatureOf(full string) string {
	// Full 首行形如 `http_post(url, body) -> string`，取 -> 之前的参数部分
	if i := strings.Index(full, "("); i >= 0 {
		if j := strings.Index(full[i:], ")"); j >= 0 {
			return full[i+1 : i+j]
		}
	}
	return "..."
}

// HostDocList 返回全部文档条目（生成命令统计用）。
func HostDocList() []HostDoc {
	return hostDocs
}
