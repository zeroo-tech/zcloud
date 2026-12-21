// live.js：实时预览。流程：
//   信令 viewer.subscribe → 获得 whepUrl（WHEP 用当前登录的 zc1 token）→ 等待流状态 pushing →
//   WHEP POST(SDP offer) 建 RTCPeerConnection → <video> 播放；
//   ai.detect 事件在 canvas 上叠加检测框；周期 getStats 通过 onStats 回调上报码率/帧率/RTT。

import { getToken } from './api.js';

const WHEP_RETRY_MAX = 5;
const AI_EXPIRE_MS = 1500;

// 检测类别编号到显示颜色的映射（与设备端 YOLO 类别对应，未知类别用默认色）。
const CLS_COLORS = ['#2ecc71', '#3d8bfd', '#f1c40f', '#e74c3c', '#9b59b6', '#1abc9c'];

function authHeaders(extra) {
  const h = Object.assign({}, extra || {});
  const t = getToken();
  if (t) h['Authorization'] = 'Bearer ' + t;
  return h;
}

export class LivePlayer {
  /**
   * @param {object} o
   * @param {HTMLVideoElement} o.video
   * @param {HTMLCanvasElement} o.canvas
   * @param {HTMLElement} o.msgEl      画面中央的状态/错误提示
   * @param {HTMLButtonElement} o.aiBtn AI 框开关按钮
   * @param {HTMLElement} o.aiDot      AI 框开关上的状态圆点
   * @param {SignalClient} o.ws
   * @param {(s: object) => void} [o.onStats] 每秒统计：{kbps,fps,w,h,lost,rttMs}
   * @param {(st: string) => void} [o.onMediaState] 媒体状态：idle/connecting/playing/error
   */
  constructor({ video, canvas, msgEl, aiBtn, aiDot, ws, onStats, onMediaState }) {
    this.video = video;
    this.canvas = canvas;
    this.msgEl = msgEl;
    this.aiBtn = aiBtn;
    this.aiDot = aiDot;
    this.ws = ws;
    this.onStats = onStats || (() => {});
    this.onMediaState = onMediaState || (() => {});

    this.aiOn = true;
    this.sub = null; // {app, stream, whepUrl, state}
    this.pc = null;
    this.whepResource = null;
    this.whepStarting = false;
    this.whepRetries = 0;
    this.whepRetryTimer = null;
    this.statsTimer = null;
    this.prevStats = null;
    this.lastFrames = -1;
    this.stallCount = 0;
    this.stallLimit = 8;
    this.det = null; // {w, h, objs, ts}
    this.active = false;
    this.rafId = 0;
    this.mediaState = 'idle';

    ws.addEventListener('message', (ev) => this._onSignal(ev.detail));
    ws.addEventListener('state', (ev) => {
      if (ev.detail.state === 'connected' && this.active && this.sub) {
        // 信令重连后服务端已按旧连接清理订阅，这里自动重新订阅并恢复 WHEP。
        const { app, stream } = this.sub;
        this.start(app, stream);
      }
    });
    this._syncAiBtn();
    this.aiBtn.addEventListener('click', () => this.toggleAi());
  }

  toggleAi() {
    this.aiOn = !this.aiOn;
    this._syncAiBtn();
    this.det = null;
    if (!this.sub) return;
    try {
      this.ws.send('ai.subscribe', {
        app: this.sub.app,
        stream: this.sub.stream,
        enabled: this.aiOn,
      });
    } catch {
      /* 信令断开时忽略 */
    }
  }

  _syncAiBtn() {
    this.aiBtn.classList.toggle('on', this.aiOn);
    if (this.aiDot) this.aiDot.classList.toggle('on', this.aiOn);
  }

  _setMediaState(st) {
    if (this.mediaState === st) return;
    this.mediaState = st;
    this.onMediaState(st);
  }

