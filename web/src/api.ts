/* Control-plane API client.
 *
 * 设计约束（来自 docs/api.md，改动前先读那份文档）：
 *  1. GET /api/subscriptions 返回的 url 是**脱敏**的（token=abcd***ef01）。
 *     PUT 又要求 url 非空。所以编辑表单绝不回填脱敏 URL —— 那会把
 *     星号写进生产配置。要改 URL 必须粘贴完整新 URL（见 pages/Subscriptions）。
 *  2. 订阅的增删改、以及 POST /api/subscribe/refresh 都会重载 mihomo
 *     （约 3–5 秒中断），所以这些操作一律先确认。请求本身要慢得多：
 *     每个订阅最多两次 fetch（UA 回退探测），实测冷刷新 17–30s。确认
 *     文案必须说出这个时长 —— 操作者以为卡死而掐断连接，正是
 *     2026-09-24 那次配置落盘但 reload 没跑的起因。
 *  3. 登录态是服务端会话 + HttpOnly cookie，不写 web storage。刷新页面
 *     由浏览器自动带上 cookie，所以不用重新登录；退出登录会同时清掉
 *     服务端会话和 cookie。
 *  4. 所有 /api/* 都要求有效会话；未登录返回 401。GET /api/auth/state
 *     只告诉登录页当前是账号密码模式（internal/api/auth.go）。
 *
 * Endpoint paths are written as single-quoted literals on purpose:
 * internal/api/ui_test.go extracts them and asserts each one is registered
 * in api.go, so a renamed route fails `go test` instead of 404-ing here.
 */
import type {
  Active,
  ActiveTerminalsView,
  AuthMe,
  AuthState,
  AdBlockState,
  AdultBlockState,
  Healthz,
  NodeNetwork,
  NodeSignal,
  NodesHealth,
  NotificationEntry,
  ObsUserView,
  NotificationsStatus,
  Pools,
  PoolsNodesView,
  PoolVIPView,
  RefreshInterval,
  RuleSets,
  Status,
  Subscription,
  TerminalAssignment,
  TerminalExitsView,
  Transitions,
  WatchdogStatus,
  Whitelist,
  XBorderLogSettings,
  XBorderLogView,
} from './types';

let base = '';

/** Point the client at the node. The page is served by the same origin, so
 * this stays empty in practice; it exists so tests and the mock can set it. */
export function connect(nextBase: string) {
  base = nextBase.trim().replace(/\/+$/, '');
}

export function disconnect() {
  base = '';
}

export function currentBase() {
  return base;
}

export class ApiError extends Error {
  constructor(public status: number, message: string) {
    super(message);
  }
}

async function request<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = {};
  if (opts.body) headers['Content-Type'] = 'application/json';

  // No Authorization header: authentication is the session cookie, which
  // the browser attaches to same-origin fetches by itself (and which is
  // what keeps the console logged in across a reload).
  const res = await fetch(base + path, { ...opts, headers });
  if (res.status === 401) {
    let code = '';
    try {
      code = (await res.json())?.error ?? '';
    } catch {
      /* plain text */
    }
    if (code === 'invalid_credentials') throw new ApiError(401, '用户名或密码不对');
    throw new ApiError(401, '登录已过期 —— 请重新登录');
  }
  if (res.status === 429) {
    throw new ApiError(429, '尝试次数过多 —— 请稍后再试');
  }
  if (res.status === 204) return null as T;

  const text = await res.text();
  if (!res.ok) {
    // Errors are either http.Error plain text or writeJSON {"error": "..."}.
    let msg = text.split('\n')[0].trim() || res.statusText;
    try {
      const body = JSON.parse(text);
      if (body && typeof body.error === 'string') msg = body.error;
    } catch {
      /* plain text */
    }
    throw new ApiError(res.status, `${res.status} ${msg}`);
  }
  if (!text) return null as T;
  return JSON.parse(text) as T;
}

const json = (body: unknown): RequestInit => ({ body: JSON.stringify(body) });

