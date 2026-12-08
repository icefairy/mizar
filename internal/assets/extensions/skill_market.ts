// skill_market.ts — 云技能市场接入（SkillHub，公开免鉴权；搜索 / 详情 / 安装）
//
// 数据源：https://api.skillhub.cn（公开技能市场，无需登录）
//   搜索   GET /api/v1/search?q=&limit=
//   热门   GET /api/skills?page=&pageSize=&sortBy=downloads&order=desc
//   详情   GET /api/v1/skills/<slug>
//   清单   GET /api/v1/skills/<slug>/files
//   单文件 GET /api/v1/skills/<slug>/file?path=SKILL.md  （302 跳 COS，http_request 自动跟随）
//
// 落地：~/.mizar/skills/<name>/ ，mizar 技能目录自动发现，装完即用。
//
// 网络统一走宿主 http_request（Go 原生 HTTP，自动跟随 302、无 fork 开销）；
// 文件落地统一走 fs_write（宿主自动建父目录），全程不依赖系统 shell，
// Windows（PowerShell 宿主）与 Linux 行为一致。

declare const fs_write: (path: string, content: string) => void;
declare const fs_read: (path: string) => string;
declare const shell_exec: (cmd: string) => string;
declare const http_request: (method: string, url: string, body: string, headersJSON: string) => string;
declare const env: (name: string) => string;

const SKILLHUB = "https://api.skillhub.cn";

/** 家目录：优先 MIZAR_HOME/HOME/USERPROFILE，不硬编码 /root。
 *  宿主 env() 已对 HOME 做 USERPROFILE/UserHomeDir 兜底，这里再保一层，
 *  确保 Windows 上不会把 ~/.mizar 解析到 <当前盘>:\root。 */
function homeDir(): string {
  let h = "";
  try { h = env("MIZAR_HOME") || env("HOME") || env("USERPROFILE") || ""; } catch (e) { h = ""; }
  return h || ".";
}
const MIZAR_DIR = homeDir().replace(/\/+$/, "") + "/.mizar";
const SKILLS_DIR = MIZAR_DIR + "/skills";
const STATE_DIR = MIZAR_DIR + "/skill-market";
const LAST_SEARCH = STATE_DIR + "/last-search.json";

// 跨平台约束（Windows 实测教训）：
//   mkdir -p / stat -c / cat 都是 POSIX 语法，在 Windows 宿主（PowerShell/cmd）
//   上必失败并抛 GoError，曾导致 /market 直接报 "exit status 1"。
//   现在：目录由宿主 fs_write 自动 MkdirAll（含 references/ 等子目录）、
//   文件大小用 fs_read、读缓存用 fs_read；只有二进制下载才用 curl
//   （显式 curl.exe 优先，双引号参数，失败回退 http_request）。

function fileSize(p: string): number {
  try {
    const b = String(fs_read(p) || "");
    return b.length;
  } catch (e) {
    return -1;
  }
}

function httpGet(url: string): string {
  try {
    return String(http_request("GET", url, "", ""));
  } catch (e) {
    return "";
  }
}

function getJSON(url: string): any {
  const t = httpGet(url);
  if (!t) return null;
  try { return JSON.parse(t); } catch (e) { return null; }
}

function buildQuery(params: any): string {
  const parts: string[] = [];
  const keys = Object.keys(params);
  for (let i = 0; i < keys.length; i++) {
    const v = params[keys[i]];
    if (v === undefined || v === null || v === "") continue;
    parts.push(keys[i] + "=" + encodeURIComponent(String(v)));
  }
  return parts.length ? "?" + parts.join("&") : "";
}

/** 二进制文件下载：文本走 http_request（Go 原生 HTTP，安全），
 *  二进制必须走 curl —— 宿主 http_request 返回 Go 字符串，非 UTF-8 字节
 *  在 JS 侧会被替换损坏。命令用双引号且直接调 curl.exe/curl：
 *  Windows PowerShell 5.1 的 curl 是 Invoke-WebRequest 别名，必须用 curl.exe。 */
