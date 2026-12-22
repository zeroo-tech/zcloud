// app.js：页面入口（与 ipc-mini 云端观看页同款布局与交互）。
// 负责：访问令牌、信令连接（zsignal v1）、实时预览（WHEP + AI 检测框叠加）、
// 回放（日期下拉 + HLS 连续播放）、对讲通道、全屏/静音/日志面板与状态指标。

import { api, getToken, setToken, clearToken } from './api.js';
import { SignalClient } from './ws.js';
import { LivePlayer } from './live.js';
import { PlaybackController } from './playback.js';
import { ControlClient } from './control.js';

const $ = (id) => document.getElementById(id);

const state = {
  streams: [],
  room: '', // 当前流 "app/stream"；?room= 可指定
  wsState: 'disconnected',
  mediaState: 'idle', // live.js: idle | connecting | playing | error
  connectedIntent: false, // 正在观看直播
  viewMode: 'live', // live | replay
  talkEnabled: false,
  audioMuted: false,
  stats: { kbps: 0, fps: 0, w: 0, h: 0, lost: 0, rttMs: null },
  objects: 0,
  firstDetectLogged: false,
};

// ── 日志面板 ──────────────────────────────────────────────────────────────

let logRecords = [];

function formatValue(value) {
  if (value instanceof Error) return value.message;
  if (typeof value === 'object') {
    try { return JSON.stringify(value); } catch (_) { return String(value); }
  }
  return String(value);
}

function log(level, ...values) {
  const time = new Date().toLocaleTimeString('zh-CN', { hour12: false });
  const message = values.map(formatValue).join(' ');
  logRecords.push(`[${time}] [${level.toUpperCase()}] ${message}`);
  if (logRecords.length > 300) {
    logRecords = logRecords.slice(-300);
    $('log').firstElementChild?.remove();
  }
  const line = document.createElement('div');
  line.className = `log-line ${level}`;
  line.innerHTML =
    `<span class="log-time">${time}</span>` +
    `<span class="log-level">${level.toUpperCase()}</span>` +
    `<span class="log-message"></span>`;
  line.lastElementChild.textContent = message;
  $('log').appendChild(line);
  $('log').scrollTop = $('log').scrollHeight;
}

// ── 状态指示 ──────────────────────────────────────────────────────────────

function setGlobalState(text, tone = 'idle') {
  const el = $('globalState');
  el.dataset.tone = tone;
  $('globalStateText').textContent = text;
  el.title = text;
}

function setStatus(name, text, tone = '') {
  $(`${name}State`).textContent = text;
  $(`${name}Dot`).className = `status-mark ${tone}`;
  $(`${name}Row`).dataset.tone = tone || 'idle';
  $(`${name}Row`).title = text;
}

function showEmpty(title) {
  $('emptyTitle').textContent = title;
  $('emptyState').classList.remove('hidden');
}

function hideEmpty() {
  $('emptyState').classList.add('hidden');
}

function updatePill() {
  if (state.viewMode === 'replay') return; // 回放模式由回放回调维护
  if (state.wsState !== 'connected') {
    setGlobalState(state.wsState === 'connecting' ? '连接中' : '未连接',
      state.wsState === 'connecting' ? 'working' : 'idle');
    return;
  }
  if (!state.connectedIntent) {
    setGlobalState('未连接');
    return;
  }
  if (state.mediaState === 'playing') setGlobalState('在线', 'online');
  else if (state.mediaState === 'error') setGlobalState('失败', 'error');
  else setGlobalState('连接中', 'working');
}

function updateMetrics() {
  if (state.viewMode === 'replay') return;
  const st = state.stats;
  if (state.mediaState === 'playing') {
    $('metricVideo').textContent = '接收中';
    const w = st.w || $('v').videoWidth;
    const h = st.h || $('v').videoHeight;
    $('metricSize').textContent = w && h ? `${w}×${h}` : '—';
    $('metricData').textContent = st.kbps ? `${st.kbps} kbps` : '—';
  } else if (state.mediaState === 'connecting') {
    $('metricVideo').textContent = '连接中';
    $('metricData').textContent = '未连接';
  } else if (state.mediaState === 'error') {
    $('metricVideo').textContent = '异常';
    $('metricData').textContent = '未连接';
  } else {
    $('metricVideo').textContent = '未接收';
    $('metricSize').textContent = '—';
    $('metricData').textContent = '未连接';
  }
}

function resetReplayMetrics() {
  $('metricVideo').textContent = '回放中';
  $('metricSize').textContent = '—';
  $('metricObjects').textContent = '0';
  $('metricData').textContent = '录像';
}

