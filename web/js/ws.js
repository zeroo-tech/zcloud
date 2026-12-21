// ws.js：zsignal v1 信令客户端（浏览器侧）。
// 信封：{v:1, type, id, ref, ts, payload}；请求-响应以 ref 关联原始 id。
// 断线自动重连（指数退避），连接成功/断开通过 'state' 事件通知。

import { getToken } from './api.js';

let idSeq = 0;
function newId() {
  idSeq += 1;
  return `w${Date.now().toString(36)}-${idSeq}`;
}

export class SignalClient extends EventTarget {
  constructor() {
    super();
    this.ws = null;
    this.state = 'disconnected';
    this.pending = new Map(); // id -> {resolve, reject, timer}
    this.retry = 0;
    this.retryTimer = null;
    this.hbTimer = null;
    this.closedByUser = false;
  }

  connect() {
    this.closedByUser = false;
    if (this.retryTimer) {
      clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
    const token = getToken();
    if (!token) {
      this._emitState('disconnected', '缺少令牌');
      return;
    }
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    const url = `${proto}://${location.host}/ws?token=${encodeURIComponent(token)}`;
    let ws;
    try {
      ws = new WebSocket(url);
    } catch (e) {
      this._emitState('disconnected', String(e));
      this._scheduleReconnect();
      return;
    }
    this.ws = ws;
    this._emitState('connecting', '');

    ws.onopen = () => {
      this.retry = 0;
      this._emitState('connected', '');
      this._startHeartbeat();
    };
    ws.onmessage = (ev) => {
      let msg;
      try {
        msg = JSON.parse(ev.data);
      } catch {
        return;
      }
      this._dispatch(msg);
    };
    ws.onclose = () => {
      this._stopHeartbeat();
      this.ws = null;
      this._rejectAll(new Error('信令连接已断开'));
      this._emitState('disconnected', '');
      if (!this.closedByUser) this._scheduleReconnect();
    };
    ws.onerror = () => {
      // onclose 会随后触发，这里不重复处理。
    };
  }

  close() {
    this.closedByUser = true;
    if (this.retryTimer) clearTimeout(this.retryTimer);
    this._stopHeartbeat();
    if (this.ws) this.ws.close();
  }

  _emitState(state, detail) {
    this.state = state;
    this.dispatchEvent(new CustomEvent('state', { detail: { state, detail } }));
  }

  _scheduleReconnect() {
    const delay = Math.min(8000, 800 * Math.pow(1.6, this.retry));
    this.retry += 1;
    this.retryTimer = setTimeout(() => this.connect(), delay);
  }

  _startHeartbeat() {
    this._stopHeartbeat();
    this.hbTimer = setInterval(() => {
      try {
        this.send('heartbeat', {});
      } catch {
        /* 连接关闭时忽略 */
      }
    }, 10000);
  }

  _stopHeartbeat() {
    if (this.hbTimer) {
      clearInterval(this.hbTimer);
      this.hbTimer = null;
    }
  }

  _rejectAll(err) {
    for (const [, p] of this.pending) {
      clearTimeout(p.timer);
      p.reject(err);
    }
    this.pending.clear();
  }

  _dispatch(msg) {
    if (msg.ref && this.pending.has(msg.ref)) {
      const p = this.pending.get(msg.ref);
      this.pending.delete(msg.ref);
      clearTimeout(p.timer);
      if (msg.type === 'error') {
        const payload = msg.payload || {};
        const e = new Error(payload.message || '请求失败');
        e.code = payload.code;
        p.reject(e);
      } else {
        p.resolve(msg);
      }
      // 同一消息也广播给监听者（例如 control.response 通用事件）。
    }
    this.dispatchEvent(new CustomEvent('message', { detail: msg }));
  }

  _write(obj) {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) {
      throw new Error('信令未连接');
    }
    this.ws.send(JSON.stringify(obj));
  }

  /** 发送单向消息（不等待响应）。 */
  send(type, payload) {
    this._write({ v: 1, type, id: newId(), ts: Date.now(), payload: payload || {} });
  }

  /** 发送请求并由服务端按 ref 回送响应；超时/error 均 reject。 */
  request(type, payload, timeoutMs = 6000) {
    return new Promise((resolve, reject) => {
      const id = newId();
      const timer = setTimeout(() => {
        this.pending.delete(id);
        const e = new Error(`${type} 响应超时`);
        e.code = 504;
        reject(e);
      }, timeoutMs);
      this.pending.set(id, { resolve, reject, timer });
      try {
        this._write({ v: 1, type, id, ts: Date.now(), payload: payload || {} });
      } catch (e) {
        clearTimeout(timer);
        this.pending.delete(id);
        reject(e);
      }
    });
  }
}
