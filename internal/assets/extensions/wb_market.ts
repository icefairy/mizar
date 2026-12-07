// wb_market.ts — WorkBuddy 市场接入（专家市场 + SkillHub 技能市场）
//
// 数据源（均免鉴权，实测 200）：
//   专家：https://acc-1258344699.cos.accelerate.myqcloud.com/workbuddy/expert-marketplace/
//   技能：https://api.skillhub.cn （镜像 https://lightmake.site）
//
// 落地目录：
//   技能 → ~/.mizar/skills/<name>/              （mizar 自动发现，即装即用）
//   专家 → ~/.mizar/skills/expert-<id>/SKILL.md （persona + 该专家 Skills + 头像）
//   缓存 → ~/.mizar/wb-market/expert_center.json（24h TTL，refresh:true 强制刷新）
//
// 网络统一走宿主 http_request（Go 原生 HTTP，自动跟随 302，无 fork 开销）；
// 仅二进制文件（png/jpg/zip/pdf...）回退 curl，避免字符串通道损坏字节。

declare const shell_exec: (cmd: string) => string;
declare const fs_read: (path: string) => string;
declare const fs_write: (path: string, content: string) => void;
declare const http_request: (method: string, url: string, body: string, headersJSON: string) => string;
declare const env: (name: string) => string;

const COS = "https://acc-1258344699.cos.accelerate.myqcloud.com/workbuddy/expert-marketplace";
const SKILLHUB = "https://api.skillhub.cn";

/** 家目录：优先 MIZAR_HOME/HOME，不硬编码 /root */
function homeDir(): string {
  let h = "";
  try { h = env("MIZAR_HOME") || env("HOME") || ""; } catch (e) { h = ""; }
  return h || "/root";
}
const MIZAR_DIR = homeDir().replace(/\/+$/, "") + "/.mizar";
const SKILLS_DIR = MIZAR_DIR + "/skills";
const CACHE_DIR = MIZAR_DIR + "/wb-market";
const EXPERT_CACHE = CACHE_DIR + "/expert_center.json";
const CACHE_TTL_SEC = 24 * 3600;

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

/** GET 文本；失败返回 "" */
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

/** 取文件内容：文本走 http_request，二进制用 curl 直落盘。返回是否成功 */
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

function safeSlug(s: string): string {
  if (!s) return "";
  const v = String(s).trim();
  if (v.indexOf("..") >= 0) return "";
  if (!/^@?[A-Za-z0-9_.\-]+(\/[A-Za-z0-9_.\-]+)?$/.test(v)) return "";
  return v;
}