function clearObjects() {
  state.objects = 0;
  $('metricObjects').textContent = '0';
  const canvas = $('c');
  const ctx = canvas.getContext('2d');
  ctx.clearRect(0, 0, canvas.width, canvas.height);
}

// ── 流目录与当前通道 ──────────────────────────────────────────────────────

function streamKeyOf(s) {
  return `${s.app}/${s.stream}`;
}

function normalizeStream(s) {
  return {
    app: s.app,
    stream: s.stream,
    deviceId: s.deviceId || '',
    state: s.state || 'idle',
    pushing: !!s.pushing || s.state === 'pushing',
    online: typeof s.online === 'boolean' ? s.online : null,
    p2p: !!s.p2p,
    codecs: s.codecs || {},
    ai: s.ai || {},
    watchers: s.watchers || 0,
  };
}

function currentStream() {
  const list = state.streams;
  if (!list.length) return null;
  if (state.room) {
    const hit = list.find((s) => streamKeyOf(s) === state.room);
    if (hit) return hit;
  }
  return (
    list.find((s) => s.pushing) ||
    list.find((s) => s.stream === 'main') ||
    list[0]
  );
}

function syncRoomField() {
  const cur = currentStream();
  if (cur && !state.room) state.room = streamKeyOf(cur);
  if (cur && state.room && !state.streams.some((s) => streamKeyOf(s) === state.room)) {
    state.room = streamKeyOf(cur);
  }
  $('room').value = state.room || '';
  const proto = location.protocol === 'https:' ? 'wss' : 'ws';
  $('wsUrl').value = `${proto}://${location.host}/ws`;
}

function applyStreamList(rawList, merge = false) {
  const list = (rawList || []).map(normalizeStream);
  if (!merge) {
    state.streams = list;
  } else {
    const byKey = new Map(state.streams.map((s) => [streamKeyOf(s), s]));
    for (const s of list) {
      const old = byKey.get(streamKeyOf(s));
      if (old) {
        old.state = s.state;
        old.pushing = s.pushing;
        old.p2p = s.p2p;
        old.codecs = s.codecs;
        old.ai = s.ai;
        old.watchers = s.watchers;
        old.deviceId = s.deviceId || old.deviceId;
      } else {
        state.streams.push(s);
        byKey.set(streamKeyOf(s), s);
      }
    }
  }
  syncRoomField();
  updateDeviceStatus();
  updateMetrics();
  // 观看中且当前通道变化/出现时自动续播。
  if (state.connectedIntent && state.viewMode === 'live') {
    const cur = currentStream();
    if (cur && cur.pushing && !player.active) {
      startLive();
    }
  }
}

function updateDeviceStatus() {
  const cur = currentStream();
  if (!cur) {
    setStatus('device', '未发现', 'idle');
    return;
  }
  if (cur.pushing) {
    setStatus('device', '在线', 'online');
  } else if (state.connectedIntent && state.viewMode === 'live') {
    setStatus('device', '等待推流', 'working');
  } else if (state.wsState !== 'connected') {
    setStatus('device', '等待连接', 'working');
  } else {
    setStatus('device', '离线', 'error');
  }
}

// ── 实时预览（WHEP）───────────────────────────────────────────────────────

const ws = new SignalClient();

const player = new LivePlayer({
  video: $('v'),
  canvas: $('c'),
  msgEl: null,
  ws,
  onStats: (s) => {
    state.stats = s;
    updateMetrics();
  },
  onMediaState: (st) => {
    const prev = state.mediaState;
    state.mediaState = st;
    if (prev !== st) {
      if (st === 'playing') {
        log('success', '实时画面已开始');
        $('v').muted = state.audioMuted;
        $('v').play().catch(() => {});
        hideEmpty();
        if (state.viewMode === 'live') $('liveBadge').classList.add('visible');
        setStatus('ice', '已连接', 'online');
        updateTalkButtons();
      } else if (st === 'connecting') {
        setStatus('ice', '连接中', 'working');
      } else if (st === 'error') {
        log('error', '实时画面异常');
        setStatus('ice', '连接失败', 'error');
      } else if (st === 'idle') {
        setStatus('ice', '未建立', 'idle');
      }
    }
    updatePill();
    updateMetrics();
    updateDeviceStatus();
  },
  onDetect: (count) => {
    state.objects = count;
    if (state.viewMode !== 'live') return;
    $('metricObjects').textContent = String(count);
    setStatus('ai', '运行中', 'online');
    if (!state.firstDetectLogged) {
      state.firstDetectLogged = true;
      log('success', '收到首帧检测结果');
    }
  },
});

