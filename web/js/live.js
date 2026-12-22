// live.js：实时预览。流程：
//   信令 viewer.subscribe → 设备支持 P2P 时优先 p2p.request → 设备 offer → 浏览器 answer/candidate
//   直连设备（局域网或经云端 TURN 中转，不落云端媒体中转）；失败/不支持则回退 WHEP：
//   whepUrl（短时播放票据）→ 等待流状态 pushing → WHEP POST(SDP offer) 建 RTCPeerConnection →
//   <video> 播放；ai.detect 事件在 canvas 上叠加检测框；周期 getStats 上报码率/帧率/RTT。

import { getToken } from './api.js';

const WHEP_RETRY_MAX = 5;
const P2P_TIMEOUT_MS = 8000;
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
   * @param {HTMLButtonElement} [o.aiBtn] AI 框开关按钮（可空）
   * @param {HTMLElement} [o.aiDot]      AI 框开关上的状态圆点（可空）
   * @param {SignalClient} o.ws
   * @param {(s: object) => void} [o.onStats] 每秒统计：{kbps,fps,w,h,lost,rttMs}
   * @param {(st: string) => void} [o.onMediaState] 媒体状态：idle/connecting/playing/error
   * @param {(objs: number) => void} [o.onDetect] 收到 ai.detect 时回调目标数量
   */
  constructor({ video, canvas, msgEl, aiBtn, aiDot, ws, onStats, onMediaState, onDetect }) {
    this.video = video;
    this.canvas = canvas;
    this.msgEl = msgEl;
    this.aiBtn = aiBtn || null;
    this.aiDot = aiDot || null;
    this.ws = ws;
    this.onStats = onStats || (() => {});
    this.onMediaState = onMediaState || (() => {});
    this.onDetect = onDetect || (() => {});

    this.aiOn = true;
    this.sub = null; // {app, stream, whepUrl, ticket, state, p2p}
    this.pc = null; // 当前播放 RTCPeerConnection（WHEP 或 P2P 共用）
    this.p2pPc = null; // P2P 会话（与 this.pc 同值，用来区分传输方式）
    this.p2pPeer = '';
    this.p2pPendingCands = [];
    this.p2pWaitingOffer = false;
    this.p2pFailed = false;
    this.p2pTimer = null;
    this.iceServers = [];
    this.turnCredsPromise = null;
    this.whepResource = null;
    this.whepStarting = false;
    this.whepRetries = 0;
    this.whepRetryTimer = null;
    this.statsTimer = null;
    this.prevStats = null;
    this.lastFrames = -1;
    this.stallCount = 0;
    this.stallLimit = 8;
    this.det = null; // {w,h,objs,ts}
    this.active = false;
    this.rafId = 0;
    this.mediaState = 'idle';

    this._onMsg = (ev) => this._onSignal(ev.detail);
    ws.addEventListener('message', this._onMsg);
    ws.addEventListener('state', (ev) => {
      if (ev.detail.state === 'connected') {
        // 新连接重新取一次 TURN 凭证（旧凭证可能过期/488 失效）。
        this.turnCredsPromise = null;
        this._fetchTurnCreds();
        if (this.active && this.sub) {
          // 信令重连后服务端已按旧连接清理订阅，这里自动重新订阅并恢复播放。
          const { app, stream } = this.sub;
          this.start(app, stream);
        }
      }
    });
    this._syncAiBtn();
    if (this.aiBtn) this.aiBtn.addEventListener('click', () => this.toggleAi());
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
    if (this.aiBtn) this.aiBtn.classList.toggle('on', this.aiOn);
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
      p2p: !!p.p2p,
    };
    this.active = true;
    this.whepRetries = 0;
    this.p2pFailed = false;
    if (this.sub.state === 'pushing') {
      this._setMsg('');
      this._startPlayback();
    } else {
      this._setMsg('等待设备推流…');
    }
  }

  /** 按当前订阅选择传输：P2P 优先，失败/不支持回退 WHEP。 */
  _startPlayback() {
    if (!this.sub || this.sub.state !== 'pushing') return;
    if (this.sub.p2p && !this.p2pFailed) {
      this._startP2P();
      return;
    }
    if (!this.sub.whepUrl) {
      this._setMsg('信令未返回 whepUrl（检查 server.public_url 配置）');
      this._setMediaState('error');
      return;
    }
    this._startWhep();
  }

  /** 停止预览：退订 + 拆除播放会话 + 清理画面。quiet=true 仅做本地清理。 */
  stop(quiet = false) {
    if (this.whepRetryTimer) {
      clearTimeout(this.whepRetryTimer);
      this.whepRetryTimer = null;
    }
    this._abortP2P();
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
      let url = this.whepResource;
      this.whepResource = null;
      // 网关按 whep:<app>/<stream> 作用域校验短时票据，资源路径本身不带 app/stream，
      // DELETE 时补上查询参数，否则 401 且引擎侧会话泄漏。
      if (this.sub) {
        try {
          const u = new URL(url);
          u.searchParams.set('app', this.sub.app);
          u.searchParams.set('stream', this.sub.stream);
          url = u.toString();
        } catch {
          /* 非法 URL 保持原样 */
        }
      }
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

  // ── 播放传输选择 ──

  /** 拉取 TURN 临时凭证并把 relay 候选补进 iceServers；并发调用共享同一请求。 */
  _fetchTurnCreds() {
    if (this.turnCredsPromise) return this.turnCredsPromise;
    const host = location.hostname || '127.0.0.1';
    this.iceServers = [{ urls: 'stun:' + host + ':3478' }];
    this.turnCredsPromise = (async () => {
      try {
        const r = await this.ws.request('turn.credentials', {}, 4000);
        const p = r.payload || {};
        if (p.username && p.password) {
          this.iceServers.push({
            urls: 'turn:' + host + ':3478?transport=udp',
            username: p.username,
            credential: p.password,
          });
        }
      } catch {
        /* TURN 不可用时仍有 host / STUN 候选（同局域网可直连） */
      }
    })();
    return this.turnCredsPromise;
  }

  // ── P2P 直连（设备 offer → 浏览器 answer/candidate；失败回退 WHEP）──

  _abortP2P() {
    if (this.p2pTimer) {
      clearTimeout(this.p2pTimer);
      this.p2pTimer = null;
    }
    const pc = this.p2pPc;
    this.p2pPc = null;
    this.p2pPeer = '';
    this.p2pPendingCands = [];
    this.p2pWaitingOffer = false;
    if (pc) {
      pc.onicecandidate = null;
      pc.ontrack = null;
      pc.onconnectionstatechange = null;
      try {
        pc.close();
      } catch {
        /* ignore */
      }
    }
    if (this.pc && (!pc || this.pc === pc)) {
      if (this.statsTimer) {
        clearInterval(this.statsTimer);
        this.statsTimer = null;
      }
      this.prevStats = null;
      this.lastFrames = -1;
      this.pc = null;
    }
  }

  async _startP2P() {
    if (!this.sub || !this.sub.p2p || this.p2pFailed) return;
    if (this.p2pPc || this.p2pWaitingOffer) return;
    this.p2pWaitingOffer = true;
    this._setMsg('P2P 连接设备中…');
    this._setMediaState('connecting');
    // 必须先拿到 TURN 凭证：设备 offer 的 relay 候选与浏览器 relay 候选都靠它，
    // 否则 5G 等跨 NAT 场景没有 relay 候选，只能等超时回退 WHEP。
    await this._fetchTurnCreds();
    if (!this.sub || !this.sub.p2p || this.p2pFailed || this.p2pPc || !this.p2pWaitingOffer) {
      return;
    }
    try {
      this.ws.send('p2p.request', { app: this.sub.app, stream: this.sub.stream });
    } catch {
      this.p2pWaitingOffer = false;
      this.p2pFailed = true;
      this._fallbackWhep();
      return;
    }
    this.p2pTimer = setTimeout(() => {
      this.p2pTimer = null;
      if (this.p2pPc || this.pc || !this.sub || !this.sub.p2p) return;
      this.p2pWaitingOffer = false;
      this.p2pFailed = true;
      this._setMsg('P2P 建立超时，切换中转…');
      this._fallbackWhep();
    }, P2P_TIMEOUT_MS);
  }

  _fallbackWhep() {
    if (!this.sub || this.sub.state !== 'pushing') return;
    if (!this.sub.whepUrl) {
      this._setMsg('信令未返回 whepUrl（检查 server.public_url 配置）');
      this._setMediaState('error');
      return;
    }
    this.whepRetries = 0;
    this._startWhep();
  }

  _flushP2PCands(pc) {
    const list = this.p2pPendingCands;
    this.p2pPendingCands = [];
    if (!pc || !list.length) return;
    list.forEach((cand) => {
      pc.addIceCandidate(cand).catch(() => {});
    });
  }

  _addRemoteCandidates(text) {
    const pc = this.p2pPc;
    if (!pc || !text) return;
    for (let raw of String(text).split(/\r?\n/)) {
      let line = raw.trim();
      if (line.startsWith('a=')) line = line.slice(2);
      if (!line.startsWith('candidate:')) continue;
      const cand = { candidate: line, sdpMid: '0', sdpMLineIndex: 0 };
      if (!pc.remoteDescription || !pc.remoteDescription.type) {
        this.p2pPendingCands.push(cand);
      } else {
        pc.addIceCandidate(cand).catch(() => {});
      }
    }
  }

  async _handleP2POffer(p) {
    if (!this.sub || !p || !p.sdp || !p.from) return;
    if (this.p2pPc && this.p2pPeer === p.from) return;
    if (this.p2pPc) this._abortP2P();
    if (this.p2pTimer) {
      clearTimeout(this.p2pTimer);
      this.p2pTimer = null;
    }
    this.p2pWaitingOffer = false;
    let pc;
    try {
      pc = new RTCPeerConnection({ iceServers: this.iceServers });
    } catch {
      this.p2pFailed = true;
      this._fallbackWhep();
      return;
    }
    this.p2pPc = pc;
    this.p2pPeer = p.from;
    this.p2pPendingCands = [];
    pc.ontrack = (ev) => {
      if (this.p2pPc !== pc) return;
      const stream = ev.streams && ev.streams[0];
      this.video.srcObject = stream || new MediaStream([ev.track]);
      this.video.play().catch(() => {});
      this._setMsg('');
      this._setMediaState('playing');
    };
    pc.onicecandidate = (ev) => {
      if (this.p2pPc !== pc || !ev.candidate || !this.sub) return;
      try {
        this.ws.send('p2p.candidate', {
          app: this.sub.app,
          stream: this.sub.stream,
          candidate: ev.candidate.candidate,
        });
      } catch {
        /* 信令断开时忽略 */
      }
    };
    pc.onconnectionstatechange = () => {
      if (this.p2pPc !== pc) return;
      const st = pc.connectionState;
      if (st === 'connected') {
        this._setMsg('');
        this._setMediaState('playing');
      } else if (st === 'failed') {
        this.p2pFailed = true;
        this._setMsg('P2P 连接失败，切换中转…');
        this._setMediaState('connecting');
        this._abortP2P();
        this._fallbackWhep();
      }
    };
    try {
      this._setMsg('P2P 协商中…');
      await pc.setRemoteDescription({ type: 'offer', sdp: p.sdp });
      if (this.p2pPc !== pc) return;
      this._flushP2PCands(pc);
      const answer = await pc.createAnswer();
      await pc.setLocalDescription(answer);
      await this._waitIce(pc, 2000);
      if (this.p2pPc !== pc) return;
      this.ws.send('p2p.answer', {
        app: this.sub.app,
        stream: this.sub.stream,
        sdp: pc.localDescription.sdp,
      });
      this.pc = pc;
      this._startStats();
      this._startDraw();
    } catch (e) {
      if (this.p2pPc === pc) {
        this.p2pFailed = true;
        this._setMsg('P2P 协商失败，切换中转…');
        this._abortP2P();
        this._fallbackWhep();
      }
    }
  }

  async _startWhep() {
    if (!this.sub || !this.sub.whepUrl || this.whepStarting || this.pc || this.p2pPc) return;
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
        if (prev !== 'pushing' && !this.pc && !this.p2pPc) {
          this.whepRetries = 0;
          this._setMsg('');
          this._startPlayback();
        }
      } else if (p.state === 'stopped' || p.state === 'idle' || p.state === 'stopping') {
        this._abortP2P();
        this._abortWhep();
        this.p2pFailed = false;
        this._setMsg(p.error ? `流已停止（${p.error}）` : '流已停止');
        this._setMediaState('idle');
      }
      return;
    }
    if (msg.type === 'p2p.offer' && this.sub &&
        (!p.app || p.app === this.sub.app) && (!p.stream || p.stream === this.sub.stream)) {
      this._handleP2POffer(p);
      return;
    }
    if (msg.type === 'p2p.candidate' && this.p2pPc && this.p2pPeer &&
        (!p.from || p.from === this.p2pPeer)) {
      this._addRemoteCandidates(p.candidate);
      return;
    }
    if (msg.type === 'p2p.closed' && this.sub &&
        (!p.stream || p.stream === this.sub.stream) &&
        (!p.from || !this.p2pPeer || p.from === this.p2pPeer)) {
      this.p2pFailed = true;
      this._abortP2P();
      this._setMsg('P2P 已关闭，切换中转…');
      this._fallbackWhep();
      return;
    }
    if (msg.type === 'ai.detect' && this.sub && p.app === this.sub.app && p.stream === this.sub.stream) {
      if (!this.aiOn) return;
      const objs = p.objs || [];
      this.det = { w: p.w || 0, h: p.h || 0, objs, ts: performance.now() };
      this.onDetect(objs.length);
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
