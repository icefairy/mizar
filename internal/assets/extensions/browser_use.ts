// browser_use.ts — 真实浏览器自动化插件（内置通用版）
/**
 * 驱动客户机**已有的**浏览器（Chrome/Chromium/Edge/Brave/Firefox，自动发现，不下载内核）
 * 完成打开网页、点击、填表、读页面、截图等任务。何时用：需要访问真实网页、登录后操作、
 * 抓取 JS 渲染的页面、需要视觉验证 UI 时；纯静态抓取优先用 http_get。
 * 参数: {action: string, ...}，action 见下：
 *   open      {headless?, browser?, executable?, width?, height?, attachPort?} 启动浏览器（首次必须）
 *   goto      {url}                      打开网址并等待加载完成
 *   snapshot  {selector?}                页面摘要（url/标题/正文/链接/表单），看页面首选
 *   text      {selector?}                只要正文文本
 *   click     {selector}                 点击，CSS 选择器或 "text=按钮文字"
 *   type      {selector, text, submit?}  填写输入框，submit=true 回车/提交
 *   eval      {expr}                     执行任意 JS 并返回值（可用 await）
 *   html      {selector?}                取 outerHTML
 *   screenshot{path, fullPage?}          截图存 PNG，返回路径
 *   wait      {selector, timeoutMs?}     等待元素出现
 *   tabs      {}                         列出标签页
 *   new_tab   {url}                      新建标签页并切换
 *   close     {}                         关闭浏览器
 * 会话由插件自动保存，正常无需传 sessionId。
 */
declare const browser_open: (optsJSON: string) => string;
declare const browser_goto: (id: string, url: string, timeoutMs: number) => string;
declare const browser_eval: (id: string, expr: string) => string;
declare const browser_click: (id: string, selector: string) => string;
declare const browser_type: (id: string, selector: string, text: string, submit: boolean) => string;
declare const browser_snapshot: (id: string, selector: string) => string;
declare const browser_html: (id: string, selector: string) => string;
declare const browser_screenshot: (id: string, path: string, fullPage: boolean) => string;
declare const browser_tabs: (id: string) => string;
declare const browser_new_tab: (id: string, url: string) => string;
declare const browser_wait: (id: string, selector: string, timeoutMs: number) => string;
declare const browser_close: (id: string) => void;
declare const fs_list: (dir: string) => string[];

interface Args {
  action: string;
  url?: string;
  selector?: string;
  text?: string;
  expr?: string;
  path?: string;
  submit?: boolean;
  fullPage?: boolean;
  headless?: boolean;
  browser?: string;
  executable?: string;
  width?: number;
  height?: number;
  attachPort?: number;
  timeoutMs?: number;
  sessionId?: string;
}

// 插件进程内保存当前会话（首次 open 后自动复用；Node/goja 单例）
let session: string = '';
let lastPage: string = '';

export function plugin_cleanup(): void {
  if (session) {
    try { browser_close(session); } catch (e) {}
    session = '';
  }
}

function need(): string {
  if (!session) {
    // 自动开一个 headless 会话，减少模型来回
    session = browser_open('{"headless":true}');
  }
  return session;
}

// 用真实浏览器完成网页任务：打开网址、点击、填表、读正文/摘要、执行 JS、截图、多标签页。
// 何时用：要看真实网页（含 JS 渲染/需登录/需交互）、做端到端 UI 验证时。参数: {action, ...}
export function tool_browser_use(rawArgs: string): string {
  let a: Args;
  try { a = JSON.parse(rawArgs || '{}') as Args; } catch (e) {
    return '错误: 参数不是合法 JSON';
  }
  const action = (a.action || '').toLowerCase();
  if (!action) return '错误: 需要 action（open/goto/snapshot/text/click/type/eval/html/screenshot/wait/tabs/new_tab/close）';

  try {
    switch (action) {
      case 'open': {
        if (session) { try { browser_close(session); } catch (e) {} session = ''; }
        const opts: any = {};
        if (a.headless !== undefined) opts.headless = a.headless;
        if (a.browser) opts.browser = a.browser;
        if (a.executable) opts.executable = a.executable;
        if (a.width) opts.width = a.width;
        if (a.height) opts.height = a.height;
        if (a.attachPort) opts.attachPort = a.attachPort;
        opts.timeoutMs = a.timeoutMs || 45000;
        session = browser_open(JSON.stringify(opts));
        lastPage = JSON.stringify({ ok: true, sessionId: session });
        return '浏览器已就绪 session=' + session + '（首次启动约 1-3 秒）';
      }
      case 'goto': {
        if (!a.url) return '错误: goto 需要 url';
        const id = need();
        lastPage = browser_goto(id, a.url, a.timeoutMs || 25000);
        return lastPage;
      }
      case 'snapshot': {
        return browser_snapshot(need(), a.selector || '');
      }
      case 'text': {
        const snap = browser_snapshot(need(), a.selector || '');
        try {
          const o = JSON.parse(snap);
          return String(o.text || '');
        } catch (e) { return snap; }
      }
      case 'click': {
        if (!a.selector) return '错误: click 需要 selector';
        return browser_click(need(), a.selector);
      }
      case 'type': {
        if (!a.selector) return '错误: type 需要 selector';
        return browser_type(need(), a.selector, a.text === undefined ? '' : String(a.text), !!a.submit);
      }
      case 'eval': {
        if (!a.expr) return '错误: eval 需要 expr';
        return browser_eval(need(), a.expr);
      }
      case 'html': {
        return browser_html(need(), a.selector || '');
      }
      case 'screenshot': {
        const p = a.path || defaultShotPath();
        return browser_screenshot(need(), p, !!a.fullPage);
      }
      case 'wait': {
        if (!a.selector) return '错误: wait 需要 selector';
        return browser_wait(need(), a.selector, a.timeoutMs || 15000);
      }
      case 'tabs': {
        return browser_tabs(need());
      }
      case 'new_tab': {
        const id = need();
        return browser_new_tab(id, a.url || 'about:blank');
      }
      case 'close': {
        if (session) { browser_close(session); session = ''; return '浏览器已关闭'; }
        return '当前无打开的浏览器会话';
      }
      default:
        return '未知 action: ' + action + '（可用: open/goto/snapshot/text/click/type/eval/html/screenshot/wait/tabs/new_tab/close）';
    }
  } catch (e) {
    const msg = (e && (e as any).message) ? (e as any).message : String(e);
    // 出错后会话可能已死，提示模型可重开
    return '浏览器操作失败: ' + msg + (action !== 'open' && action !== 'close' ? '\n（若浏览器已崩溃，可再调用 action="open" 重开）' : '');
  }
}

function defaultShotPath(): string {
  const ts = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
  return '/tmp/mizar-shot-' + ts + '.png';
}

// 查看或绑定 browser_use 的浏览器会话 ID（多插件共享同一个浏览器时用）。参数: {sessionId?}
export function tool_browser_session(args: string): string {
  const a = JSON.parse(args || '{}') as Args;
  if (a.sessionId) { session = a.sessionId; return '已绑定 session=' + session; }
  return session ? '当前 session=' + session : '当前无会话（首次调用 browser_use 会自动创建）';
}