function startLive() {
  if (state.viewMode !== 'live') return;
  const cur = currentStream();
  if (!cur) {
    log('warn', '未发现可用设备流');
    showEmpty('未发现设备');
    return;
  }
  state.room = streamKeyOf(cur);
  $('room').value = state.room;
  state.firstDetectLogged = false;
  $('metricObjects').textContent = '0';
  setStatus('ai', '等待数据', 'working');
  setStatus('device', '等待推流', 'working');
  setEmptyMsg('连接中…');
  log('info', '开始观看：', state.room);
  player.start(cur.app, cur.stream);
  updateTalkButtons();
}

function setEmptyMsg(title) {
  showEmpty(title);
}

function stopLive(quiet = false) {
  const wasActive = player.active || state.mediaState !== 'idle';
  player.stop(quiet);
  clearObjects();
  $('liveBadge').classList.remove('visible');
  setStatus('ai', '未连接', 'idle');
  setStatus('ice', '未建立', 'idle');
  $('metricVideo').textContent = '未接收';
  $('metricSize').textContent = '—';
  $('metricData').textContent = '未连接';
  updateTalkButtons();
  return wasActive;
}

// ── 控制（对讲）───────────────────────────────────────────────────────────

const control = new ControlClient({
  ws,
  getStream: () => {
    const cur = currentStream();
    return cur ? { app: cur.app, stream: cur.stream } : null;
  },
  logEl: null,
});

function updateTalkButtons() {
  const canTalk = state.viewMode === 'live' && state.connectedIntent &&
    state.wsState === 'connected' && !!currentStream();
  $('talk').disabled = !canTalk;
  $('talkSide').disabled = !canTalk;
  if (!canTalk && state.talkEnabled) setTalkUi(false);
}

function setTalkUi(enabled) {
  state.talkEnabled = enabled;
  $('talk').classList.toggle('active', enabled);
  $('talkSide').classList.toggle('active', enabled);
  const label = enabled ? '结束对讲' : '对讲';
  $('talk').setAttribute('aria-label', label);
  $('talk').dataset.tip = label;
  $('talk').title = label;
  $('talkSide').setAttribute('aria-label', label);
}

async function toggleTalk() {
  if (!state.connectedIntent || state.viewMode !== 'live') {
    log('warn', '请先观看实时画面');
    return;
  }
  if (!state.talkEnabled) {
    log('info', '请求开启对讲');
    const res = await control.send('talk', { action: 'start' });
    if (!res.ok) {
      log('error', res.error === 'unsupported' ? '设备不支持对讲' : `对讲失败：${res.error}`);
      return;
    }
    setTalkUi(true);
    log('success', '对讲已开启');
  } else {
    const res = await control.send('talk', { action: 'stop' });
    setTalkUi(false);
    if (res.ok) log('info', '对讲已关闭');
    else log('warn', `对讲关闭失败：${res.error}`);
  }
}

// ── 静音 / 全屏 ───────────────────────────────────────────────────────────

function setMuteUi(muted) {
  state.audioMuted = muted;
  $('muteSide').classList.toggle('active', muted);
  $('muteSide').setAttribute('aria-label', muted ? '取消静音' : '静音');
  if (state.viewMode === 'replay') {
    $('v').muted = true;
  } else {
    $('v').muted = muted;
  }
}

function requestFullscreen() {
  const target = $('stage');
  const request = target.requestFullscreen || target.webkitRequestFullscreen;
  if (request) {
    const result = request.call(target);
    result?.catch?.((error) => log('warn', '无法进入全屏：', error));
  } else {
    log('warn', '当前浏览器不支持全屏');
  }
}

// ── 回放 ──────────────────────────────────────────────────────────────────

const playback = new PlaybackController({
  video: $('v'),
  daySelect: $('replayDay'),
  statusEl: $('replayStatus'),
  getChannel: () => {
    const cur = currentStream();
    return cur ? cur.stream : '';
  },
  onLog: log,
  onEmpty: (text) => {
    if (text === null) hideEmpty();
    else showEmpty(text);
  },
  onPlaying: (playing) => {
    if (state.viewMode === 'replay') {
      setGlobalState('回放', playing ? 'online' : 'working');
    }
  },
});

// ── 视图切换 ──────────────────────────────────────────────────────────────

