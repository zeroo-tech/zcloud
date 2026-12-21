// control.js：设备控制统一入口。所有操作走信令 control.request(channel, payload)，
// 按控制通道分发：ptz（云台/变倍/预置位）、talk（对讲）、ai（规则开关）。
// 设备端未实现某通道时回 control.response {ok:false, error:"unsupported"}。
// 每次控制请求与回执都写入“控制回执日志”，便于排查。

import { fmtClock } from './ui.js';

export class ControlClient {
  /**
   * @param {object} o
   * @param {SignalClient} o.ws
   * @param {() => ({app: string, stream: string} | null)} o.getStream
   * @param {HTMLElement} [o.logEl] 回执日志容器
   */
  constructor({ ws, getStream, logEl }) {
    this.ws = ws;
    this.getStream = getStream;
    this.logEl = logEl || null;
    this.lines = [];
  }

  clearLog() {
    this.lines = [];
    this._renderLog();
  }

  /**
   * 发送控制请求。
   * @returns {Promise<{ok: boolean, error?: string, payload?: object}>}
   */
  async send(channel, payload) {
    const cur = this.getStream();
    if (!cur) {
      const msg = '未选择设备';
      this._log(channel, payload, msg, false);
      return { ok: false, error: 'no-stream' };
    }
    try {
      // 云端控制超时 30s，这里多留 2s；设备端通常立即应答。
      const resp = await this.ws.request(
        'control.request',
        { app: cur.app, stream: cur.stream, channel, payload },
        32000
      );
      const p = resp.payload || {};
      if (p.ok === false || p.error) {
        const msg = p.error === 'unsupported' ? '设备不支持该控制' : p.error || '失败';
        this._log(channel, payload, msg, false);
        return { ok: false, error: p.error || 'failed', payload: p };
      }
      this._log(channel, payload, 'ok', true);
      return { ok: true, payload: p };
    } catch (e) {
      const msg = e.code === 504 ? '控制超时（设备未应答）' : e.message || String(e);
      this._log(channel, payload, msg, false);
      return { ok: false, error: msg };
    }
  }

  _log(channel, payload, result, ok) {
    this._logRaw(
      `[${fmtClock(Date.now())}] ${channel} ${JSON.stringify(payload)} ← ${result}`,
      ok ? 'ok' : 'err'
    );
  }

  _logRaw(line, cls = '') {
    // 覆盖掉上一条“…”占位行，最终只保留请求 + 回执成对展示更清爽：
    // 这里采用“先记请求行、再记回执行”的简单做法，行数上限 80。
    this.lines.push({ text: line, cls });
    if (this.lines.length > 80) this.lines.shift();
    this._renderLog();
  }

  _renderLog() {
    const el = this.logEl;
    if (!el) return;
    if (!this.lines.length) {
      el.innerHTML = '<div class="receipt-empty">等待控制指令…</div>';
      return;
    }
    el.innerHTML = this.lines
      .map((l) => `<div${l.cls === 'err' ? ' style="color:#fca5a5"' : l.cls === 'ok' ? ' style="color:#5eead4"' : ''}>${escapeText(l.text)}</div>`)
      .join('');
    el.scrollTop = el.scrollHeight;
  }
}

function escapeText(s) {
  return String(s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;');
}