  /** 开始预览指定流。 */
  async start(app, stream) {
    this.stop(true);
    this._setMsg('连接中…');
    this._setMediaState('connecting');
    let resp;
    try {
      resp = await this.ws.request(
        'viewer.subscribe',
        { app, stream, aiDetect: this.aiOn },
        8000
      );
    } catch (e) {
      this._setMsg('订阅失败：' + e.message);
      this._setMediaState('error');
      return;
    }
    const p = resp.payload || {};
    this.sub = {
      app,
      stream,
      whepUrl: p.whepUrl || '',
      ticket: p.ticket || '',
      state: p.state || 'idle',
    };
    this.active = true;
    this.whepRetries = 0;
    if (!this.sub.whepUrl) {
      this._setMsg('信令未返回 whepUrl（检查 server.public_url 配置）');
      this._setMediaState('error');
      return;
    }
    if (this.sub.state === 'pushing') {
      this._setMsg('');
      this._startWhep();
    } else {
      this._setMsg('等待设备推流…');
    }
  }

  /** 停止预览：退订 + 删除 WHEP 资源 + 清理画面。quiet=true 仅做本地清理。 */
  stop(quiet = false) {
    if (this.whepRetryTimer) {
      clearTimeout(this.whepRetryTimer);
      this.whepRetryTimer = null;
    }
    this._abortWhep();
    if (this.rafId) {
      cancelAnimationFrame(this.rafId);
      this.rafId = 0;
    }
    this.det = null;
    this._clearCanvas();
    if (!quiet && this.sub) {
      try {
        this.ws.send('viewer.unsubscribe', { app: this.sub.app, stream: this.sub.stream });
      } catch {
        /* 信令断开时忽略 */
      }
    }
    this.sub = null;
    this.active = false;
    this.video.srcObject = null;
    this._setMsg('');
    this._setMediaState('idle');
    this.onStats({ kbps: 0, fps: 0, w: 0, h: 0, lost: 0, rttMs: null });
  }

  _abortWhep() {
    if (this.statsTimer) {
      clearInterval(this.statsTimer);
      this.statsTimer = null;
    }
    this.prevStats = null;
    this.lastFrames = -1;
    if (this.whepResource) {
      const url = this.whepResource;
      this.whepResource = null;
      const headers = this.sub && this.sub.ticket
        ? { Authorization: 'Bearer ' + this.sub.ticket }
        : authHeaders();
      fetch(url, { method: 'DELETE', keepalive: true, headers }).catch(() => {});
    }
    if (this.pc) {
      this.pc.ontrack = null;
      this.pc.onconnectionstatechange = null;
      try {
        this.pc.close();
      } catch {
        /* ignore */
      }
      this.pc = null;
    }
  }

  async _startWhep() {
    if (!this.sub || !this.sub.whepUrl || this.whepStarting || this.pc) return;
    this.whepStarting = true;
    let pc = null;
    try {
      pc = new RTCPeerConnection({ iceServers: [] });
      pc.addTransceiver('video', { direction: 'recvonly' });
      pc.addTransceiver('audio', { direction: 'recvonly' });
      pc.ontrack = (ev) => {
        const stream = ev.streams && ev.streams[0];
        this.video.srcObject = stream || new MediaStream([ev.track]);
        this.video.play().catch(() => {});
        this._setMsg('');
        this._setMediaState('playing');
      };
      pc.onconnectionstatechange = () => {
        if (!this.pc) return;
        const st = pc.connectionState;
        if (st === 'failed') {
          this._setMsg('连接中断，重试中…');
          this._setMediaState('connecting');
          this._abortWhep();
          this._scheduleWhepRetry();
        } else if (st === 'disconnected') {
          this._setMsg('网络波动，重连中…');
        } else if (st === 'connected') {
          this._setMsg('');
          this._setMediaState('playing');
        }
      };

      const offer = await pc.createOffer();
      await pc.setLocalDescription(offer);
      await this._waitIce(pc, 1500);

      // 优先用信令下发的短时播放票据（whep:<app>/<stream>），
      // 长期 zc1 token 不进媒体请求；票据缺失时退回登录 token（过渡期）。
      const headers = this.sub.ticket
        ? { Authorization: 'Bearer ' + this.sub.ticket, 'Content-Type': 'application/sdp' }
        : authHeaders({ 'Content-Type': 'application/sdp' });
      const res = await fetch(this.sub.whepUrl, {
        method: 'POST',
        headers,
        body: pc.localDescription.sdp,
      });
      if (!res.ok) {
        const text = (await res.text()).slice(0, 160);
        throw new Error(`WHEP ${res.status} ${text}`);
      }
      const answer = await res.text();
      const loc = res.headers.get('Location');
      this.whepResource = loc ? new URL(loc, this.sub.whepUrl).toString() : null;
      await pc.setRemoteDescription({ type: 'answer', sdp: answer });

      this.pc = pc;
      this.whepRetries = 0;
      this._setMsg('');
      this._startStats();
      this._startDraw();
    } catch (e) {
      if (pc) {
        try {
          pc.close();
        } catch {
          /* ignore */
        }
      }
      if (this.pc) this.pc = null;
      if (this.sub && this.sub.state === 'pushing') {
        this.whepRetries += 1;
        if (this.whepRetries <= WHEP_RETRY_MAX) {
          this._setMsg(`画面加载中，重试 ${this.whepRetries}/${WHEP_RETRY_MAX}…`);
          this._setMediaState('connecting');
          this._scheduleWhepRetry();
        } else {
          this._setMsg('画面加载失败：' + e.message);
          this._setMediaState('error');
        }
      } else {
        this._setMsg('画面加载失败：' + e.message);
        this._setMediaState('error');
      }
    } finally {
      this.whepStarting = false;
    }
  }