function updateButton() {
  const go = $('go');
  const replay = state.viewMode === 'replay';
  const disconnect = state.connectedIntent && !replay;
  go.classList.toggle('disconnect', disconnect);
  $('talk').hidden = replay;
  $('talkSide').hidden = replay;
  $('talkSide').disabled = replay || !state.connectedIntent;
  if (replay) {
    go.setAttribute('aria-label', '刷新回放列表');
    go.innerHTML =
      `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="M20 12a8 8 0 1 1-2.2-5.5"/><path d="M20 4v6h-6"/></svg><span id="goLabel">刷新</span>`;
  } else if (disconnect) {
    go.setAttribute('aria-label', '断开连接');
    go.innerHTML =
      `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="M8 8l8 8M16 8l-8 8"/><circle cx="12" cy="12" r="8.5"/></svg><span id="goLabel">断开</span>`;
  } else {
    go.setAttribute('aria-label', '开始观看');
    go.innerHTML =
      `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><circle cx="12" cy="12" r="8.5"/><path d="m10 8.8 6 3.2-6 3.2z" fill="currentColor" stroke="none"/></svg><span id="goLabel">观看</span>`;
  }
}

function disconnect(reason = '用户主动断开') {
  state.connectedIntent = false;
  stopLive();
  updateButton();
  updateDeviceStatus();
  updatePill();
  showEmpty('等待连接');
  if (reason) log('info', reason);
}

function setViewMode(mode) {
  if (mode === state.viewMode) return;
  state.viewMode = mode;
  const replay = mode === 'replay';
  $('modeLive').classList.toggle('active', !replay);
  $('modeReplay').classList.toggle('active', replay);
  $('modeLive').setAttribute('aria-selected', String(!replay));
  $('modeReplay').setAttribute('aria-selected', String(replay));
  $('replayBar').classList.toggle('hidden', !replay);
  $('c').style.display = replay ? 'none' : '';
  $('liveBadge').classList.remove('visible');

  if (replay) {
    if (state.connectedIntent) disconnect('切换到回放');
    clearObjects();
    setStatus('ai', '未连接', 'idle');
    setStatus('ice', '未建立', 'idle');
    setStatus('device', '等待连接', 'working');
    $('metricVideo').textContent = '回放中';
    $('metricSize').textContent = '—';
    $('metricData').textContent = '录像';
    setGlobalState('回放', 'working');
    showEmpty('正在加载录像…');
    updateButton();
    updateTalkButtons();
    playback.open();
  } else {
    playback.close();
    $('v').srcObject = null;
    $('v').muted = state.audioMuted;
    clearObjects();
    $('metricVideo').textContent = '未接收';
    $('metricSize').textContent = '—';
    $('metricData').textContent = '未连接';
    setGlobalState('未连接');
    showEmpty('等待连接');
    updateButton();
    updateTalkButtons();
    updateDeviceStatus();
    updatePill();
  }
}

// ── 令牌 ──────────────────────────────────────────────────────────────────

function showTokenField() {
  $('tokenField').hidden = false;
  $('tokenHint').hidden = false;
  $('tokenInput').focus();
}

function hideTokenField() {
  $('tokenField').hidden = true;
  $('tokenHint').hidden = true;
}

// ── 信令事件 ──────────────────────────────────────────────────────────────

function setupSignal() {
  ws.addEventListener('state', (ev) => {
    const st = ev.detail.state;
    const detail = ev.detail.detail || '';
    if (st === state.wsState) return;
    state.wsState = st;
    if (st === 'connected') {
      setStatus('ws', '已连接', 'online');
      log('success', '信令服务已连接');
      hideTokenField();
      ws.request('viewer.list', {}, 4000)
        .then((resp) => {
          if (resp.payload && resp.payload.streams) {
            applyStreamList(resp.payload.streams, true);
          }
          refreshStreams();
        })
        .catch(() => {});
      if (state.connectedIntent && state.viewMode === 'live') {
        // live.js 会在信令重连后自动重新订阅，这里只更新状态。
        log('info', '信令已恢复，等待画面恢复');
      }
    } else if (st === 'connecting') {
      setStatus('ws', '连接中', 'working');
      log('info', '正在连接信令服务');
    } else {
      setStatus('ws', '未连接', 'idle');
      if (state.connectedIntent && state.viewMode === 'live') {
        log('warn', detail ? `信令已断开：${detail}` : '信令连接已断开，正在重连');
        showEmpty('信令断开，正在重连…');
      }
    }
    updatePill();
    updateDeviceStatus();
    updateTalkButtons();
  });

  ws.addEventListener('message', (ev) => {
    const msg = ev.detail;
    if (!msg || !msg.type) return;
    const p = msg.payload || {};
    if (msg.type === 'stream.state') {
      const item = state.streams.find((s) => s.app === p.app && s.stream === p.stream);
      if (item) {
        const wasPushing = item.pushing;
        item.state = p.state;
        item.pushing = p.state === 'pushing';
        if (item.pushing) item.online = true;
        if (wasPushing !== item.pushing) {
          log(item.pushing ? 'success' : 'warn',
            `流 ${p.app}/${p.stream} ${item.pushing ? '开始推流' : '已停止推流'}`);
          updateDeviceStatus();
          updateMetrics();
          if (state.connectedIntent && state.viewMode === 'live' && !item.pushing) {
            showEmpty('设备暂未推流，等待中…');
          }
        }
      }
    }
  });
}

