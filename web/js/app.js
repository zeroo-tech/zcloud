// app.js：页面入口（C 端观看页）。
// 负责：令牌、信令连接、设备/画质选择、实时预览装配、回放抽屉、设置抽屉、
// 云台/对讲/AI 规则控制、截图/本地录屏/全屏/画中画，以及顶部状态与诊断信息。

import { api, getToken, setToken, clearToken } from './api.js';
import { SignalClient } from './ws.js';
import { LivePlayer } from './live.js';
import { PlaybackPanel } from './playback.js';
import { ControlClient } from './control.js';
import { escapeHtml, fmtFull, toast, downloadBlob } from './ui.js';

const $ = (id) => document.getElementById(id);
const DEVICE_KEY = 'zcloud.device';
const QUALITY_KEY = 'zcloud.quality';

const state = {
  streams: [], // [{app, stream, deviceId, state, pushing, online, p2p, codecs, ai, watchers}]
  deviceId: localStorage.getItem(DEVICE_KEY) || '',
  quality: localStorage.getItem(QUALITY_KEY) || 'main',
  wsState: 'disconnected',
  liveMediaState: 'idle',
  liveKey: '', // 当前正在播放的 app/stream
  stats: { kbps: 0, fps: 0, w: 0, h: 0, lost: 0, rttMs: null },
  version: '',
  offlineSince: 0,
  muted: true,
  drawerView: '', // '' | 'playback' | 'settings'
};

// ── 设备与流模型 ──────────────────────────────────────────────────────────

function normalizeStream(s) {
  return {
    app: s.app,
    stream: s.stream,
    deviceId: s.deviceId || '',
    state: s.state || 'idle',
    pushing: !!s.pushing,
    online: typeof s.online === 'boolean' ? s.online : null,
    p2p: !!s.p2p,
    codecs: s.codecs || {},
    ai: s.ai || {},
    watchers: s.watchers || 0,
  };
}

function deviceKeyOf(s) {
  return s.deviceId || s.app;
}

function devices() {
  const map = new Map();
  for (const s of state.streams) {
    const key = deviceKeyOf(s);
    if (!map.has(key)) map.set(key, { key, name: key, streams: [] });
    map.get(key).streams.push(s);
  }
  return [...map.values()];
}

function currentDevice() {
  const list = devices();
  return list.find((d) => d.key === state.deviceId) || list[0] || null;
}

/** 当前设备在所选画质下实际使用的流（无该画质则回退 main / 第一条）。 */
function currentStream() {
  const dev = currentDevice();
  if (!dev) return null;
  return (
    dev.streams.find((s) => s.stream === state.quality) ||
    dev.streams.find((s) => s.stream === 'main') ||
    dev.streams[0] ||
    null
  );
}

function isDeviceOnline(dev) {
  return dev.streams.some((s) => s.online === true || s.pushing || s.state === 'pushing');
}

function isDeviceOffline(dev) {
  // 所有流的 online 都明确为 false 且未在推流 → 判定离线。
  return dev.streams.every((s) => s.online === false && !s.pushing && s.state !== 'pushing');
}

// ── 顶部：设备选择器 ──────────────────────────────────────────────────────

function renderDeviceMenu() {
  const menu = $('deviceMenu');
  const list = devices();
  if (!list.length) {
    menu.innerHTML = '<div class="menu-empty">暂无在线设备</div>';
    return;
  }
  const cur = currentDevice();
  menu.innerHTML = list
    .map((d) => {
      const online = isDeviceOnline(d);
      const active = cur && d.key === cur.key ? ' active' : '';
      const n = d.streams.length;
      return (
        `<button class="menu-item${active}" data-device="${escapeHtml(d.key)}" type="button">` +
        `<span class="dev-dot ${online ? 'online' : 'offline'}"></span>` +
        `<span class="menu-item-main">` +
        `<span class="menu-item-name">${escapeHtml(d.name)}</span>` +
        `<span class="menu-item-sub">${online ? '在线' : '离线'} · ${n} 路流</span>` +
        `</span></button>`
      );
    })
    .join('');
  menu.querySelectorAll('.menu-item').forEach((el) => {
    el.addEventListener('click', () => {
      selectDevice(el.dataset.device);
      $('deviceMenu').classList.add('hidden');
    });
  });
}