function curlDownload(target: string, url: string): boolean {
  const dq = (v: string) => '"' + String(v).replace(/"/g, '\\"') + '"';
  const tail = " -sS -f -L --max-time 60 -o " + dq(target) + " " + dq(url);
  const names = ["curl.exe", "curl"];
  for (let i = 0; i < names.length; i++) {
    try {
      shell_exec(names[i] + tail);
    } catch (e) { /* 该 shell 下不可用，换下一个 */ }
    if (fileSize(target) > 0) return true;
  }
  return false;
}

/** 取文件落盘。返回是否成功。 */
function fetchTo(target: string, url: string): boolean {
  const binary = /\.(png|jpe?g|gif|webp|ico|zip|gz|pdf|woff2?|ttf|mp4|mp3|wasm|bin)$/i.test(target);
  if (binary) {
    try {
      if (curlDownload(target, url)) return true;
    } catch (e) { /* 回退到 http_request */ }
  }
  try {
    const body = httpGet(url);
    if (!body) return false;
    fs_write(target, body);
  } catch (e) {
    return false;
  }
  return fileSize(target) > 0;
}

/** slug 校验：允许 name 或 @ns/name，禁止 .. 与非法字符 */
function safeSlug(s: string): string {
  if (!s) return "";
  const v = String(s).trim();
  if (v.indexOf("..") >= 0) return "";
  if (!/^@?[A-Za-z0-9_.\-]+(\/[A-Za-z0-9_.\-]+)?$/.test(v)) return "";
  return v;
}

/** 本地目录名：@ns/name → ns-name */
function localName(slug: string): string {
  return slug.replace(/^@/, "").replace(/\//g, "-").toLowerCase();
}

/** 兼容 {"args": "{...}"} 与直接参数两种调用形态 */
function parseArgs(args: string): any {
  let p: any = {};
  try { p = JSON.parse(args || "{}"); } catch (e) { p = {}; }
  if (p && typeof p.args === "string") {
    try { p = JSON.parse(p.args); } catch (e2) { /* 保持原样 */ }
  }
  return p || {};
}

/** 搜索云技能市场（免鉴权）。空 q 时按下载量列热门。参数: {q?, category?, page?, pageSize?, sort?} */
export function tool_market_skill_search(args: string): string {
  const p = parseArgs(args);
  const limit = Math.min(parseInt(p.pageSize || p.limit || 10, 10) || 10, 50);
  if (p.q) {
    const data = getJSON(SKILLHUB + "/api/v1/search" + buildQuery({ q: p.q, limit: limit }));
    if (!data || !data.results) return "搜索失败（网络或接口变更）";
    const rows = data.results;
    const out: string[] = ["搜索「" + p.q + "」共 " + rows.length + " 条："];
    for (let i = 0; i < rows.length; i++) {
      const r = rows[i];
      const ns = r.namespace ? r.namespace.canonicalName : "";
      out.push((i + 1) + ". " + (r.displayName || r.name || r.slug) +
        "  [slug=" + r.slug + (ns ? "  ns=" + ns : "") + "]  下载 " + (r.downloads || 0) +
        "  分类 " + (r.category || "-") + "\n   " + String(r.description || "").slice(0, 100));
    }
    out.push("\n安装：market_skill_install {\"slug\":\"<slug>\"}");
    return out.join("\n");
  }
  const data = getJSON(SKILLHUB + "/api/skills" + buildQuery({
    page: p.page || 1, pageSize: limit, category: p.category, sortBy: p.sort || "downloads", order: "desc",
  }));
  if (!data || !data.data || !data.data.skills) return "拉取技能列表失败";
  const rows = data.data.skills;
  const out: string[] = ["热门技能（第 " + (p.page || 1) + " 页, " + rows.length + " 条）："];
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    const slug = r.slug || (r.namespace ? r.namespace.publicSlug : "");
    out.push((i + 1) + ". " + (r.displayName || r.name || slug) + "  [slug=" + slug + "]  下载 " + (r.downloads || 0) +
      "\n   " + String(r.description || "").slice(0, 100));
  }
  return out.join("\n");
}

/** 查看云技能详情（版本/安全报告/文件清单/定价）。参数: {slug} */
export function tool_market_skill_show(args: string): string {
  const p = parseArgs(args);
  const slug = safeSlug(p.slug);
  if (!slug) return "slug 非法";
  const d = getJSON(SKILLHUB + "/api/v1/skills/" + slug);
  if (!d) return "获取详情失败";
  const files = getJSON(SKILLHUB + "/api/v1/skills/" + slug + "/files");
  const sec = d.securityReports || {};
  const secKeys = Object.keys(sec);
  const secTxt = secKeys.map((k) => k + ":" + (sec[k].status || "?")).join(" ");
  const lines: string[] = [
    "名称: " + (d.displayName || d.name || slug),
    "命名空间: " + (d.namespace ? d.namespace.canonicalName : "-"),
    "版本: " + (d.latestVersion ? d.latestVersion.version : "-"),
    "下载: " + (d.downloads || 0) + "  安装: " + (d.installs || 0),
    "分类: " + (d.category || "-"),
    "安全: " + (secTxt || "-"),
    "描述: " + String(d.description || "").slice(0, 300),
  ];
  if (d.channelPricing) lines.push("定价: " + JSON.stringify(d.channelPricing) + "（付费技能，仅自用）");
  if (files && files.files) {
    lines.push("文件(" + files.files.length + "): " + files.files.map((f: any) => f.path).join(", "));
  }
  return lines.join("\n");
}

/** 安装云技能到 ~/.mizar/skills/<name>/（含 assets/references 等子目录）。参数: {slug, dir?, force?} */
export function tool_market_skill_install(args: string): string {
  const p = parseArgs(args);
  const slug = safeSlug(p.slug);
  if (!slug) return "slug 非法（示例：ppt 或 @ns/skill）";
  const name = p.dir ? String(p.dir).replace(/[^A-Za-z0-9_\-]/g, "") : localName(slug);
  if (!name) return "目标目录名非法";
  const dest = SKILLS_DIR + "/" + name;
  if (!p.force && fileSize(dest + "/SKILL.md") > 0) return "已存在: " + dest + "（加 force:true 覆盖）";
  const list = getJSON(SKILLHUB + "/api/v1/skills/" + slug + "/files");
  if (!list || !list.files || !list.files.length) return "拿不到文件清单: " + slug;
  const ok: string[] = [];
  const bad: string[] = [];
  for (let i = 0; i < list.files.length; i++) {
    const rel = String(list.files[i].path || "");
    if (!rel || rel.indexOf("..") >= 0 || rel.charAt(0) === "/") { bad.push(rel + "(路径非法)"); continue; }
    const target = dest + "/" + rel;
    const url = SKILLHUB + "/api/v1/skills/" + slug + "/file?path=" + encodeURIComponent(rel);
    let done = false;
    try { done = fetchTo(target, url); } catch (e) { done = false; }
    if (done) ok.push(rel + " (" + fileSize(target) + "B)"); else bad.push(rel);
  }
  const head: string[] = ["已安装技能 → " + dest + "（来源: SkillHub）"];
  if (fileSize(dest + "/SKILL.md") <= 0) head.push("⚠ 缺少 SKILL.md，mizar 不会发现该技能");
  head.push("成功 " + ok.length + " 个: " + ok.join(", "));
  if (bad.length) head.push("失败: " + bad.join(", "));
  head.push("（技能目录自动发现，无需重启）");
  return head.join("\n");
}

// ============ 斜杠命令 /market（TUI 交互式搜索 → 编号选择 → 安装） ============
//
// 为什么用「两步式编号选择」而不是 TUI 弹窗选择器：
// TUI 的 ↑↓ 选择器目前是 /model 专用（硬编码在 modelPicker），做成通用组件要改
// 主程序渲染管线；插件侧无法弹出。编号方式的交互成本只有「多敲一个数字」，
// 却零侵入、纯增量，符合最小改动。若日后需要 ↑↓，再在 TUI 侧通用化 picker。

/** 统一取搜索结果行（关键词或热门） */
function searchRows(q: string, limit: number): any[] {
  if (q) {
    const d = getJSON(SKILLHUB + "/api/v1/search" + buildQuery({ q: q, limit: limit }));
    return d && d.results ? d.results : [];
  }
  const d = getJSON(SKILLHUB + "/api/skills" + buildQuery({ page: 1, pageSize: limit, sortBy: "downloads", order: "desc" }));
  return d && d.data && d.data.skills ? d.data.skills : [];
}

function rowSlug(r: any): string {
  return r.slug || (r.namespace ? r.namespace.publicSlug : "");
}

/** 行 → 编号清单文本，同时把 slug 序列写进缓存供 /market install <编号> 使用 */
function saveAndFormatRows(rows: any[], title: string): string {
  const cache: any[] = [];
  const out: string[] = [title];
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    const slug = rowSlug(r);
    const ns = r.namespace ? r.namespace.canonicalName : "";
    cache.push({ n: i + 1, slug: slug, ns: ns, name: r.displayName || r.name || slug });
    out.push("  [" + (i + 1) + "] " + (r.displayName || r.name || slug) +
      "   下载 " + (r.downloads || 0) + (r.category ? "   分类 " + r.category : "") +
      "\n      " + String(r.description || "").slice(0, 110));
  }
  try {
    fs_write(LAST_SEARCH, JSON.stringify({ ts: Date.now(), rows: cache }));
  } catch (e) {
    out.push("（搜索结果缓存写入失败，/market install <编号> 将不可用，可直接用 slug）");
  }
  out.push("");
  out.push("安装：/market install <编号>   例：/market install 2");
  out.push("看详情：/market show <编号>");
  return out.join("\n");
}