// ── 数据刷新 ──────────────────────────────────────────────────────────────

async function refreshStreams() {
  let data;
  try {
    data = await api.streams();
  } catch (e) {
    if (/unauthorized|401/i.test(e.message || '')) {
      log('warn', '访问令牌无效或已过期，请重新填写');
      showTokenField();
    }
    return;
  }
  applyStreamList((data && data.streams) || [], false);
}

async function refreshHealth() {
  try {
    await api.health();
  } catch {
    /* 忽略 */
  }
}

// ── 交互面板 ──────────────────────────────────────────────────────────────

function setupControls() {
  $('go').addEventListener('click', () => {
    if (state.viewMode === 'replay') {
      playback.refresh();
      return;
    }
    if (state.connectedIntent) {
      disconnect();
      return;
    }
    if (!getToken()) {
      log('warn', '请先填写访问令牌');
      showTokenField();
      return;
    }
    state.connectedIntent = true;
    updateButton();
    updateTalkButtons();
    if (state.wsState !== 'connected') ws.connect();
    if (!state.streams.length) {
      refreshStreams().then(() => {
        log('info', '流目录已刷新');
        startLive();
      });
    } else {
      startLive();
    }
    updatePill();
  });

  $('modeLive').addEventListener('click', () => setViewMode('live'));
  $('modeReplay').addEventListener('click', () => setViewMode('replay'));

  $('talk').addEventListener('click', toggleTalk);
  $('talkSide').addEventListener('click', toggleTalk);

  $('muteSide').addEventListener('click', () => {
    setMuteUi(!state.audioMuted);
    log('info', state.audioMuted ? '已静音' : '已取消静音');
  });

  $('fullscreen').addEventListener('click', requestFullscreen);
  $('fullscreenSide').addEventListener('click', requestFullscreen);

  $('clearLog').addEventListener('click', () => {
    logRecords = [];
    $('log').textContent = '';
  });

  $('copyLog').addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(logRecords.join('\n'));
      log('success', '日志已复制');
    } catch (error) {
      log('warn', '复制失败：', error);
    }
  });

  $('tokenInput').addEventListener('keydown', (e) => {
    if (e.key !== 'Enter') return;
    const v = $('tokenInput').value.trim();
    if (!v) return;
    setToken(v);
    location.replace(location.pathname);
  });

  $('v').addEventListener('loadedmetadata', () => {
    const width = $('v').videoWidth;
    const height = $('v').videoHeight;
    if (!width || !height) return;
    if (state.viewMode === 'live') {
      $('stage').style.aspectRatio = `${width} / ${height}`;
      $('metricSize').textContent = `${width}×${height}`;
    }
  });
}

// ── 启动 ──────────────────────────────────────────────────────────────────

setupControls();
setupSignal();
setMuteUi(false);

const urlRoom = new URLSearchParams(location.search).get('room');
if (urlRoom) state.room = urlRoom;
syncRoomField();

(async function boot() {
  log('info', '页面已就绪');
  if (!getToken()) {
    showTokenField();
    log('warn', '缺少访问令牌，请填写 viewer token 后按回车');
    updateButton();
    updatePill();
    updateDeviceStatus();
    return;
  }
  await refreshStreams();
  await refreshHealth();
  ws.connect();
  setInterval(refreshStreams, 10000);
  setInterval(refreshHealth, 15000);
  if (location.hash === '#replay') {
    setViewMode('replay');
  }
})();

window.addEventListener('beforeunload', () => {
  try { ws.close(); } catch (_) {}
  try { player.stop(true); } catch (_) {}
  try { playback.close(); } catch (_) {}
});

// 清掉 URL 上的 ?token= 参数，避免刷新后仍留在地址栏/历史里。
if (new URLSearchParams(location.search).has('token') && getToken()) {
  log('info', '令牌已保存到本机浏览器');
  history.replaceState(null, '', location.pathname + location.hash);
}