/** /healthz is unauthenticated and answers 503 with a body when an assertion fails. */
export async function getHealthz(): Promise<{ httpStatus: number; body: Healthz | null }> {
  const res = await fetch(base + '/healthz');
  let body: Healthz | null = null;
  try {
    body = await res.json();
  } catch {
    /* non-JSON: older binary */
  }
  return { httpStatus: res.status, body };
}

/**
 * /api/watchdog/status answers 503 WITH a body when the verdict is
 * unhealthy, and 200 with body.state='unknown' before the first check round.
 *
 * So this must not go through request(): that throws on non-2xx and the body
 * with it, which would blank the health card at exactly the moment it has
 * something important to say. Mirrors getHealthz — status and body are
 * returned together and the caller decides.
 */
export async function getWatchdogStatus(): Promise<{ httpStatus: number; body: WatchdogStatus | null }> {
  const res = await fetch(base + '/api/watchdog/status');
  let body: WatchdogStatus | null = null;
  try {
    body = await res.json();
  } catch {
    /* non-JSON: older binary */
  }
  return { httpStatus: res.status, body };
}

/* ── Session auth (internal/api/auth.go) ────────────────────────────────── */

/** Unauthenticated: the console's login mode (always password now). */
export const getAuthState = () => request<AuthState>('/api/auth/state');

/** Boot probe: 204 while the session cookie is still good, 401 otherwise. */
export const checkAuth = () => request<null>('/api/auth/check');

/** Username + whether the default turnout/turnout password is still set. */
export const getMe = () => request<AuthMe>('/api/auth/me');

/** Log in. The server answers with an HttpOnly session cookie; the browser
 * stores it, which is what makes a reload keep the session. */
export const login = (username: string, password: string) =>
  request<AuthMe>('/api/auth/login', { method: 'POST', ...json({ username, password }) });

/** Drop the session server-side and clear the cookie. */
export const logout = () => request<null>('/api/auth/logout', { method: 'POST' });

/** Change the admin username and/or password. Requires the current password
 * even though the request already carries a session; the server also kills
 * every other session and hands this tab a fresh one. */
export const changeCredentials = (currentPassword: string, username: string, newPassword: string) =>
  request<AuthMe>('/api/auth/credentials', {
    method: 'PUT',
    ...json({ current_password: currentPassword, username, new_password: newPassword }),
  });

export const getStatus = () => request<Status>('/api/status');
export const getActive = () => request<Active>('/api/proxies/active');
/** Read-only class-pool config (gateway.yaml `pools:`); members are in Active. */
export const getPools = () => request<Pools>('/api/pools');
export const getNodesHealth = () => request<NodesHealth>('/api/nodes/health');
export const getSubscriptions = () => request<Subscription[]>('/api/subscriptions');
export const getRefreshInterval = () => request<RefreshInterval>('/api/subscribe/refresh-interval');
export const getTransitions = (limit = 100) =>
  request<Transitions>('/api/pool/transitions?limit=' + limit);
/**
 * POST /api/pool/rollback —— 撤销最近 N 条池变更，并把被撤下的节点隔离一段
 * 时间（默认 1 小时），免得下一轮打分立刻把它们又选回来。只在 pool_mode=auto
 * 下可用；manual 模式下后端返回 400。
 */
export const poolRollback = (steps = 1, quarantineSeconds = 3600) =>
  request<{
    steps_requested: number;
    steps_applied: number;
    reverted_transition_types?: string[];
    new_pool: string[];
    quarantined?: string[];
    quarantine_until?: string;
  }>('/api/pool/rollback', { method: 'POST', ...json({ steps, quarantine_seconds: quarantineSeconds }) });

export const getTerminal = (ip: string) =>
  request<TerminalAssignment>('/api/pool/terminal?ip=' + encodeURIComponent(ip));

export const addSubscription = (sub: { name: string; url: string; format: string; user_agent: string }) =>
  request<Subscription[]>('/api/subscriptions', { method: 'POST', ...json(sub) });