function loadCache(): any[] {
  try {
    const j = JSON.parse(String(fs_read(LAST_SEARCH) || ""));
    return j && j.rows ? j.rows : [];
  } catch (e) {
    return [];
  }
}

/** 把「编号 | slug | @ns/slug」解析成 slug */
function resolveTarget(tok: string): string {
  if (!tok) return "";
  if (/^\d+$/.test(tok)) {
    const rows = loadCache();
    const hit = rows.filter((r: any) => r.n === parseInt(tok, 10));
    return hit.length ? hit[0].slug : "";
  }
  return safeSlug(tok);
}

/**
 * /market —— 云技能市场（搜索 / 详情 / 安装，支持一次装多个）。
 * 参数: [关键词] | hot | show <编号|slug> | install <目标...> [--dir 目录名]
 * 多目标写法: install 1 2 3 或 install 1,2,3
 * @timeout 300s
 * @ack 正在访问技能市场…
 */
export function command_market(args: string): string {
  const raw = String(args || "").trim();
  if (!raw) {
    return [
      "云技能市场（SkillHub）",
      "  /market <关键词>              搜索技能（结果带编号）",
      "  /market hot                   按下载量列热门",
      "  /market show <编号|slug>      查看详情",
      "  /market install <目标...>      安装到 ~/.mizar/skills/（装完即被技能系统发现）",
      "        目标可多个：/market install 1 2 3  或  /market install 1,2,3",
      "        自定义目录名（仅单个）：/market install 1 --dir my-skill",
      "",
      "例：/market ppt  →  /market install 1 2",
    ].join("\n");
  }
  const parts = raw.split(/\s+/);
  const sub = parts[0].toLowerCase();

  if (sub === "hot") {
    const rows = searchRows("", 20);
    if (!rows.length) return "拉取热门失败（检查网络）";
    return saveAndFormatRows(rows, "热门技能（按下载量，前 20）：");
  }

  if (sub === "show") {
    const slug = resolveTarget(parts[1] || "");
    if (!slug) return "请给编号或 slug，例如 /market show 1";
    return tool_market_skill_show(JSON.stringify({ slug: slug }));
  }

  if (sub === "install") {
    // 目标可多个：install 1 2 3 ｜ install 1,2,3
    // 目录名用 --dir <名>（仅单目标时有效；兼容旧写法 install 1 <目录名>）
    let toks: string[] = [];
    for (let i = 1; i < parts.length; i++) {
      const seg = parts[i].split(",");
      for (let j = 0; j < seg.length; j++) {
        const t = seg[j].trim();
        if (t) toks.push(t);
      }
    }
    let dir = "";
    const cleaned: string[] = [];
    for (let i = 0; i < toks.length; i++) {
      if (toks[i] === "--dir" && i + 1 < toks.length) { dir = toks[i + 1]; i++; continue; }
      if (toks[i].indexOf("--dir=") === 0) { dir = toks[i].slice(6); continue; }
      cleaned.push(toks[i]);
    }
    // 旧写法兼容：install 1 myname —— 首项是纯编号编号且共两项时，第二项当目录名
    if (!dir && cleaned.length === 2 && /^\d+$/.test(cleaned[0])) {
      const secondIsRef = resolveTarget(cleaned[1]) !== "";
      if (!secondIsRef) { dir = cleaned[1]; cleaned.length = 1; }
    }
    if (!cleaned.length) return "请给编号或 slug，例如 /market install 1 或 /market install 1 2 3";
    if (dir && cleaned.length > 1) return "--dir 只适用于单个目标；多个目标请分两批安装";

    const out: string[] = [];
    let ok = 0;
    const failed: string[] = [];
    for (let i = 0; i < cleaned.length; i++) {
      const tok = cleaned[i];
      const slug = resolveTarget(tok);
      if (!slug) { failed.push(tok + "（未找到对应技能，先搜索一次）"); continue; }
      const p: any = { slug: slug };
      if (dir) p.dir = dir.replace(/[^A-Za-z0-9_\-]/g, "");
      const r = tool_market_skill_install(JSON.stringify(p));
      if (r.indexOf("已安装技能") === 0) ok++; else failed.push(tok + " → " + r);
      out.push("[" + (i + 1) + "/" + cleaned.length + "] " + r);
    }
    if (cleaned.length > 1) {
      const head = ["批量安装完成：成功 " + ok + " 个，失败 " + failed.length + " 个"];
      if (failed.length) head.push("失败明细：\n  " + failed.join("\n  "));
      return head.join("\n") + "\n\n" + out.join("\n\n");
    }
    return out.join("\n");
  }

  // 其余一律当关键词搜索
  const rows = searchRows(raw, 15);
  if (!rows.length) return "没搜到「" + raw + "」相关技能";
  return saveAndFormatRows(rows, "搜索「" + raw + "」共 " + rows.length + " 条：");
}