function updateDeviceButton() {
  const dev = currentDevice();
  const dot = $('deviceDot');
  const name = $('deviceName');
  if (!dev) {
    name.textContent = '暂无设备';
    dot.className = 'dev-dot offline';
    return;
  }
  name.textContent = dev.name;
  dot.className = 'dev-dot ' + (isDeviceOnline(dev) ? 'online' : 'offline');
}

function selectDevice(key) {
  if (!key || key === state.deviceId) return;
  state.deviceId = key;
  localStorage.setItem(DEVICE_KEY, key);
  playback.close();
  refreshPlaybackIfOpen();
  updateDeviceUI();
  syncLive(true);
}

function updateQualityButtons() {
  const cur = currentStream();
  const actual = cur ? (cur.stream === 'sub' ? 'sub' : 'main') : state.quality;
  document.querySelectorAll('.quality-btn').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.quality === actual);
  });
}

function updateDeviceUI() {
  updateDeviceButton();
  renderDeviceMenu();
  updateQualityButtons();
  updateDiag();
  updateStatus();
  updateOffline();
}

// ── 顶部：状态胶囊与诊断 ──────────────────────────────────────────────────

function updateStatus() {
  const pill = $('statusPillBtn');
  const text = $('statusPillText');
  const dev = currentDevice();
  let label = '未连接';
  let cls = 'off';
  if (playback.isActive) {
    label = '回放中';
    cls = 'play';
  } else if (state.wsState !== 'connected') {
    label = state.wsState === 'connecting' ? '连接中…' : '未连接';
    cls = state.wsState === 'connecting' ? 'warn' : 'off';
  } else if (!dev) {
    label = '暂无设备';
    cls = 'off';
  } else if (isDeviceOffline(dev)) {
    label = '已离线';
    cls = 'warn';
  } else if (state.liveMediaState === 'playing') {
    label = '实时中';
    cls = '';
  } else if (state.liveMediaState === 'error') {
    label = '画面异常';
    cls = 'warn';
  } else {
    label = '连接中…';
    cls = 'warn';
  }
  pill.className = 'status-pill' + (cls ? ' ' + cls : '');
  text.textContent = label;
}

function wsLabel() {
  if (state.wsState === 'connected') return '已连接';
  if (state.wsState === 'connecting') return '连接中';
  return '未连接';
}

function updateDiag() {
  const cur = currentStream();
  const dev = currentDevice();
  const st = state.stats;
  $('diagTransport').textContent = 'WebRTC (WHEP)';
  $('diagSignal').textContent = wsLabel();
  $('diagBitrate').textContent = st.kbps ? `${st.kbps} kbps` : '--';
  $('diagRes').textContent = st.w ? `${st.w}×${st.h} · ${st.fps} fps` : '--';
  $('diagRtt').textContent = st.rttMs != null ? `${st.rttMs} ms` : '--';

  // 高级诊断（工程师模式）
  $('advVersion').textContent = state.version ? 'v' + state.version : '--';
  $('advStreamPath').textContent = cur ? `${cur.app}/${cur.stream}` : '--';
  const codecs = cur && cur.codecs ? cur.codecs : {};
  $('advCodec').textContent = cur ? `${codecs.video || '?'} / ${codecs.audio || '?'}` : '--';
  let media = '空闲';
  if (playback.isActive) media = '回放中';
  else if (state.liveMediaState === 'playing') media = '播放中';
  else if (state.liveMediaState === 'connecting') media = '连接中';
  else if (state.liveMediaState === 'error') media = '异常';
  $('advMediaState').textContent = media;
  $('advSignal').textContent = `${wsLabel()}${cur ? ' · 流 ' + cur.state : ''}${dev && isDeviceOffline(dev) ? ' · 设备离线' : ''}`;
}