export const updateSubscription = (name: string, sub: { url: string; user_agent: string }) =>
  request<unknown>('/api/subscriptions/' + encodeURIComponent(name), { method: 'PUT', ...json(sub) });

export const deleteSubscription = (name: string) =>
  request<null>('/api/subscriptions/' + encodeURIComponent(name), { method: 'DELETE' });

export const refreshSubscriptions = () =>
  request<{ ok: boolean }>('/api/subscribe/refresh', { method: 'POST' });

export const setRefreshInterval = (seconds: number) =>
  request<RefreshInterval>('/api/subscribe/refresh-interval', { method: 'PUT', ...json({ seconds }) });

/**
 * Current routing decision + the rule-set catalog.
 *
 * putWhitelist sends the FULL object, never a delta: the handler replaces
 * every list wholesale. It also reloads mihomo (3–5s) and may spend up to
 * 60s fetching rule-sets that aren't on disk yet, so the caller confirms
 * first — same reasoning as the subscription writes above.
 */
export const getWhitelist = () => request<Whitelist>('/api/whitelist');
export const putWhitelist = (wl: Whitelist) =>
  request<Whitelist>('/api/whitelist', { method: 'PUT', ...json(wl) });
export const getRuleSets = () => request<RuleSets>('/api/rule-sets');

/**
 * Ad blocking — three REJECT rules ahead of the CN-direct line.
 *
 * putAdBlock re-renders and hot-reloads mihomo (3–5s), no restart. It can
 * answer 409 when the rule-set is not on disk; the server refuses to turn the
 * switch on in that state rather than block nothing silently.
 */
export const getAdBlock = () => request<AdBlockState>('/api/ad-block');
export const putAdBlock = (enabled: boolean) =>
  request<AdBlockState>('/api/ad-block', { method: 'PUT', ...json({ enabled }) });

/**
 * Adult-content blocking — two REJECT rules ahead of the CN-direct line,
 * plus a domain exemption list for false positives.
 *
 * putAdultBlock re-renders and hot-reloads mihomo (3–5s), no restart. It can
 * answer 409 when a rule-set is not on disk; the server refuses to turn the
 * switch on in that state rather than block nothing silently. Omitting
 * `allow` leaves the stored list unchanged.
 */
export const getAdultBlock = () => request<AdultBlockState>('/api/adult-block');
export const putAdultBlock = (enabled: boolean, allow?: string[]) =>
  request<AdultBlockState>('/api/adult-block', {
    method: 'PUT',
    ...json(allow === undefined ? { enabled } : { enabled, allow }),
  });

/**
 * Node network — the diverted office segment.
 *
 * putNodeNetwork is NOT a plain config write: the node re-renders nft.conf,
 * restarts turnout-nft.service (a short gap where traffic is not proxied)
 * and hot-reloads mihomo. The caller confirms before saving; a 500 carries
 * `persisted` because gateway.yaml may hold the new value while the live
 * rules are still the old ones.
 */
export const getNodeNetwork = () => request<NodeNetwork>('/api/node/network');
export const putNodeNetwork = (clientSubnet: string) =>
  request<{ client_subnet: string; previous: string; applied: boolean }>('/api/node/network', {
    method: 'PUT',
    ...json({ client_subnet: clientSubnet }),
  });

/**
 * Watchdog knobs (liveness_ip / auto_failover / notify_on_state_change).
 *
 * putNodeSignal returns before the change takes effect: turnout-gateway
 * schedules its own restart a couple of seconds out, so the POST-save state
 * is only visible once the console's next poll succeeds. The caller should
 * expect a failed poll or two rather than treat them as an error.
 */
export const getNodeSignal = () => request<NodeSignal>('/api/node/signal');
export const putNodeSignal = (patch: {
  liveness_ip?: string;
  liveness_iface?: string;
  auto_failover?: boolean;
  notify_on_state_change?: boolean;
}) => request<{ restart: string; removed_old?: string; note?: string }>('/api/node/signal', {
  method: 'PUT',
  ...json(patch),
});

