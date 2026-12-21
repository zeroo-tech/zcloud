// playback.js：录像回放（抽屉视图 + 主画面上的回放播放器）。
// 云端录像按 fMP4 存储，服务端以 HLS（m3u8 + init.mp4 + m4s，路径
// /zcs_server/hls/<object>/...）经 Go 反代提供，页面用 hls.js 播放。
// PS/MP4 格式录像仅桌面客户端可播，列表里标记为不可网页回放。

import { api, getToken } from './api.js';
import { escapeHtml, fmtClock, fmtDate, fmtDuration, fmtBytes } from './ui.js';

const DAY_MS = 24 * 3600 * 1000;
const MAX_BACK_DAYS = 6;

export class PlaybackPanel {
  /**
   * @param {object} o
   * @param {HTMLVideoElement} o.video       主画面上的回放 <video>
   * @param {() => string} o.getChannel      当前设备对应的录像通道（流名）
   * @param {(active: boolean) => void} o.onActiveChange 进入/退出回放画面时通知页面切换
   */
  constructor({
    video, dateLabel, prevDayBtn, nextDayBtn,
    timelineEl, infoEl, listEl, msgEl,
    speedBtns, playPauseBtn, track, fill, timeLabel,
    banner, bannerTime,
    getChannel, onActiveChange,
  }) {
    this.video = video;
    this.dateLabel = dateLabel;
    this.prevDayBtn = prevDayBtn;
    this.nextDayBtn = nextDayBtn;
    this.timelineEl = timelineEl;
    this.infoEl = infoEl;
    this.listEl = listEl;
    this.msgEl = msgEl;
    this.speedBtns = Array.from(speedBtns || []);
    this.playPauseBtn = playPauseBtn;
    this.track = track;
    this.fill = fill;
    this.timeLabel = timeLabel;
    this.banner = banner;
    this.bannerTime = bannerTime;
    this.getChannel = getChannel;
    this.onActiveChange = onActiveChange || (() => {});

    this.hls = null;
    this.items = [];
    this.range = { startMs: 0, endMs: 0 };
    this.activeId = null;
    this.activeItem = null;
    this.dayOffset = 0;
    this.speed = 1;
    this.isActive = false;

    this.prevDayBtn.addEventListener('click', () => this._shiftDay(-1));
    this.nextDayBtn.addEventListener('click', () => this._shiftDay(1));
    this.speedBtns.forEach((btn) => {
      btn.addEventListener('click', () => this.setSpeed(Number(btn.dataset.speed) || 1));
    });
    this.playPauseBtn.addEventListener('click', () => this._togglePlay());
    this.track.addEventListener('click', (e) => this._seekByClick(e));

    this.video.addEventListener('timeupdate', () => this._onTimeUpdate());
    this.video.addEventListener('loadedmetadata', () => this._onTimeUpdate());
    this.video.addEventListener('play', () => this._syncPlayIcon(true));
    this.video.addEventListener('pause', () => this._syncPlayIcon(false));
    this.video.addEventListener('ended', () => this._syncPlayIcon(false));
    this.video.addEventListener('error', () => {
      if (this.isActive) this._setMsg('回放视频播放出错');
    });
    this._updateDateLabel();
  }

  /** 抽屉打开时调用：按当前设备通道与日期刷新。 */
  open() {
    this._setMsg('');
    this.query();
  }

  /** 抽屉关闭/切换设备时调用：停止回放并退出回放画面。 */
  close() {
    this.stopPlayback();
    this.activeId = null;
    this.activeItem = null;
    this._renderList();
    this._renderTimeline();
    if (this.isActive) {
      this.isActive = false;
      this.onActiveChange(false);
    }
  }

  setSpeed(sp) {
    this.speed = sp;
    this.video.playbackRate = sp;
    this.speedBtns.forEach((b) => b.classList.toggle('active', Number(b.dataset.speed) === sp));
  }

  _shiftDay(delta) {
    const next = Math.min(0, Math.max(-MAX_BACK_DAYS, this.dayOffset + delta));
    if (next === this.dayOffset) return;
    this.dayOffset = next;
    this._updateDateLabel();
    this.stopPlayback();
    this.activeId = null;
    this.activeItem = null;
    this.query();
  }

  _dateStr() {
    const d = new Date();
    d.setHours(0, 0, 0, 0);
    d.setDate(d.getDate() + this.dayOffset);
    return { date: fmtDate(d), dayStart: d.getTime() };
  }

  _updateDateLabel() {
    const { date, dayStart } = this._dateStr();
    const label = this.dayOffset === 0 ? `今天 ${date}` : this.dayOffset === -1 ? `昨天 ${date}` : date;
    this.dateLabel.textContent = label;
    this.nextDayBtn.disabled = this.dayOffset >= 0;
    this.prevDayBtn.disabled = this.dayOffset <= -MAX_BACK_DAYS;
    this.range = { startMs: dayStart, endMs: dayStart + DAY_MS };
  }

  async query() {
    this._setMsg('');
    this.infoEl.textContent = '查询中…';
    const channel = this.getChannel();
    const { date } = this._dateStr();
    this._updateDateLabel();
    if (!channel) {
      this.items = [];
      this.infoEl.textContent = '';
      this._renderTimeline();
      this._renderList();
      this._setMsg('请先选择设备');
      return;
    }
    let data;
    try {
      data = await api.records({ channel, date });
    } catch (e) {
      this.items = [];
      this.infoEl.textContent = '';
      this._setMsg('查询失败：' + e.message);
      this._renderTimeline();
      this._renderList();
      return;
    }
    this.items = data.items || [];
    // 当前正在录制的片段（结束时间贴近现在）在时间轴上标红。
    const now = Date.now();
    const playable = this.items.filter((it) => it.playable).length;
    this.infoEl.textContent = this.items.length
      ? `共 ${this.items.length} 段录像 · 可网页回放 ${playable} 段`
      : '';
    this._renderTimeline(now);
    this._renderList();
    if (!this.items.length) this._setMsg('当天暂无录像');
  }