function updateOffline() {
  const overlay = $('offlineOverlay');
  const dev = currentDevice();
  const offline = !!dev && isDeviceOffline(dev);
  if (!offline) {
    state.offlineSince = 0;
    overlay.classList.add('hidden');
    return;
  }
  if (!state.offlineSince) state.offlineSince = Date.now();
  // 离线判定加 5s 缓冲，避免设备重连/启动瞬间闪烁。
  overlay.classList.toggle('hidden', Date.now() - state.offlineSince < 5000);
}

// ── 实时预览装配 ──────────────────────────────────────────────────────────

const ws = new SignalClient();

const player = new LivePlayer({
  video: $('liveVideo'),
  canvas: $('aiCanvas'),
  msgEl: $('stageMsg'),
  aiBtn: $('aiBoxToggle'),
  aiDot: $('aiBoxStateDot'),
  ws,
  onStats: (s) => {
    state.stats = s;
    updateDiag();
  },
  onMediaState: (st) => {
    state.liveMediaState = st;
    updateStatus();
    updateDiag();
  },
});

function syncLive(force = false) {
  const cur = currentStream();
  if (!cur) {
    if (player.active) player.stop();
    state.liveKey = '';
    return;
  }
  const key = `${cur.app}/${cur.stream}`;
  if (state.wsState !== 'connected') return;
  if (!force && key === state.liveKey && player.active) return;
  state.liveKey = key;
  state.offlineSince = 0;
  $('offlineOverlay').classList.add('hidden');
  player.start(cur.app, cur.stream);
}

// ── 回放面板 ──────────────────────────────────────────────────────────────

const playback = new PlaybackPanel({
  video: $('pbVideo'),
  dateLabel: $('currentDateLabel'),
  prevDayBtn: $('prevDayBtn'),
  nextDayBtn: $('nextDayBtn'),
  timelineEl: $('timelineBar'),
  infoEl: $('pbInfo'),
  listEl: $('clipList'),
  msgEl: $('pbMsg'),
  speedBtns: document.querySelectorAll('.speed-btn'),
  playPauseBtn: $('pbPlayPauseBtn'),
  track: $('pbTrack'),
  fill: $('pbFill'),
  timeLabel: $('pbTimeLabel'),
  banner: $('playbackBanner'),
  bannerTime: $('playbackBannerTime'),
  getChannel: () => {
    const cur = currentStream();
    return cur ? cur.stream : '';
  },
  onActiveChange: (active) => {
    const shell = $('videoShell');
    shell.classList.toggle('mode-playback', active);
    $('pbVideo').classList.toggle('hidden', !active);
    $('liveVideo').classList.toggle('hidden', active);
    $('aiCanvas').classList.toggle('hidden', active);
    $('playbackBanner').classList.toggle('hidden', !active);
    $('playbackProgressBar').classList.toggle('hidden', !active);
    $('aiBoxToggle').classList.toggle('hidden', active);
    document.querySelector('.ptz-wrap').classList.toggle('hidden', active);
    $('stageMsg').classList.add('hidden');
    // 回放时静音直播画面，避免两路声音叠加。
    $('liveVideo').muted = active ? true : state.muted;
    updateStatus();
    updateDiag();
  },
});

// ── 控制 ──────────────────────────────────────────────────────────────────

const control = new ControlClient({
  ws,
  getStream: () => {
    const cur = currentStream();
    return cur ? { app: cur.app, stream: cur.stream } : null;
  },
  logEl: $('receiptLog'),
});

function reportControlResult(res, fallbackMsg) {
  if (res.ok) return;
  if (res.error === 'unsupported') toast('设备暂不支持该控制', 'err');
  else if (res.error === 'no-stream') toast('请先选择设备', 'err');
  else toast(fallbackMsg || '控制失败：' + (res.error || '未知错误'), 'err');
}

