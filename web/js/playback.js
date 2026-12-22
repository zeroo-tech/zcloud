// playback.js：录像回放（与 ipc-mini 云端页面一致：日期下拉 + 主画面播放）。
// 云端录像按 fMP4 存储，服务端以 HLS（m3u8 + init.mp4 + m4s，路径
// /zcs_server/hls/<object>/...）经 Go 反代提供，页面用 hls.js 播放。
// PS/MP4 格式录像仅桌面客户端可播，列表里过滤掉不可网页回放的片段。
// 同一天的录像按时间顺序连续播放，一段结束自动接下一段。

import { api, getToken } from './api.js';
import { fmtClock, fmtDate } from './ui.js';

const MAX_BACK_DAYS = 6;

export class PlaybackController {
  /**
   * @param {object} o
   * @param {HTMLVideoElement} o.video
   * @param {HTMLSelectElement} o.daySelect
   * @param {HTMLElement} o.statusEl
   * @param {() => string} o.getChannel
   * @param {(level: string, ...args: any[]) => void} o.onLog
   * @param {(text: string | null) => void} o.onEmpty 画面空态文案（null 隐藏）
   * @param {(playing: boolean) => void} [o.onPlaying] 开始/停止播放回调
   */
  constructor({ video, daySelect, statusEl, getChannel, onLog, onEmpty, onPlaying }) {
    this.video = video;
    this.daySelect = daySelect;
    this.statusEl = statusEl;
    this.getChannel = getChannel;
    this.onLog = onLog || (() => {});
    this.onEmpty = onEmpty || (() => {});
    this.onPlaying = onPlaying || (() => {});

    this.hls = null;
    this.active = false;
    this.token = 0;
    this.byDate = new Map(); // date -> items[]（playable，按开始时间升序）
    this.clips = [];
    this.clipIndex = 0;
    this.fillingDays = false;

    this.daySelect.addEventListener('change', () => {
      if (this.fillingDays) return;
      const day = this.daySelect.value;
      if (day) this.playDay(day);
    });
    this.video.addEventListener('ended', () => this._onEnded());
    this.video.addEventListener('click', () => {
      if (this.active) this.video.play().catch(() => {});
    });
  }

  _setStatus(text) {
    this.statusEl.textContent = text;
  }

  /** 进入回放模式时调用：列出有录像的日期并自动播放最近一天。 */
  async open() {
    this.onLog('info', '进入回放模式');
    await this.loadDays();
  }

  /** 退出回放模式：停止播放并清空画面。 */
  close() {
    this.token += 1;
    this._destroyHls();
    this.active = false;
    this.onPlaying(false);
    this.clips = [];
    this.clipIndex = 0;
    this._setStatus('选择日期后播放');
    this.onEmpty(null);
    try {
      this.video.pause();
    } catch {
      /* ignore */
    }
    this.video.removeAttribute('src');
    this.video.srcObject = null;
    this.video.load();
  }

  /** 刷新日期列表（回放模式下“刷新”按钮）。 */
  async refresh() {
    await this.loadDays();
  }

  async loadDays() {
    const channel = this.getChannel();
    if (!channel) {
      this.byDate = new Map();
      this.daySelect.replaceChildren();
      this._setStatus('请先选择设备');
      this.onEmpty('暂无设备');
      return;
    }
    const token = ++this.token;
    this._destroyHls();
    this.active = false;
    this._setStatus('正在列出录像…');
    this.onEmpty('正在加载录像…');
    this.onLog('info', '查询录像目录：通道', channel);

    // 录像保留期有限（默认 3 天），向前探测最近 7 天。
    const days = [];
    const base = new Date();
    base.setHours(0, 0, 0, 0);
    for (let i = 0; i <= MAX_BACK_DAYS; i += 1) {
      const d = new Date(base);
      d.setDate(d.getDate() - i);
      days.push(fmtDate(d));
    }
    let results;
    try {
      results = await Promise.all(
        days.map((date) =>
          api.records({ channel, date }).catch(() => ({ items: [] }))
        )
      );
    } catch (e) {
      if (token !== this.token) return;
      this._setStatus('无法列出录像');
      this.onEmpty('无法读取录像');
      this.onLog('error', '列出录像失败：', e);
      return;
    }
    if (token !== this.token) return;

    const byDate = new Map();
    days.forEach((date, i) => {
      const items = ((results[i] && results[i].items) || [])
        .filter((it) => it.playable)
        .sort((a, b) => a.startMs - b.startMs);
      if (items.length) byDate.set(date, items);
    });
    this.byDate = byDate;

    const withRecords = [...byDate.keys()].sort().reverse();
    this.fillingDays = true;
    this.daySelect.replaceChildren();
    if (!withRecords.length) {
      this.fillingDays = false;
      this._setStatus('还没有可回放的录像');
      this.onEmpty('暂无录像');
      this.onLog('warn', '云端还没有录像');
      return;
    }
    for (const day of withRecords) {
      const option = document.createElement('option');
      option.value = day;
      option.textContent = day;
      this.daySelect.appendChild(option);
    }
    this.fillingDays = false;
    const selected = withRecords[0];
    this.daySelect.value = selected;
    this.onLog('info', '回放日期：', withRecords.join(', '));
    await this.playDay(selected);
  }