function localName(slug: string): string {
  return slug.replace(/^@/, "").replace(/\//g, "-").toLowerCase();
}

function pickZh(o: any): string {
  if (!o) return "";
  if (typeof o === "string") return o;
  return o.zh || o.en || "";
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

// ============ 技能市场 ============

/** 搜索云技能市场 SkillHub（免鉴权）。空 q 时按下载量列热门。参数: {q?, category?, page?, pageSize?, sort?} */
export function tool_wb_skill_search(args: string): string {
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
    out.push("\n安装：wb_skill_install {\"slug\":\"<slug>\"}");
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
export function tool_wb_skill_show(args: string): string {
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

/** 安装云技能到本地 ~/.mizar/skills/<name>/（含 assets/references 等子目录）。参数: {slug, dir?, force?} */
export function tool_wb_skill_install(args: string): string {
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
  const head: string[] = ["已安装技能 → " + dest];
  if (fileSize(dest + "/SKILL.md") <= 0) head.push("⚠ 缺少 SKILL.md，mizar 不会发现该技能");
  head.push("成功 " + ok.length + " 个: " + ok.join(", "));
  if (bad.length) head.push("失败: " + bad.join(", "));
  head.push("（技能目录自动发现，无需重启）");
  return head.join("\n");
}

// ============ 专家市场 ============

function loadExperts(force: boolean): any {
  if (!force) {
    const age = parseInt(sh("test -f " + q1(EXPERT_CACHE) + " && echo $(( $(date +%s) - $(stat -c %Y " + q1(EXPERT_CACHE) + ") )) || echo -1").trim(), 10);
    if (!isNaN(age) && age >= 0 && age < CACHE_TTL_SEC) {
      try {
        const j = JSON.parse(String(fs_read(EXPERT_CACHE) || ""));
        if (j && j.experts) return j;
      } catch (e) { /* 落到重新下载 */ }
    }
  }
  const t = httpGet(COS + "/expert_center.json");
  let j: any = null;
  try { j = JSON.parse(t); } catch (e) { j = null; }
  if (!j || !j.experts) return null;
  mkdirp(CACHE_DIR);
  fs_write(EXPERT_CACHE, t);
  return j;
}

/** 列出/搜索 WorkBuddy 专家（429 个，清单缓存 24h）。参数: {q?, type?=agent|team, category?, limit?, refresh?} */
export function tool_wb_expert_list(args: string): string {
  const p = parseArgs(args);
  const j = loadExperts(!!p.refresh);
  if (!j) return "拉取专家清单失败";
  const limit = Math.min(parseInt(p.limit || 20, 10) || 20, 100);
  const q = String(p.q || "").toLowerCase();
  const all = j.experts || [];
  let nAgent = 0;
  let nTeam = 0;
  for (let i = 0; i < all.length; i++) { if (all[i].expertType === "agent") nAgent++; else nTeam++; }
  const rows: any[] = [];
  for (let i = 0; i < all.length && rows.length < limit; i++) {
    const e = all[i];
    if (p.type && e.expertType !== p.type) continue;
    if (p.category && e.categoryId !== p.category) continue;
    if (q) {
      const hay = [pickZh(e.displayName), e.displayName ? e.displayName.en : "",
        pickZh(e.profession), e.id, e.plugin, (e.tags || []).map(pickZh).join(" ")].join(" ").toLowerCase();
      if (hay.indexOf(q) < 0) continue;
    }
    rows.push(e);
  }
  const lines: string[] = ["专家清单 v" + (j.version || "?") + " 更新于 " + (j.lastUpdated || "?") +
    "，共 " + all.length + " 个（agent " + nAgent + " / team " + nTeam + "）"];
  if (q || p.type || p.category) lines[0] += "；命中 " + rows.length + " 个";
  for (let i = 0; i < rows.length; i++) {
    const e = rows[i];
    lines.push((i + 1) + ". " + pickZh(e.displayName) + "（" + pickZh(e.profession) + "）  id=" + e.id +
      "  类型=" + e.expertType + "  分类=" + e.categoryId);
  }
  lines.push("\n安装：wb_expert_install {\"id\":\"<id>\"}");
  return lines.join("\n");
}

/** 下载专家包（persona prompt + 该专家 Skills + 头像）到 ~/.mizar/skills/expert-<id>/。参数: {id, force?, skills?} */
export function tool_wb_expert_install(args: string): string {
  const p = parseArgs(args);
  const id = String(p.id || "").trim();
  if (!/^[A-Za-z0-9_\-]+$/.test(id)) return "id 非法";
  const j = loadExperts(false);
  if (!j) return "拉取专家清单失败";
  let e: any = null;
  const all = j.experts || [];
  for (let i = 0; i < all.length; i++) { if (all[i].id === id) { e = all[i]; break; } }
  if (!e) return "未找到专家 id=" + id;
  if (!/^[A-Za-z0-9_\-]+$/.test(e.plugin || "")) return "该专家 plugin 名异常，跳过";

  const dest = SKILLS_DIR + "/expert-" + id.toLowerCase();
  if (!p.force && fileSize(dest + "/SKILL.md") > 0) return "已存在: " + dest + "（加 force:true 覆盖）";
  mkdirp(dest);

  const base = COS + "/plugins/" + e.plugin;
  const lines: string[] = ["专家: " + pickZh(e.displayName) + "（" + pickZh(e.profession) + "） → " + dest];

  fetchTo(dest + "/plugin.json", base + "/.codebuddy-plugin/plugin.json");
  let meta: any = null;
  try { meta = JSON.parse(String(fs_read(dest + "/plugin.json") || "")); } catch (err) { meta = null; }

  let promptPath = e.promptFile || "";
  if (!promptPath && meta && meta.agents && meta.agents.length) promptPath = meta.agents[0];
  if (promptPath) {
    // promptFile 形如 "/plugins/<plugin>/agents/x.md"，剥掉 COS 根前缀 → 相对插件目录
    let rel = String(promptPath).replace(/^\.?\//, "");
    const pre = "plugins/" + e.plugin + "/";
    if (rel.indexOf(pre) === 0) rel = rel.slice(pre.length);
    if (rel.indexOf("..") < 0 && fetchTo(dest + "/agent.md", base + "/" + rel)) {
      const md = String(fs_read(dest + "/agent.md") || "");
      if (md.length > 50) {
        fs_write(dest + "/SKILL.md", md);
        lines.push("· persona → SKILL.md (" + md.length + " 字节)");
      } else lines.push("· persona 内容异常: " + rel);
    } else lines.push("· persona 下载失败: " + rel);
  } else lines.push("· 无 promptFile，跳过 persona");

  if (p.skills !== false && meta && meta.skills && meta.skills.length) {
    for (let i = 0; i < meta.skills.length; i++) {
      const raw = String(meta.skills[i]).replace(/^\.?\//, "");
      if (raw.indexOf("..") >= 0) continue;
      const dir = raw.replace(/\/SKILL\.md$/, "");
      const short = dir.split("/").pop();
      const target = dest + "/skills/" + short;
      mkdirp(target);
      if (fetchTo(target + "/SKILL.md", base + "/" + raw)) lines.push("· skill " + short + " (" + fileSize(target + "/SKILL.md") + "B)");
    }
  }

  const avatar = String(e.avatar || (meta && meta.avatar) || "").replace(/^\.?\//, "");
  if (avatar && avatar.indexOf("..") < 0) {
    if (!fetchTo(dest + "/avatar.png", base + "/" + avatar)) fetchTo(dest + "/avatar.png", COS + "/" + avatar);
  }

  if (fileSize(dest + "/SKILL.md") <= 0) {
    lines.push("⚠ 没有 SKILL.md，技能系统不会加载该专家；可手工把 agent.md 内容补成 frontmatter 格式");
  } else {
    lines.push("已落地，mizar 技能目录自动发现，无需重启。");
  }
  return lines.join("\n");
}