// 云台
function setupPtz() {
  const panel = $('ptzPanel');
  $('ptzToggleBtn').addEventListener('click', () => panel.classList.toggle('hidden'));
  $('closePtzBtn').addEventListener('click', () => panel.classList.add('hidden'));
  panel.querySelectorAll('[data-ptz]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const key = btn.dataset.ptz;
      let payload;
      if (key === 'zoom-in' || key === 'zoom-out') {
        payload = { action: 'zoom', dir: key === 'zoom-in' ? 'in' : 'out' };
      } else {
        payload = { action: 'move', dir: key };
      }
      const res = await control.send('ptz', payload);
      if (!res.ok) reportControlResult(res, '云台控制失败：' + (res.error || ''));
    });
  });
  panel.querySelectorAll('[data-preset]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const res = await control.send('ptz', { action: 'preset', op: 'call', id: Number(btn.dataset.preset) || 1 });
      if (!res.ok) reportControlResult(res, '预置位调用失败：' + (res.error || ''));
    });
  });
}

// 对讲（按住说话）
function setupTalk() {
  const btn = $('talkBtn');
  const label = $('talkBtnLabel');
  let talking = false;

  const stop = () => {
    if (!talking) return;
    talking = false;
    btn.classList.remove('talking');
    label.textContent = '按住对讲';
    control.send('talk', { action: 'stop' });
  };

  btn.addEventListener('pointerdown', async (e) => {
    e.preventDefault();
    if (talking) return;
    if (state.wsState !== 'connected') {
      toast('信令未连接', 'err');
      return;
    }
    if (!window.isSecureContext) {
      toast('对讲需 HTTPS 页面授权麦克风（当前为 HTTP）', 'err');
      return;
    }
    talking = true;
    btn.classList.add('talking');
    label.textContent = '松开发送';
    const res = await control.send('talk', { action: 'start' });
    if (!res.ok) {
      if (res.error === 'unsupported') toast('设备暂不支持对讲', 'err');
      else if (res.error !== 'no-stream') toast('对讲失败：' + (res.error || ''), 'err');
      talking = false;
      btn.classList.remove('talking');
      label.textContent = '按住对讲';
    }
  });
  btn.addEventListener('pointerup', stop);
  btn.addEventListener('pointercancel', stop);
  btn.addEventListener('pointerleave', stop);
}

// AI 规则开关
function setupAiRules() {
  document.querySelectorAll('.ai-rule-input').forEach((el) => {
    el.addEventListener('change', async () => {
      const enabled = el.checked;
      const res = await control.send('ai', { action: 'set', rule: el.dataset.rule, enabled });
      if (!res.ok) {
        el.checked = !enabled;
        reportControlResult(res, '规则下发失败：' + (res.error || ''));
      }
    });
  });
}

// ── 底部控制栏 ────────────────────────────────────────────────────────────

function setupMute() {
  const btn = $('muteBtn');
  const use = btn.querySelector('use');
  const video = $('liveVideo');
  video.muted = state.muted;
  use.setAttribute('href', state.muted ? '#i-volume-x' : '#i-volume-2');
  btn.addEventListener('click', () => {
    state.muted = !state.muted;
    if (!playback.isActive) video.muted = state.muted;
    use.setAttribute('href', state.muted ? '#i-volume-x' : '#i-volume-2');
  });
}

function setupSnapshot() {
  $('snapshotBtn').addEventListener('click', () => {
    const video = playback.isActive ? $('pbVideo') : $('liveVideo');
    if (!video.videoWidth || !video.videoHeight) {
      toast('画面未就绪', 'err');
      return;
    }
    const canvas = document.createElement('canvas');
    canvas.width = video.videoWidth;
    canvas.height = video.videoHeight;
    try {
      canvas.getContext('2d').drawImage(video, 0, 0, canvas.width, canvas.height);
    } catch {
      toast('截图失败：画面受浏览器安全策略限制', 'err');
      return;
    }
    canvas.toBlob((blob) => {
      if (!blob) {
        toast('截图失败', 'err');
        return;
      }
      const dev = currentDevice();
      const ts = fmtFull(Date.now()).replace(/[-: ]/g, '');
      downloadBlob(blob, `${(dev && dev.name) || 'camera'}_${ts}.png`);
      const flash = $('shutterFlash');
      flash.classList.remove('flash');
      void flash.offsetWidth;
      flash.classList.add('flash');
      toast('截图已保存', 'ok');
    }, 'image/png');
  });
}

