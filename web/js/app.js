// app.js：页面入口。负责令牌、信令连接、流选择、三个 Tab（预览/回放/控制）的装配。

import { api, getToken, setToken, clearToken } from './api.js';
import { SignalClient } from './ws.js';
import { LivePlayer } from './live.js';
import { PlaybackPanel } from './playback.js';
import { ControlPanel } from './control.js';

const $ = (id) => document.getElementById(id);
const STREAM_KEY = 'zcloud.stream';

const state = {
  streams: [], // [{app, stream, deviceId, state, pushing, p2p, codecs, ai, watchers}]
  currentKey: localStorage.getItem(STREAM_KEY) || '',
};

// ── 令牌栏 ────────────────────────────────────────────────────────────────

function setupTokenBar() {
  const bar = $('tokenBar');
  const input = $('tokenInput');
  $('btnToken').addEventListener('click', () => {
    bar.classList.toggle('hidden');
    if (!bar.classList.contains('hidden')) input.focus();
  });
  $('tokenSave').addEventListener('click', () => {
    const v = input.value.trim();
    if (!v) return;
    setToken(v);
    // 清掉 URL 上的 ?token= 再刷新，统一以 localStorage 为准。
    location.replace(location.pathname);
  });
  $('tokenClear').addEventListener('click', () => {
    clearToken();
    location.replace(location.pathname);
  });
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') $('tokenSave').click();
  });
  if (!getToken()) {
    bar.classList.remove('hidden');
  }
}

// ── 流选择与状态徽标 ──────────────────────────────────────────────────────

function currentStream() {
  return state.streams.find((s) => `${s.app}/${s.stream}` === state.currentKey) || null;
}

function updateStreamSelect() {
  const sel = $('streamSelect');
  if (!state.streams.length) {
    sel.innerHTML = '<option value="">（暂无在线设备）</option>';
    state.currentKey = '';
    $('streamState').className = 'badge state-idle';
    $('streamState').textContent = '--';
    $('streamMeta').textContent = '';
    return;
  }
  const exists = state.streams.some((s) => `${s.app}/${s.stream}` === state.currentKey);
  if (!exists) state.currentKey = `${state.streams[0].app}/${state.streams[0].stream}`;
  sel.innerHTML = state.streams
    .map((s) => {
      const key = `${s.app}/${s.stream}`;
      const label = `${s.deviceId || '未命名设备'} · ${key}`;
      return `<option value="${escapeAttr(key)}"${key === state.currentKey ? ' selected' : ''}>${escapeHtml(label)}</option>`;
    })
    .join('');
  updateStreamBadge();
}

function updateStreamBadge() {
  const cur = currentStream();
  const stateEl = $('streamState');
  const metaEl = $('streamMeta');
  if (!cur) {
    stateEl.className = 'badge state-idle';
    stateEl.textContent = '--';
    metaEl.textContent = '';
    return;
  }
  const st = cur.state || 'idle';
  stateEl.className = `badge state-${st}`;
  stateEl.textContent = st;
  const codecs = cur.codecs || {};
  const parts = [
    cur.deviceId || '',
    `${codecs.video || '?'}/${codecs.audio || '?'}`,
    `观看 ${cur.watchers != null ? cur.watchers : '-'}`,
  ];
  if (cur.p2p) parts.push('P2P');
  if (cur.ai && cur.ai.detect) parts.push('AI');
  metaEl.textContent = parts.filter(Boolean).join(' · ');
}

function setStreams(list) {
  state.streams = normalizeStreams(list);
  updateStreamSelect();
  playback.setChannels(state.streams);
}

function normalizeStreams(list) {
  if (!Array.isArray(list)) return [];
  return list.map((s) => ({
    app: s.app,
    stream: s.stream,
    deviceId: s.deviceId || '',
    state: s.state || 'idle',
    pushing: !!s.pushing,
    p2p: !!s.p2p,
    codecs: s.codecs || {},
    ai: s.ai || {},
    watchers: s.watchers || 0,
  }));
}

// ── 健康检查 ──────────────────────────────────────────────────────────────

async function refreshHealth() {
  try {
    const h = await api.health();
    const mediaOk = !!(h.media && h.media.ok);
    $('mediaDot').className = 'dot ' + (mediaOk ? 'ok' : 'bad');
    $('mediaText').textContent = mediaOk ? '媒体正常' : '媒体异常';
    if (h.version) $('verText').textContent = ' v' + h.version;
  } catch {
    $('mediaDot').className = 'dot bad';
    $('mediaText').textContent = '服务不可达';
  }
}