  _scheduleWhepRetry() {
    if (this.whepRetryTimer) return;
    this.whepRetryTimer = setTimeout(() => {
      this.whepRetryTimer = null;
      if (this.active && this.sub && this.sub.state === 'pushing' && !this.pc) {
        this._startWhep();
      }
    }, 1500);
  }

  _waitIce(pc, timeoutMs) {
    return new Promise((resolve) => {
      if (pc.iceGatheringState === 'complete') {
        resolve();
        return;
      }
      const timer = setTimeout(done, timeoutMs);
      function done() {
        clearTimeout(timer);
        pc.removeEventListener('icegatheringstatechange', onChange);
        resolve();
      }
      function onChange() {
        if (pc.iceGatheringState === 'complete') done();
      }
      pc.addEventListener('icegatheringstatechange', onChange);
    });
  }

  // ── 信令事件 ──

  _onSignal(msg) {
    if (!msg || !msg.type) return;
    const p = msg.payload || {};
    if (msg.type === 'stream.state' && this.sub && p.app === this.sub.app && p.stream === this.sub.stream) {
      const prev = this.sub.state;
      this.sub.state = p.state;
      if (p.state === 'pushing') {
        if (prev !== 'pushing' && !this.pc) {
          this.whepRetries = 0;
          this._setMsg('');
          this._startWhep();
        }
      } else if (p.state === 'stopped' || p.state === 'idle' || p.state === 'stopping') {
        this._abortWhep();
        this._setMsg(p.error ? `流已停止（${p.error}）` : '流已停止');
        this._setMediaState('idle');
      }
      return;
    }
    if (msg.type === 'ai.detect' && this.sub && p.app === this.sub.app && p.stream === this.sub.stream) {
      if (!this.aiOn) return;
      this.det = { w: p.w || 0, h: p.h || 0, objs: p.objs || [], ts: performance.now() };
    }
  }

  // ── 统计 ──

  _startStats() {
    if (this.statsTimer) clearInterval(this.statsTimer);
    this.statsTimer = setInterval(() => this._pollStats(), 1000);
  }