function setupLocalRecord() {
  const btn = $('recordBtn');
  const indicator = $('recIndicator');
  const timerEl = $('recTimer');
  let mr = null;
  let chunks = [];
  let startAt = 0;
  let recTimer = 0;

  const reset = () => {
    mr = null;
    chunks = [];
    btn.classList.remove('recording');
    indicator.classList.add('hidden');
    clearInterval(recTimer);
    recTimer = 0;
  };

  btn.addEventListener('click', () => {
    if (mr) {
      try {
        mr.stop();
      } catch {
        reset();
      }
      return;
    }
    if (playback.isActive) {
      toast('回放模式下不支持本地录屏', 'err');
      return;
    }
    const video = $('liveVideo');
    const src = video.srcObject;
    if (!src) {
      toast('画面未就绪', 'err');
      return;
    }
    if (!window.MediaRecorder) {
      toast('当前浏览器不支持本地录屏', 'err');
      return;
    }
    const stream = src instanceof MediaStream ? src : video.captureStream ? video.captureStream() : null;
    if (!stream) {
      toast('当前浏览器不支持本地录屏', 'err');
      return;
    }
    const mime = ['video/webm;codecs=vp8', 'video/webm;codecs=vp9', 'video/webm', 'video/mp4'].find((m) =>
      window.MediaRecorder.isTypeSupported(m)
    );
    try {
      mr = new window.MediaRecorder(stream, mime ? { mimeType: mime } : undefined);
    } catch (e) {
      toast('启动录屏失败：' + e.message, 'err');
      reset();
      return;
    }
    chunks = [];
    mr.ondataavailable = (e) => {
      if (e.data && e.data.size) chunks.push(e.data);
    };
    mr.onstop = () => {
      const type = (mr && mr.mimeType) || mime || 'video/webm';
      const blob = new Blob(chunks, { type });
      const ext = type.includes('mp4') ? 'mp4' : 'webm';
      const dev = currentDevice();
      const ts = fmtFull(Date.now()).replace(/[-: ]/g, '');
      reset();
      if (blob.size) {
        downloadBlob(blob, `${(dev && dev.name) || 'camera'}_${ts}.${ext}`);
        toast('本地录屏已保存', 'ok');
      }
    };
    mr.onerror = () => {
      reset();
      toast('本地录屏出错', 'err');
    };
    try {
      mr.start(1000);
    } catch (e) {
      toast('启动录屏失败：' + e.message, 'err');
      reset();
      return;
    }
    startAt = Date.now();
    btn.classList.add('recording');
    indicator.classList.remove('hidden');
    timerEl.textContent = '00:00';
    recTimer = setInterval(() => {
      const s = Math.floor((Date.now() - startAt) / 1000);
      timerEl.textContent = `${String(Math.floor(s / 60)).padStart(2, '0')}:${String(s % 60).padStart(2, '0')}`;
    }, 500);
  });
}

function setupFullscreenAndPip() {
  $('fullscreenBtn').addEventListener('click', () => {
    const shell = $('videoShell');
    if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
    else if (shell.requestFullscreen) shell.requestFullscreen().catch(() => toast('当前浏览器不支持全屏', 'err'));
    else toast('当前浏览器不支持全屏', 'err');
  });
  $('pipBtn').addEventListener('click', async () => {
    const video = playback.isActive ? $('pbVideo') : $('liveVideo');
    if (!document.pictureInPictureEnabled || !video.requestPictureInPicture) {
      toast('当前浏览器不支持画中画', 'err');
      return;
    }
    try {
      if (document.pictureInPictureElement) await document.exitPictureInPicture();
      else await video.requestPictureInPicture();
    } catch (e) {
      toast('画中画启动失败：' + e.message, 'err');
    }
  });
}

