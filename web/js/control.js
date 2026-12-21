// control.js：设备控制面板。所有操作统一走信令 control.request(channel, payload)，
// 按控制通道分发：ptz（云台/变倍/聚焦/预置位）、talk（对讲，预留）、ai（规则开关）。
// 设备端未实现某通道时回 control.response {ok:false, error:"unsupported"}，页面提示即可。

function nowStr() {
  const d = new Date();
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

export class ControlPanel {
  constructor({ ws, getStream, logEl }) {
    this.ws = ws;
    this.getStream = getStream; // () => {app, stream} | null
    this.logEl = logEl;
    this.lines = [];
    this.host = document.querySelector('#panel-control');
    this._bind();
  }

  _bind() {
    if (!this.host) return;
    this.host.querySelectorAll('[data-ptz]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const key = btn.dataset.ptz; // up / down / zoom-in / focus-near ...
        let payload;
        if (key === 'zoom-in' || key === 'zoom-out') {
          payload = { action: 'zoom', dir: key === 'zoom-in' ? 'in' : 'out' };
        } else if (key === 'focus-near' || key === 'focus-far') {
          payload = { action: 'focus', dir: key === 'focus-near' ? 'near' : 'far' };
        } else {
          payload = { action: 'move', dir: key };
        }
        this._send('ptz', payload);
      });
    });
    const callBtn = document.getElementById('ptzPresetCall');
    const setBtn = document.getElementById('ptzPresetSet');
    const presetSel = document.getElementById('ptzPreset');
    const presetPayload = (op) => ({ action: 'preset', op, id: Number(presetSel.value) || 1 });
    if (callBtn) callBtn.addEventListener('click', () => this._send('ptz', presetPayload('call')));
    if (setBtn) setBtn.addEventListener('click', () => this._send('ptz', presetPayload('set')));

    this.host.querySelectorAll('[data-ai-rule]').forEach((el) => {
      el.addEventListener('change', () => {
        this._send('ai', { action: 'set', rule: el.dataset.aiRule, enabled: el.checked });
      });
    });

    // 对讲：需要 HTTPS（getUserMedia）与设备端实现，本期仅预留。
    const talkHint = document.getElementById('talkHint');
    if (talkHint) {
      talkHint.textContent =
        location.protocol === 'https:'
          ? '设备端对讲实现后启用（当前为预留槽位）。'
          : '对讲需要 HTTPS 页面（当前为 HTTP）+ 设备端实现，本期仅预留。';
    }
  }

  async _send(channel, payload) {
    const cur = this.getStream();
    if (!cur) {
      this._log(`[${nowStr()}] ${channel} ${JSON.stringify(payload)} → 未选择设备流`);
      return;
    }
    this._log(`[${nowStr()}] ${channel} ${JSON.stringify(payload)} …`);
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
        this._log(`[${nowStr()}] ${channel} ← ${msg}`);
      } else {
        this._log(`[${nowStr()}] ${channel} ← ok ${JSON.stringify(p)}`);
      }
    } catch (e) {
      const msg = e.code === 504 ? '控制超时（设备未应答）' : e.message || String(e);
      this._log(`[${nowStr()}] ${channel} ← 错误：${msg}`);
    }
  }

  _log(line) {
    this.lines.push(line);
    if (this.lines.length > 50) this.lines.shift();
    if (this.logEl) this.logEl.textContent = this.lines.join('\n');
  }
}
