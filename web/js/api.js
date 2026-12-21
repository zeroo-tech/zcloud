// api.js：令牌管理与 REST 封装。所有请求同源，携带 Bearer token。

const TOKEN_KEY = 'zcloud.token';

/** 取当前令牌：URL ?token= 优先（便于分享调试），否则 localStorage。 */
export function getToken() {
  const q = new URLSearchParams(location.search).get('token');
  if (q) {
    localStorage.setItem(TOKEN_KEY, q);
    return q;
  }
  return localStorage.getItem(TOKEN_KEY) || '';
}

export function setToken(t) {
  localStorage.setItem(TOKEN_KEY, (t || '').trim());
}

export function clearToken() {
  localStorage.removeItem(TOKEN_KEY);
}

/** 带鉴权的 fetch；返回 JSON 的 data 字段（无 data 时返回整个响应体）。 */
export async function apiFetch(path, opts = {}) {
  const token = getToken();
  const headers = Object.assign({}, opts.headers || {});
  if (token) headers['Authorization'] = 'Bearer ' + token;
  const res = await fetch(path, Object.assign({}, opts, { headers }));
  const text = await res.text();
  let json = {};
  if (text) {
    try {
      json = JSON.parse(text);
    } catch {
      throw new Error(`HTTP ${res.status}: ${text.slice(0, 160)}`);
    }
  }
  if (!res.ok || (typeof json.code === 'number' && json.code !== 0)) {
    throw new Error(json.message || json.msg || `HTTP ${res.status}`);
  }
  return json.data !== undefined ? json.data : json;
}

export const api = {
  health: () => apiFetch('/api/health'),
  streams: () => apiFetch('/api/streams'),
  records: ({ channel, date }) => {
    const q = new URLSearchParams();
    if (channel) q.set('channel', channel);
    if (date) q.set('date', date);
    return apiFetch('/api/records?' + q.toString());
  },
  playlist: (id) => apiFetch(`/api/records/${encodeURIComponent(id)}/playlist`),
  control: (body) =>
    apiFetch('/api/control', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }),
  turn: (user) => apiFetch('/api/turn' + (user ? '?user=' + encodeURIComponent(user) : '')),
};

/** 把 "app/stream" 形式的键拆开。 */
export function splitStreamKey(key) {
  const i = (key || '').indexOf('/');
  if (i < 0) return null;
  return { app: key.slice(0, i), stream: key.slice(i + 1) };
}