// ── 抽屉 ──────────────────────────────────────────────────────────────────

function refreshPlaybackIfOpen() {
  if (state.drawerView === 'playback' && $('sideDrawer').classList.contains('open')) playback.open();
}

function openDrawer(view) {
  state.drawerView = view;
  const drawer = $('sideDrawer');
  drawer.classList.add('open');
  $('drawerPlaybackContent').classList.toggle('hidden', view !== 'playback');
  $('drawerSettingsContent').classList.toggle('hidden', view !== 'settings');
  $('drawerTitle').textContent = view === 'playback' ? '录像回放' : '设置与诊断';
  const icon = document.querySelector('#sideDrawer .drawer-title use');
  if (icon) icon.setAttribute('href', view === 'playback' ? '#i-history' : '#i-settings');
  if (view === 'playback') playback.open();
  if (view === 'settings') {
    $('tokenInput').value = getToken();
    updateDiag();
  }
}

function closeDrawer() {
  const drawer = $('sideDrawer');
  if (!drawer.classList.contains('open')) return;
  drawer.classList.remove('open');
  if (state.drawerView === 'playback') playback.close();
  state.drawerView = '';
}

function setupDrawer() {
  $('closeDrawerBtn').addEventListener('click', closeDrawer);
  $('backToLiveBtn').addEventListener('click', closeDrawer);
  $('playbackDrawerBtn').addEventListener('click', () => {
    if (state.drawerView === 'playback' && $('sideDrawer').classList.contains('open')) closeDrawer();
    else openDrawer('playback');
  });
  $('settingsBtn').addEventListener('click', () => {
    if (state.drawerView === 'settings' && $('sideDrawer').classList.contains('open')) closeDrawer();
    else openDrawer('settings');
  });

  // 高级诊断折叠
  $('toggleAdvancedDiag').addEventListener('click', () => {
    const panel = $('advancedDiagPanel');
    const hidden = panel.classList.toggle('hidden');
    $('toggleAdvancedDiag').classList.toggle('open', !hidden);
  });
  $('clearReceiptBtn').addEventListener('click', () => control.clearLog());

  // 令牌
  $('tokenSave').addEventListener('click', () => {
    const v = $('tokenInput').value.trim();
    if (!v) {
      toast('请输入访问令牌', 'err');
      return;
    }
    setToken(v);
    // 清掉 URL 上的 ?token= 再刷新，统一以 localStorage 为准。
    location.replace(location.pathname);
  });
  $('tokenClear').addEventListener('click', () => {
    clearToken();
    location.replace(location.pathname);
  });
  $('tokenInput').addEventListener('keydown', (e) => {
    if (e.key === 'Enter') $('tokenSave').click();
  });
}

// ── 顶部交互 ──────────────────────────────────────────────────────────────

function setupHeader() {
  $('deviceBtn').addEventListener('click', (e) => {
    e.stopPropagation();
    $('deviceMenu').classList.toggle('hidden');
    $('diagPopover').classList.add('hidden');
  });
  $('statusPillBtn').addEventListener('click', (e) => {
    e.stopPropagation();
    $('diagPopover').classList.toggle('hidden');
    $('deviceMenu').classList.add('hidden');
  });
  $('closeDiagBtn').addEventListener('click', () => $('diagPopover').classList.add('hidden'));
  document.addEventListener('click', (e) => {
    const menu = $('deviceMenu');
    const pop = $('diagPopover');
    if (!menu.contains(e.target) && !$('deviceBtn').contains(e.target)) menu.classList.add('hidden');
    if (!pop.contains(e.target) && !$('statusPillBtn').contains(e.target)) pop.classList.add('hidden');
  });

  document.querySelectorAll('.quality-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      const q = btn.dataset.quality;
      const dev = currentDevice();
      if (!dev) {
        toast('暂无设备', 'err');
        return;
      }
      if (!dev.streams.some((s) => s.stream === q)) {
        toast(q === 'sub' ? '该设备未提供流畅流（sub）' : '该设备未提供高清流（main）', 'err');
        return;
      }
      if (q === state.quality && currentStream() && currentStream().stream === q) return;
      state.quality = q;
      localStorage.setItem(QUALITY_KEY, q);
      playback.close();
      refreshPlaybackIfOpen();
      updateQualityButtons();
      syncLive(true);
    });
  });

  $('retryConnectBtn').addEventListener('click', () => {
    $('offlineOverlay').classList.add('hidden');
    state.offlineSince = 0;
    refreshStreams().then(() => syncLive(true));
  });
}