  async playDay(day) {
    const token = ++this.token;
    this._destroyHls();
    this.clips = this.byDate.get(day) || [];
    this.clipIndex = 0;
    if (!this.clips.length) {
      this.active = false;
      this._setStatus('当天没有可回放的录像');
      this.onEmpty('暂无录像');
      return;
    }
    this.active = true;
    await this._playClip(0, token);
  }

  async _playClip(index, token) {
    if (token !== this.token || !this.active) return;
    if (index >= this.clips.length) {
      this.active = false;
      this.onPlaying(false);
      this._setStatus('当天录像播放结束');
      this.onLog('info', '回放播放结束');
      return;
    }
    this.clipIndex = index;
    const clip = this.clips[index];
    const total = this.clips.length;
    this._destroyHls(false);
    this._setStatus(`正在加载第 ${index + 1}/${total} 段…`);
    this.onEmpty('正在加载录像…');

    let info;
    try {
      info = await api.playlist(clip.id);
    } catch (e) {
      if (token !== this.token) return;
      this._setStatus('获取播放地址失败');
      this.onEmpty('回放失败');
      this.onLog('error', '获取回放地址失败：', e);
      return;
    }
    if (token !== this.token || !this.active) return;

    if (!window.Hls || !window.Hls.isSupported()) {
      if (this.video.canPlayType('application/vnd.apple.mpegurl')) {
        this.video.muted = true;
        this.video.src = info.url;
        this.video.play().catch(() => {});
        this._setStatus(`播放中 · 第 ${index + 1}/${total} 段`);
        this.onEmpty(null);
        this.onPlaying(true);
        this.onLog('info', '浏览器原生 HLS 播放', info.url);
        return;
      }
      this._setStatus('当前浏览器不支持回放');
      this.onEmpty('当前浏览器不支持回放');
      this.onLog('error', '当前浏览器不支持 MSE HLS');
      return;
    }

    const bearer = getToken();
    const hls = new window.Hls({
      enableWorker: true,
      lowLatencyMode: false,
      startPosition: 0,
      maxBufferLength: 30,
      manifestLoadingTimeOut: 15000,
      fragLoadingTimeOut: 60000,
      // 播放列表与分片都经 Go 反代鉴权：给 hls.js 的每个请求带上 Bearer token。
      xhrSetup: (xhr) => {
        if (bearer) xhr.setRequestHeader('Authorization', 'Bearer ' + bearer);
      },
    });
    this.hls = hls;
    hls.on(window.Hls.Events.MANIFEST_PARSED, () => {
      if (token !== this.token) return;
      this.video.muted = true;
      this.video.playbackRate = 1;
      this.video.play().catch((error) => {
        this.onLog('warn', '回放自动播放被拦截：', error);
        this._setStatus('点画面开始播放');
        this.onEmpty('点画面开始播放');
      });
      this._setStatus(
        `播放中 · 第 ${index + 1}/${total} 段 · ${fmtClock(clip.startMs)}–${fmtClock(clip.endMs)}`
      );
      this.onEmpty(null);
      this.onPlaying(true);
      this.onLog(
        'success',
        `回放第 ${index + 1}/${total} 段`,
        `${fmtClock(clip.startMs)}–${fmtClock(clip.endMs)}`
      );
    });
    hls.on(window.Hls.Events.ERROR, (_evt, data) => {
      if (token !== this.token || !data || !data.fatal) return;
      if (data.type === window.Hls.ErrorTypes.NETWORK_ERROR) {
        this._setStatus('录像加载失败');
      } else {
        this._setStatus('回放失败');
      }
      this.onEmpty('回放失败');
      this.onPlaying(false);
      this.onLog('error', 'HLS 回放失败：', data.type, data.details);
    });
    hls.loadSource(info.url);
    hls.attachMedia(this.video);
  }

  _onEnded() {
    if (!this.active || this.token === 0) return;
    const next = this.clipIndex + 1;
    this.onLog('info', '当前段播放结束，继续下一段');
    this._playClip(next, this.token);
  }

  _destroyHls(resetStatus = true) {
    if (this.hls) {
      try {
        this.hls.destroy();
      } catch {
        /* ignore */
      }
      this.hls = null;
    }
    if (this.video) {
      try {
        this.video.pause();
      } catch {
        /* ignore */
      }
      this.video.removeAttribute('src');
      try {
        this.video.load();
      } catch {
        /* ignore */
      }
    }
    if (resetStatus) this._setStatus('选择日期后播放');
  }
}