  _renderTimeline(now = Date.now()) {
    const { startMs, endMs } = this.range;
    const span = Math.max(1, endMs - startMs);
    const parts = [];
    for (const it of this.items) {
      const s = Math.max(0, Math.min(1, (it.startMs - startMs) / span));
      const e = Math.max(s, Math.min(1, (it.endMs - startMs) / span));
      const left = (s * 100).toFixed(3);
      const width = Math.max(0.3, (e - s) * 100).toFixed(3);
      const cls = ['seg'];
      if (!it.playable) cls.push('disabled');
      if (it.id === this.activeId) cls.push('active');
      if (it.endMs >= now - 15000) cls.push('recording');
      parts.push(
        `<div class="${cls.join(' ')}" data-id="${it.id}" ` +
          `style="left:${left}%;width:${width}%" ` +
          `title="${fmtClock(it.startMs)} - ${fmtClock(it.endMs)} ${escapeHtml(it.formatName)}"></div>`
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
    const now = Date.now();
    // 新录像排在前面，方便直接点最近一段。
    const sorted = [...this.items].sort((a, b) => b.startMs - a.startMs);
    this.listEl.innerHTML = sorted
      .map((it) => {
        const cls = ['clip-card'];
        if (!it.playable) cls.push('disabled');
        if (it.id === this.activeId) cls.push('active');
        const recording = it.endMs >= now - 15000;
        let tag = '<span class="clip-tag">常规录像</span>';
        if (recording) tag = '<span class="clip-tag rec">录制中</span>';
        else if (!it.playable) tag = '<span class="clip-tag warn">仅客户端</span>';
        return (
          `<button class="${cls.join(' ')}" data-id="${it.id}" type="button">` +
          `<span class="clip-icon"><svg class="icon icon-sm"><use href="#i-play"/></svg></span>` +
          `<span class="clip-main">` +
          `<span class="clip-title">${fmtClock(it.startMs)} – ${fmtClock(it.endMs)}</span>` +
          `<span class="clip-meta">时长 ${fmtDuration(it.durationMs)} · ${fmtBytes(it.bytes)} · ${escapeHtml(it.formatName)}</span>` +
          `</span>${tag}</button>`
        );
      })
      .join('');
    this.listEl.querySelectorAll('.clip-card').forEach((el) => {
      el.addEventListener('click', () => {
        const it = this.items.find((x) => String(x.id) === el.dataset.id);
        if (it) this.select(it);
      });
    });
  }

  select(it) {
    if (!it.playable) {
      this._setMsg('该录像为 PS/MP4 格式，暂不支持网页回放');
      return;
    }
    this.activeId = it.id;
    this.activeItem = it;
    this._renderList();
    this._renderTimeline();
    this._playHls(it);
  }

  async _playHls(it) {
    this._destroyHls();
    this._setMsg('');
    if (!window.Hls || !window.Hls.isSupported()) {
      this._setMsg('当前浏览器不支持网页回放（请使用 Chrome / Edge / Firefox）');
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
        this._setMsg('录像加载失败（网络或文件不存在）：' + (data.details || ''));
      } else {
        this._setMsg('回放失败：' + (data.details || data.type));
      }
      this._destroyHls();
      this._syncPlayIcon(false);
    });
    hls.on(window.Hls.Events.MANIFEST_PARSED, () => {
      this.video.playbackRate = this.speed;
      this.video.play().catch(() => {});
    });
    hls.loadSource(info.url);
    hls.attachMedia(this.video);

    if (!this.isActive) {
      this.isActive = true;
      this.onActiveChange(true);
    }
    this.bannerTime.textContent = fmtClock(it.startMs);
    this._syncPlayIcon(true);
  }

  _destroyHls() {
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
    this.fill.style.width = '0%';
    this.timeLabel.textContent = '00:00 / 00:00';
  }

  /** 仅停止播放（保留当前选中项与抽屉内容）。 */
  stopPlayback() {
    this._destroyHls();
    this._syncPlayIcon(false);
  }

  _togglePlay() {
    if (!this.hls && !this.video.currentSrc) return;
    if (this.video.paused) this.video.play().catch(() => {});
    else this.video.pause();
  }

  _seekByClick(e) {
    const dur = this.video.duration;
    if (!isFinite(dur) || dur <= 0) return;
    const rect = this.track.getBoundingClientRect();
    const ratio = Math.min(1, Math.max(0, (e.clientX - rect.left) / rect.width));
    this.video.currentTime = ratio * dur;
  }

  _onTimeUpdate() {
    const cur = this.video.currentTime || 0;
    const dur = this.video.duration;
    if (isFinite(dur) && dur > 0) {
      this.fill.style.width = ((cur / dur) * 100).toFixed(2) + '%';
      this.timeLabel.textContent = `${fmtDuration(cur * 1000)} / ${fmtDuration(dur * 1000)}`;
    } else {
      this.timeLabel.textContent = `${fmtDuration(cur * 1000)} / --:--`;
    }
    if (this.activeItem) {
      this.bannerTime.textContent = fmtClock(this.activeItem.startMs + cur * 1000);
    }
  }

  _syncPlayIcon(playing) {
    const use = this.playPauseBtn.querySelector('use');
    if (use) use.setAttribute('href', playing ? '#i-pause' : '#i-play');
  }

  _setMsg(text) {
    this.msgEl.textContent = text || '';
  }
}
