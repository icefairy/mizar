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
// 仅二进制文件（png/jpg/zip/pdf...）回退 curl，避免字符串通道损坏字节。

declare const shell_exec: (cmd: string) => string;
declare const fs_write: (path: string, content: string) => void;
declare const http_request: (method: string, url: string, body: string, headersJSON: string) => string;
declare const env: (name: string) => string;

const SKILLHUB = "https://api.skillhub.cn";

/** 家目录：优先 MIZAR_HOME/HOME，不硬编码 /root */
function homeDir(): string {
  let h = "";
  try { h = env("MIZAR_HOME") || env("HOME") || ""; } catch (e) { h = ""; }
  return h || "/root";
}
const SKILLS_DIR = homeDir().replace(/\/+$/, "") + "/.mizar/skills";

function q1(s: string): string {
  return "'" + String(s).replace(/'/g, "'\\''") + "'";
}

function sh(cmd: string): string {
  return String(shell_exec(cmd + " 2>&1; true"));
}

function mkdirp(p: string): void {
  sh("mkdir -p " + q1(p));
}

function fileSize(p: string): number {
  const n = parseInt(sh("stat -c %s " + q1(p)).trim(), 10);
  return isNaN(n) ? -1 : n;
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

/** 取文件落盘：文本走 http_request，二进制用 curl。返回是否成功 */
function fetchTo(target: string, url: string): boolean {
  const binary = /\.(png|jpe?g|gif|webp|ico|zip|gz|pdf|woff2?|ttf|mp4|mp3|wasm)$/i.test(target);
  if (binary) {
    sh("curl -sS -f -L --max-time 60 -o " + q1(target) + " " + q1(url));
  } else {
    const body = httpGet(url);
    if (!body) return false;
    fs_write(target, body);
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
  mkdirp(dest);
  const ok: string[] = [];
  const bad: string[] = [];
  for (let i = 0; i < list.files.length; i++) {
    const rel = String(list.files[i].path || "");
    if (!rel || rel.indexOf("..") >= 0 || rel.charAt(0) === "/") { bad.push(rel + "(路径非法)"); continue; }
    const target = dest + "/" + rel;
    const parent = target.substring(0, target.lastIndexOf("/"));
    if (parent) mkdirp(parent);
    const url = SKILLHUB + "/api/v1/skills/" + slug + "/file?path=" + encodeURIComponent(rel);
    if (fetchTo(target, url)) ok.push(rel + " (" + fileSize(target) + "B)"); else bad.push(rel);
  }
  const head: string[] = ["已安装技能 → " + dest + "（来源: SkillHub）"];
  if (fileSize(dest + "/SKILL.md") <= 0) head.push("⚠ 缺少 SKILL.md，mizar 不会发现该技能");
  head.push("成功 " + ok.length + " 个: " + ok.join(", "));
  if (bad.length) head.push("失败: " + bad.join(", "));
  head.push("（技能目录自动发现，无需重启）");
  return head.join("\n");
}