  async _pollStats() {
    if (!this.pc) return;
    let stats;
    try {
      stats = await this.pc.getStats();
    } catch {
      return;
    }
    let inb = null;
    let pair = null;
    let selectedPairId = null;
    stats.forEach((r) => {
      if (r.type === 'inbound-rtp' && r.kind === 'video') inb = r;
      if (r.type === 'transport' && r.selectedCandidatePairId) selectedPairId = r.selectedCandidatePairId;
    });
    stats.forEach((r) => {
      if (r.type !== 'candidate-pair') return;
      if (selectedPairId && r.id === selectedPairId) pair = r;
      else if (!pair && r.nominated && r.state === 'succeeded') pair = r;
    });
    const now = performance.now();
    let kbps = 0;
    if (inb) {
      const bytes = inb.bytesReceived || 0;
      if (this.prevStats) {
        const dt = (now - this.prevStats.t) / 1000;
        if (dt > 0) kbps = Math.max(0, Math.round(((bytes - this.prevStats.bytes) * 8) / dt / 1000));
      }
      this.prevStats = { t: now, bytes };
    }
    const rttMs =
      pair && typeof pair.currentRoundTripTime === 'number'
        ? Math.round(pair.currentRoundTripTime * 1000)
        : null;

    // 卡顿看门狗：连接仍在但解码帧数长时间不增长（对端停发/网络黑洞），
    // 主动重新订阅并重建 WHEP，避免页面一直停在静止画面。连续卡顿则拉长间隔。
    if (inb) {
      const frames = inb.framesDecoded != null ? inb.framesDecoded : inb.framesReceived || 0;
      if (frames === this.lastFrames) {
        this.stallCount += 1;
      } else {
        this.stallCount = 0;
        this.stallLimit = 8;
      }
      this.lastFrames = frames;
      if (this.stallCount >= this.stallLimit && this.active && this.sub) {
        const { app, stream } = this.sub;
        this.stallCount = 0;
        this.stallLimit = Math.min(30, this.stallLimit * 2);
        this._setMsg('画面卡顿，正在重新连接…');
        this._setMediaState('connecting');
        this.start(app, stream);
      }
    }

    this.onStats({
      kbps,
      fps: inb && inb.framesPerSecond != null ? Math.round(inb.framesPerSecond) : 0,
      w: this.video.videoWidth || 0,
      h: this.video.videoHeight || 0,
      lost: (inb && inb.packetsLost) || 0,
      rttMs,
    });
  }

  // ── 检测框绘制 ──

  _startDraw() {
    if (this.rafId) return;
    const loop = () => {
      if (!this.active) {
        this.rafId = 0;
        return;
      }
      this._draw();
      this.rafId = requestAnimationFrame(loop);
    };
    this.rafId = requestAnimationFrame(loop);
  }

  _clearCanvas() {
    const ctx = this.canvas.getContext('2d');
    if (ctx) ctx.clearRect(0, 0, this.canvas.width, this.canvas.height);
  }

  _draw() {
    const cw = this.canvas.clientWidth;
    const ch = this.canvas.clientHeight;
    if (!cw || !ch) return;
    const dpr = window.devicePixelRatio || 1;
    const pw = Math.round(cw * dpr);
    const ph = Math.round(ch * dpr);
    if (this.canvas.width !== pw || this.canvas.height !== ph) {
      this.canvas.width = pw;
      this.canvas.height = ph;
    }
    const ctx = this.canvas.getContext('2d');
    ctx.clearRect(0, 0, pw, ph);
    const det = this.det;
    if (!this.aiOn || !det || performance.now() - det.ts > AI_EXPIRE_MS || !det.objs.length) return;
    const vw = this.video.videoWidth || det.w;
    const vh = this.video.videoHeight || det.h;
    if (!vw || !vh) return;
    // video 元素 object-fit: contain：先算画面在 canvas 内的实际显示区域。
    const scale = Math.min(pw / vw, ph / vh);
    const dw = vw * scale;
    const dh = vh * scale;
    const ox = (pw - dw) / 2;
    const oy = (ph - dh) / 2;
    ctx.lineWidth = Math.max(2, dpr * 1.5);
    ctx.font = `${12 * dpr}px sans-serif`;
    ctx.textBaseline = 'top';
    for (const o of det.objs) {
      const cls = o.cls | 0;
      const color = CLS_COLORS[cls % CLS_COLORS.length];
      const x = ox + o.x * dw;
      const y = oy + o.y * dh;
      const w = o.bw * dw;
      const h = o.bh * dh;
      ctx.strokeStyle = color;
      ctx.strokeRect(x, y, w, h);
      const label = `#${cls} ${(o.s != null ? o.s : 0).toFixed(2)}`;
      const tw = ctx.measureText(label).width + 6 * dpr;
      ctx.fillStyle = color;
      ctx.fillRect(x, Math.max(0, y - 14 * dpr), tw, 14 * dpr);
      ctx.fillStyle = '#000';
      ctx.fillText(label, x + 3 * dpr, Math.max(0, y - 14 * dpr) + 1 * dpr);
    }
  }

  _setMsg(text) {
    if (!this.msgEl) return;
    this.msgEl.textContent = text || '';
    this.msgEl.classList.toggle('hidden', !text);
  }
}