// ── 数据刷新 ──────────────────────────────────────────────────────────────

async function refreshStreams() {
  let data;
  try {
    data = await api.streams();
  } catch {
    return; // 无令牌/服务不可达时忽略，等信令连上后刷新
  }
  const list = ((data && data.streams) || []).map(normalizeStream);
  state.streams = list;
  const devs = devices();
  if (!devs.some((d) => d.key === state.deviceId)) {
    state.deviceId = devs.length ? devs[0].key : '';
    if (state.deviceId) localStorage.setItem(DEVICE_KEY, state.deviceId);
  }
  updateDeviceUI();
  syncLive();
}

/** 用 viewer.list 的信令目录更新流状态（保留 /api/streams 给出的 online）。 */
function mergeViewerList(list) {
  if (!Array.isArray(list)) return;
  const byKey = new Map(state.streams.map((s) => [`${s.app}/${s.stream}`, s]));
  for (const raw of list) {
    const s = normalizeStream(raw);
    const key = `${s.app}/${s.stream}`;
    const old = byKey.get(key);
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
      byKey.set(key, s);
    }
  }
  const devs = devices();
  if (!devs.some((d) => d.key === state.deviceId)) {
    state.deviceId = devs.length ? devs[0].key : '';
    if (state.deviceId) localStorage.setItem(DEVICE_KEY, state.deviceId);
  }
  updateDeviceUI();
  syncLive();
}

async function refreshHealth() {
  try {
    const h = await api.health();
    if (h.version) state.version = h.version;
  } catch {
    /* 忽略，状态胶囊已反映连接状态 */
  }
  updateDiag();
}

// ── 信令事件 ──────────────────────────────────────────────────────────────

function setupSignal() {
  ws.addEventListener('state', (ev) => {
    state.wsState = ev.detail.state;
    updateStatus();
    updateDiag();
    if (ev.detail.state === 'connected') {
      ws.request('viewer.list', {}, 4000)
        .then((resp) => {
          if (resp.payload && resp.payload.streams) mergeViewerList(resp.payload.streams);
          refreshStreams();
        })
        .catch(() => {});
      state.liveKey = '';
      syncLive(true);
    } else if (ev.detail.state === 'disconnected') {
      state.liveKey = '';
      state.liveMediaState = 'idle';
      updateStatus();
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
        if (p.state === 'pushing') item.online = true;
        updateDeviceUI();
        syncLive();
      }
    }
  });
}

// ── 时钟 ──────────────────────────────────────────────────────────────────

function setupClock() {
  const tick = () => {
    $('liveTimestamp').textContent = fmtFull(Date.now());
    updateOffline();
  };
  tick();
  setInterval(tick, 1000);
}

// ── 启动 ──────────────────────────────────────────────────────────────────

setupHeader();
setupPtz();
setupTalk();
setupAiRules();
setupMute();
setupSnapshot();
setupLocalRecord();
setupFullscreenAndPip();
setupDrawer();
setupSignal();
setupClock();

(async function boot() {
  if (!getToken()) {
    // 首次访问：直接打开设置抽屉，引导填写访问令牌。
    openDrawer('settings');
    $('tokenInput').focus();
    toast('请先填写访问令牌', '');
    updateDeviceUI();
    return;
  }
  await refreshStreams();
  await refreshHealth();
  ws.connect();
  setInterval(refreshStreams, 10000);
  setInterval(refreshHealth, 15000);
})();