async function refreshStreamsViaAPI() {
  try {
    const data = await api.streams();
    setStreams((data && data.streams) || []);
  } catch {
    /* 无令牌/未连接时忽略，等信令连上后用 viewer.list 刷新 */
  }
}

// ── Tabs ──────────────────────────────────────────────────────────────────

function setupTabs() {
  const tabs = document.querySelectorAll('.tab');
  tabs.forEach((tab) => {
    tab.addEventListener('click', () => {
      tabs.forEach((t) => t.classList.toggle('active', t === tab));
      document.querySelectorAll('.panel').forEach((p) => {
        p.classList.toggle('active', p.id === 'panel-' + tab.dataset.tab);
      });
      if (tab.dataset.tab === 'playback' && !playback.items.length) playback.query();
    });
  });
}

function escapeHtml(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');
}
function escapeAttr(s) {
  return escapeHtml(s);
}

// ── 装配 ──────────────────────────────────────────────────────────────────

setupTokenBar();
setupTabs();

const ws = new SignalClient();

const player = new LivePlayer({
  video: $('liveVideo'),
  canvas: $('aiCanvas'),
  emptyEl: $('liveEmpty'),
  msgEl: $('liveMsg'),
  statsEl: $('liveStats'),
  aiToggle: $('aiToggle'),
  ws,
});

const playback = new PlaybackPanel({
  channelEl: $('pbChannel'),
  dateEl: $('pbDate'),
  queryBtn: $('pbQuery'),
  speedEl: $('pbSpeed'),
  infoEl: $('pbInfo'),
  timelineEl: $('pbTimeline'),
  listEl: $('pbList'),
  video: $('pbVideo'),
  emptyEl: $('pbEmpty'),
  msgEl: $('pbMsg'),
});

new ControlPanel({
  ws,
  getStream: () => {
    const cur = currentStream();
    return cur ? { app: cur.app, stream: cur.stream } : null;
  },
  logEl: $('controlLog'),
});

// 流选择
$('streamSelect').addEventListener('change', (e) => {
  state.currentKey = e.target.value;
  localStorage.setItem(STREAM_KEY, state.currentKey);
  updateStreamBadge();
  if (player.active) {
    const cur = currentStream();
    if (cur) player.start(cur.app, cur.stream);
    else player.stop();
  }
});

// 预览按钮
$('btnLiveStart').addEventListener('click', () => {
  const cur = currentStream();
  if (!cur) {
    $('liveMsg').textContent = '请先选择设备流';
    return;
  }
  $('btnLiveStop').disabled = false;
  player.start(cur.app, cur.stream).finally(() => {
    $('btnLiveStop').disabled = !player.active;
  });
});
$('btnLiveStop').addEventListener('click', () => {
  player.stop();
  $('btnLiveStop').disabled = true;
});

// 信令状态与消息
ws.addEventListener('state', (ev) => {
  const st = ev.detail.state;
  const dot = $('wsDot');
  const txt = $('wsText');
  if (st === 'connected') {
    dot.className = 'dot ok';
    txt.textContent = '信令已连接';
    // 连上后拉流目录（viewer.list → stream.list）。
    ws.request('viewer.list', {}, 4000)
      .then((resp) => {
        if (resp.payload && resp.payload.streams) setStreams(resp.payload.streams);
      })
      .catch(() => {});
  } else if (st === 'connecting') {
    dot.className = 'dot warn';
    txt.textContent = '信令连接中…';
  } else {
    dot.className = 'dot bad';
    txt.textContent = ev.detail.detail || '信令未连接';
  }
});

ws.addEventListener('message', (ev) => {
  const msg = ev.detail;
  if (!msg || !msg.type) return;
  const p = msg.payload || {};
  if (msg.type === 'stream.state') {
    const item = state.streams.find((s) => s.app === p.app && s.stream === p.stream);
    if (item) {
      item.state = p.state;
      item.pushing = p.state === 'pushing';
      updateStreamBadge();
    }
  }
});

// 启动
(async function boot() {
  if (!getToken()) {
    // 没令牌时只做一次健康探测（会 401，属于预期）。
    return;
  }
  await refreshStreamsViaAPI();
  ws.connect();
  refreshHealth();
  setInterval(refreshHealth, 10000);
})();
