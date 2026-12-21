// playback.js：录像回放。云端录像按 fMP4 存储，服务端以 HLS（m3u8 + init.mp4 +
// m4s，路径 /zcs_server/hls/<object>/...）经 Go 反代提供，页面用 hls.js 播放。
// PS/MP4 格式录像仅桌面客户端可播，列表里标记为不可网页回放。

import { api, getToken } from './api.js';

function pad(n) {
  return String(n).padStart(2, '0');
}
export function fmtClock(ms) {
  const d = new Date(ms);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}
function fmtDuration(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  return h > 0 ? `${h}:${pad(m)}:${pad(sec)}` : `${m}:${pad(sec)}`;
}
function fmtBytes(n) {
  if (!n) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB'];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i += 1;
  }
  return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}
function todayStr() {
  const d = new Date();
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

export class PlaybackPanel {
  constructor({ channelEl, dateEl, queryBtn, speedEl, infoEl, timelineEl, listEl, video, emptyEl, msgEl }) {
    this.channelEl = channelEl;
    this.dateEl = dateEl;
    this.queryBtn = queryBtn;
    this.speedEl = speedEl;
    this.infoEl = infoEl;
    this.timelineEl = timelineEl;
    this.listEl = listEl;
    this.video = video;
    this.emptyEl = emptyEl;
    this.msgEl = msgEl;

    this.hls = null;
    this.items = [];
    this.range = { startMs: 0, endMs: 0 };
    this.activeId = null;

    if (!this.dateEl.value) this.dateEl.value = todayStr();
    this.queryBtn.addEventListener('click', () => this.query());
    this.channelEl.addEventListener('change', () => this.query());
    this.dateEl.addEventListener('change', () => this.query());
    this.speedEl.addEventListener('change', () => {
      this.video.playbackRate = Number(this.speedEl.value) || 1;
    });
  }

  /** 用流列表刷新通道下拉框（保留当前选择）。 */
  setChannels(streams) {
    const cur = this.channelEl.value;
    const names = new Set();
    for (const s of streams) names.add(s.stream);
    const html = ['<option value="">全部</option>'];
    for (const n of names) html.push(`<option value="${escapeHtml(n)}">${escapeHtml(n)}</option>`);
    this.channelEl.innerHTML = html.join('');
    if ([...names].includes(cur)) this.channelEl.value = cur;
  }

  async query() {
    this._stopPlayback();
    this._setMsg('');
    this.infoEl.textContent = '查询中…';
    let data;
    try {
      data = await api.records({ channel: this.channelEl.value, date: this.dateEl.value });
    } catch (e) {
      this.infoEl.textContent = '';
      this._setMsg('查询失败：' + e.message);
      this._renderList([]);
      this._renderTimeline();
      return;
    }
    this.items = data.items || [];
    // 查询返回的 startMs/endMs 是当天（或近 24h）区间；时间轴按查询日期 0 点对齐。
    if (this.dateEl.value) {
      const [y, m, d] = this.dateEl.value.split('-').map(Number);
      const dayStart = new Date(y, m - 1, d, 0, 0, 0, 0).getTime();
      this.range = { startMs: dayStart, endMs: dayStart + 24 * 3600 * 1000 };
    } else {
      this.range = { startMs: data.startMs, endMs: data.endMs };
    }
    const playable = this.items.filter((it) => it.playable).length;
    this.infoEl.textContent = `共 ${this.items.length} 段，可网页回放 ${playable} 段`;
    this._renderTimeline();
    this._renderList();
    if (!this.items.length) this._setMsg('该时段没有录像');
  }

  _renderTimeline() {
    const { startMs, endMs } = this.range;
    const span = Math.max(1, endMs - startMs);
    const parts = [];
    for (let h = 0; h <= 24; h += 6) {
      const left = (h / 24) * 100;
      parts.push(`<div class="tick" style="left:${left}%">${h === 24 ? '24:00' : pad(h) + ':00'}</div>`);
    }
    for (const it of this.items) {
      const s = Math.max(0, Math.min(1, (it.startMs - startMs) / span));
      const e = Math.max(s, Math.min(1, (it.endMs - startMs) / span));
      const left = (s * 100).toFixed(3);
      const width = Math.max(0.2, (e - s) * 100).toFixed(3);
      parts.push(
        `<div class="seg${it.playable ? '' : ' disabled'}" data-id="${it.id}" ` +
          `style="left:${left}%;width:${width}%" ` +
          `title="${fmtClock(it.startMs)} - ${fmtClock(it.endMs)} ${it.formatName}"></div>`
      );
    }
    this.timelineEl.innerHTML = parts.join('');
    this.timelineEl.querySelectorAll('.seg').forEach((el) => {
      el.addEventListener('click', () => {
        const it = this.items.find((x) => String(x.id) === el.dataset.id);
        if (it) this.select(it);
      });
    });
  }

  _renderList() {
    if (!this.items.length) {
      this.listEl.innerHTML = '';
      return;
    }
    const parts = this.items.map((it) => {
      const cls = ['', it.playable ? '' : 'disabled', it.id === this.activeId ? 'active' : '']
        .filter(Boolean)
        .join(' ');
      return (
        `<li class="${cls}" data-id="${it.id}">` +
        `<div class="r1"><span>${fmtClock(it.startMs)} – ${fmtClock(it.endMs)}</span>` +
        `<span class="muted">${it.formatName}</span></div>` +
        `<div class="r2">${escapeHtml(it.channel || '')} · 时长 ${fmtDuration(it.durationMs)} · ${fmtBytes(it.bytes)}` +
        `${it.playable ? '' : ' · 仅桌面客户端可回放'}</div>` +
        `</li>`
      );
    });
    this.listEl.innerHTML = parts.join('');
    this.listEl.querySelectorAll('li').forEach((el) => {
      el.addEventListener('click', () => {
        const it = this.items.find((x) => String(x.id) === el.dataset.id);
        if (it) this.select(it);
      });
    });
  }

  select(it) {
    if (!it.playable) {
      this._setMsg('该录像为 PS/MP4 格式，暂不支持网页回放（仅桌面客户端）');
      return;
    }
    this.activeId = it.id;
    this._renderList();
    this._playHls(it);
  }

  async _playHls(it) {
    this._stopPlayback();
    this._setMsg('');
    this.emptyEl.classList.add('hidden');
    if (!window.Hls || !window.Hls.isSupported()) {
      this._setMsg('当前浏览器不支持 hls.js 回放（请使用 Chrome/Edge/Firefox）');
      return;
    }
    let info;
    try {
      info = await api.playlist(it.id);
    } catch (e) {
      this._setMsg('获取播放地址失败：' + e.message);
      return;
    }
    const token = getToken();
    const hls = new window.Hls({
      enableWorker: true,
      // 播放列表与分片都经 Go 反代鉴权：给 hls.js 的每个请求带上 Bearer token。
      xhrSetup: (xhr) => {
        if (token) xhr.setRequestHeader('Authorization', 'Bearer ' + token);
      },
    });
    this.hls = hls;
    hls.on(window.Hls.Events.ERROR, (_evt, data) => {
      if (!data || !data.fatal) return;
      if (data.type === window.Hls.ErrorTypes.NETWORK_ERROR) {
        this._setMsg('录像加载失败（网络/文件不存在）：' + (data.details || ''));
      } else {
        this._setMsg('回放失败：' + (data.details || data.type));
      }
      this._stopPlayback();
    });
    hls.on(window.Hls.Events.MANIFEST_PARSED, () => {
      this.video.playbackRate = Number(this.speedEl.value) || 1;
      this.video.play().catch(() => {});
    });
    hls.loadSource(info.url);
    hls.attachMedia(this.video);
  }

  _stopPlayback() {
    if (this.hls) {
      try {
        this.hls.destroy();
      } catch {
        /* ignore */
      }
      this.hls = null;
    }
    try {
      this.video.pause();
    } catch {
      /* ignore */
    }
    this.video.removeAttribute('src');
    this.video.load();
    this.emptyEl.classList.remove('hidden');
  }

  _setMsg(text) {
    this.msgEl.textContent = text || '';
  }
}

function escapeHtml(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');
}