/**
 * Lark notification channel.
 *
 * setLark persists the webhook URL to gateway.yaml and the signing secret to
 * its own 0600 file — the secret never comes back from the API, only
 * `secret_configured: boolean`. signature_required defaults to TRUE on the
 * server, so a secret is mandatory unless the caller explicitly disables
 * signing; the UI mirrors that default rather than letting the operator
 * discover it as a 400.
 */
export const getNotificationsStatus = () =>
  request<NotificationsStatus>('/api/notifications/status');
export const setLark = (body: { webhook_url: string; secret?: string; signature_required?: boolean }) =>
  request<NotificationsStatus>('/api/notifications/lark', { method: 'POST', ...json(body) });
export const clearLark = () =>
  request<NotificationsStatus>('/api/notifications/lark', { method: 'DELETE' });
export const testNotification = () =>
  request<{ ok: boolean }>('/api/notifications/test', { method: 'POST' });
export const getNotificationLog = (limit = 50) =>
  request<{ entries: NotificationEntry[]; limit: number }>(
    '/api/notifications/recent?limit=' + limit,
  );

/**
 * Cross-border access log (syslog over TCP).
 *
 * PUT applies in-process — no gateway restart — and answers with the same
 * view as GET, including the sender status right after the swap (the new
 * connection may not be up yet; poll GET to see it come up).
 */
export const getXBorderLog = () => request<XBorderLogView>('/api/xborder-log');
/** 线路观测：某终端在 1h / 24h 窗口内的 用户 → 线路 → 目标 路径与归因。 */
export const getObservabilityUser = (ip: string, window: '1h' | '24h') =>
  request<ObsUserView>('/api/observability/user?ip=' + encodeURIComponent(ip) + '&window=' + window);
export const putXBorderLog = (patch: Partial<XBorderLogSettings>) =>
  request<XBorderLogView>('/api/xborder-log', { method: 'PUT', ...json(patch) });

/* ── 池节点与每 IP 出口 ─────────────────────────────────────────────────
 *
 * getPools 只给配置 + 成员 tag；这两个视图给运营方看的全量清单：
 *   getPoolNodes      哪些节点存在、属于哪个池、哪些是 VIP
 *   getPoolTerminals  每个路由单元当前 AI / 非 AI 出口
 *
 * putTerminalPin 只钉 primary，secondary 仍走 HRW + 跨订阅，所以钉住一个
 * 节点不会让终端失去故障切换。空的 node 串表示"清除该类的 pin，回到自动"。
 * 它会把 terminal_pins 写回 gateway.yaml 并热重载 mihomo（3–5 秒），所以
 * 调用方要先确认。
 */
export const getPoolNodes = () => request<PoolsNodesView>('/api/pools/nodes');

/**
 * VIP 分类规则：只写 gateway.yaml 的 `vip:`，不触发 mihomo 重载。
 * dry_run 只做服务端预览（正则匹配必须在 Go 侧算）。
 */
export const getPoolVIP = () => request<PoolVIPView>('/api/pools/vip');
export const putPoolVIP = (body: { node_pattern?: string; nodes?: string[]; dry_run?: boolean }) =>
  request<PoolVIPView>('/api/pools/vip', { method: 'PUT', ...json(body) });
export const getPoolTerminals = () => request<TerminalExitsView>('/api/pool/terminals');
/** 终端视角：真实地址 + 出口，不暴露路由单元/桶。 */
export const getActiveTerminals = () => request<ActiveTerminalsView>('/api/pool/terminals/active');
export const putTerminalPin = (
  ip: string,
  body: { default?: string; pools?: Record<string, string> },
) =>
  request<TerminalAssignment>('/api/pool/terminal?ip=' + encodeURIComponent(ip), {
    method: 'PUT',
    ...json(body),
  });
