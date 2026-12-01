// pc_use.ts — Windows 桌面自动化插件（PC use）
// 内置示例：把底层 pc_* host 函数组合成一个高层工具，供 agent 直接调用。
// 仅 Windows 构建可用；其他平台返回结构化错误。

declare const pc_list_windows: (argsJSON: string) => string;
declare const pc_list_controls: (argsJSON: string) => string;
declare const pc_window_info: (argsJSON: string) => string;
declare const pc_activate_window: (argsJSON: string) => string;
declare const pc_click: (argsJSON: string) => string;
declare const pc_send_key: (argsJSON: string) => string;
declare const pc_type_text: (argsJSON: string) => string;
declare const pc_screenshot: (argsJSON: string) => string;
declare const pc_ocr: (argsJSON: string) => string;
declare const pc_ocr_vlm: (argsJSON: string) => string;
declare const pc_find_text: (argsJSON: string) => string;
declare const env: (name: string) => string;

interface PcArgs {
  action: string;
  hwnd?: number;
  pid?: number;
  title?: string;
  class?: string;
  text?: string;
  key?: string;
  path?: string;
  x?: number;
  y?: number;
  w?: number;
  h?: number;
  max?: number;
  button?: string;
  doubleClick?: boolean;
  backend?: string;
  language?: string;
  prompt?: string;
}

function fail(msg: string): string {
  return JSON.stringify({ ok: false, error: msg });
}

function screenshotPath(given?: string): string {
  if (given) return given;
  const dir = env('TEMP') || env('TMP') || 'C:/Windows/Temp';
  const sep = dir.endsWith('/') || dir.endsWith('\\') ? '' : '/';
  return dir + sep + 'mizar-pc-' + Date.now() + '.png';
}

function pick(a: PcArgs, keys: string[]): string {
  const o: Record<string, unknown> = {};
  for (const k of keys) {
    if ((a as unknown as Record<string, unknown>)[k] !== undefined) {
      o[k] = (a as unknown as Record<string, unknown>)[k];
    }
  }
  return JSON.stringify(o);
}

/**
 * Windows 桌面自动化：枚举窗口/控件、OCR 识别界面文字、合成点击与输入。
 * Args: {action: string, hwnd?: number, title?: string, class?: string, pid?: number, text?: string, key?: string, x?: number, y?: number, path?: string, backend?: string, language?: string, max?: number, button?: string, doubleClick?: boolean}
 * action: windows|controls|info|activate|click|key|type|screenshot|ocr|ocr_vlm|find_text|find_click
 * 何时用：需要操作桌面 GUI、读取界面文字、点击按钮时；仅 Windows 可用。
 */
export function tool_pc_use(rawArgs: string): string {
  let a: PcArgs;
  try {
    a = JSON.parse(rawArgs || '{}') as PcArgs;
  } catch (e) {
    return fail('参数不是合法 JSON');
  }
  const action = (a.action || '').toLowerCase();
  if (!action) {
    return fail('需要 action（windows/controls/info/activate/click/key/type/screenshot/ocr/ocr_vlm/find_text/find_click）');
  }

  try {
    switch (action) {
      case 'windows':
        return pc_list_windows(pick(a, ['title', 'class', 'pid']));
      case 'controls':
        if (!a.hwnd) return fail('controls 需要 hwnd');
        return pc_list_controls(pick(a, ['hwnd', 'title', 'class', 'max']));
      case 'info':
        return pc_window_info(pick(a, ['hwnd']));
      case 'activate':
        if (!a.hwnd) return fail('activate 需要 hwnd');
        return pc_activate_window(JSON.stringify({ hwnd: a.hwnd }));
      case 'click':
        if (a.x === undefined || a.y === undefined) return fail('click 需要 x 和 y（屏幕坐标）');
        return pc_click(pick(a, ['x', 'y', 'button', 'doubleClick']));
      case 'key':
        if (!a.key) return fail('key 需要 key（如 CTRL+A / ENTER / ALT+F4）');
        return pc_send_key(JSON.stringify({ key: a.key }));
      case 'type':
        if (a.text === undefined) return fail('type 需要 text');
        return pc_type_text(JSON.stringify({ text: a.text }));
      case 'screenshot': {
        const args: Record<string, unknown> = { path: screenshotPath(a.path) };
        for (const k of ['x', 'y', 'w', 'h']) {
          if ((a as unknown as Record<string, unknown>)[k] !== undefined) {
            args[k] = (a as unknown as Record<string, unknown>)[k];
          }
        }
        return pc_screenshot(JSON.stringify(args));
      }
      case 'ocr':
        // path 省略时由 Go 侧自动截图，避免传入不存在的文件路径。
        return pc_ocr(JSON.stringify({
          path: a.path || '',
          backend: a.backend || 'auto',
          language: a.language || '',
        }));
      case 'ocr_vlm':
        return pc_ocr_vlm(JSON.stringify({ path: a.path || '' }));
      case 'find_text':
        if (!a.text) return fail('find_text 需要 text');
        return pc_find_text(JSON.stringify({
          text: a.text,
          path: a.path || '',
          backend: a.backend || 'auto',
        }));
      case 'find_click': {
        if (!a.text) return fail('find_click 需要 text');
        const found = JSON.parse(pc_find_text(JSON.stringify({
          text: a.text,
          path: a.path || '',
          backend: a.backend || 'auto',
        }))) as { backend: string; matches: { text: string; x: number; y: number; w: number; h: number }[] };
        if (!found.matches || found.matches.length === 0) {
          return fail('屏幕上未找到文字「' + a.text + '」，未执行点击');
        }
        const m = found.matches[0];
        const cx = Math.round(m.x + m.w / 2);
        const cy = Math.round(m.y + m.h / 2);
        pc_click(JSON.stringify({
          x: cx, y: cy, button: a.button || 'left', doubleClick: !!a.doubleClick,
        }));
        return JSON.stringify({ ok: true, clicked: { x: cx, y: cy }, match: m, backend: found.backend });
      }
      default:
        return fail('未知 action: ' + action);
    }
  } catch (e) {
    const msg = e instanceof Error ? e.message : String(e);
    return fail(msg);
  }
}
