// A fictional node for `npm run mock` / `npm run preview` and the README
// screenshots. Shapes mirror real /api responses (captured from production
// and anonymised): provider names, node names, IPs and hostnames are made up,
// egress uses TEST-NET-3 (203.0.113.0/24).
import type {
  XBorderLogView,
  Active,
  ActiveTerminalRow,
  ActiveTerminalsView,
  AdBlockState,
  AdultBlockState,
  Healthz,
  NodeHealth,
  NodeNetwork,
  NodeSignal,
  NodesHealth,
  NotificationEntry,
  ObsFailure,
  ObsLine,
  ObsTarget,
  ObsUserView,
  NotificationsStatus,
  PoolClassView,
  PoolNodeEntry,
  Pools,
  PoolsNodesView,
  ProbeResult,
  RuleSetEntry,
  RuleSets,
  Status,
  Subscription,
  TerminalAssignment,
  TerminalExitRow,
  TerminalExitsView,
  TerminalPin,
  Transition,
  Whitelist,
} from '../src/types';

const PROBES = ['openai-api', 'anthropic-api', 'accounts.google.com', 'github'];
const SUBNET = '192.168.0.0/16';

const iso = (msAgo: number) => new Date(Date.now() - msAgo).toISOString();
const MIN = 60_000;
const HOUR = 60 * MIN;

interface Seed {
  name: string;
  p50: number;
  p95: number;
  fail: number;
  alive?: boolean;
  qualified?: boolean;
  inPool?: boolean;
  conns?: number;
  probeFail?: Partial<Record<string, ProbeResult>>;
  reason?: string;
}

const SEEDS: Seed[] = [
  { name: 'northwind/US-LAX-BGP-A', p50: 212, p95: 248, fail: 0, conns: 6 },
  { name: 'northwind/US-LAX-BGP-B', p50: 219, p95: 262, fail: 0, conns: 4 },
  { name: 'northwind/US-LAX-BGP-C', p50: 226, p95: 301, fail: 0, conns: 5 },
  { name: 'northwind/US-SJC-BGP-D', p50: 231, p95: 344, fail: 0, conns: 3 },
  { name: 'northwind/US-SJC-BGP-E', p50: 244, p95: 392, fail: 0, conns: 7 },
  { name: 'skyline/🇺🇸 US-West 01 中转', p50: 251, p95: 266, fail: 0, conns: 4 },
  { name: 'skyline/🇺🇸 US-West 02 中转', p50: 258, p95: 281, fail: 0.1, conns: 2 },
  { name: 'atlas/美国 IEPL 01 | 专线', p50: 263, p95: 512, fail: 0, conns: 5 },
  { name: 'atlas/美国 IEPL 02 | 专线', p50: 270, p95: 655, fail: 0.2, conns: 3 },
  {
    name: 'atlas/美国 HE.2x', p50: 288, p95: 334, fail: 0, conns: 2,
    probeFail: { github: { ok: false, status_code: 403, latency_ms: 812, last_error: 'status Forbidden' } },
  },
  { name: 'atlas/美国 HF.2x', p50: 301, p95: 470, fail: 0, conns: 1 },
  { name: 'atlas/美国 HJ.2x', p50: 315, p95: 892, fail: 0.3, conns: 2 },
  {
    name: 'skyline/🇺🇸 US-East 01', p50: 0, p95: 0, fail: 1, alive: false, qualified: false, inPool: false,
    reason: 'no successful probes in last 5',
  },
  {
    name: 'skyline/🇺🇸 US-East 02 IPv6', p50: 0, p95: 0, fail: 1, alive: false, qualified: false, inPool: false,
    reason: 'no successful probes in last 5', probeFail: { '*': undefined },
  },
  {
    name: 'atlas/美国 HA.6x | 专线', p50: 254, p95: 262, fail: 0.7, alive: false, qualified: false, inPool: false,
    conns: 0, reason: 'no successful probes in last 5',
  },
  {
    name: 'atlas/美国 HB.6x | 专线', p50: 623, p95: 2120, fail: 0.7, alive: false, qualified: false, inPool: false,
    conns: 0, reason: 'no successful probes in last 5',
    probeFail: {
      'openai-api': { ok: false, status_code: 403, cf_mitigated: true, latency_ms: 1840, last_error: 'cloudflare challenge' },
    },
  },
  {
    name: 'atlas/美国 HC.2x', p50: 0, p95: 0, fail: 1, alive: false, qualified: false, inPool: false,
    reason: 'no successful probes in last 5',
  },
  // 亚洲节点：默认（非 AI）类的候选，让「池节点」页的「其他」分组非空。
  { name: 'northwind/HK-HKG-BGP-A', p50: 42, p95: 58, fail: 0, conns: 9 },
  { name: 'northwind/HK-HKG-BGP-B', p50: 45, p95: 66, fail: 0, conns: 6 },
  { name: 'skyline/🇯🇵 JP-Tokyo 01', p50: 63, p95: 88, fail: 0, conns: 4 },
  { name: 'atlas/香港 IEPL 01 | 专线', p50: 38, p95: 51, fail: 0, conns: 7 },
];

function probesFor(s: Seed): Record<string, ProbeResult> | undefined {
  if (s.probeFail && '*' in s.probeFail) return undefined;
  const out: Record<string, ProbeResult> = {};
  PROBES.forEach((p, i) => {
    out[p] = s.probeFail?.[p] ?? {
      ok: true,
      status_code: p.endsWith('-api') ? 401 : 200,
      cf_mitigated: false,
      latency_ms: Math.round((s.p50 || 300) * (1.2 + i * 0.6)),
      last_checked_at: iso(2 * MIN + i * 1000),
    };
  });
  return out;
}

export function nodes(): NodeHealth[] {
  return SEEDS.map((s) => {
    const sub = s.name.split('/')[0];
    const conns = s.conns ?? 0;
    return {
      name: s.name,
      sub,
      alive: s.alive ?? true,
      rtt_last_ms: s.p50 ? s.p50 + 12 : 0,
      rtt_p50_ms: s.p50,
      rtt_p95_ms: s.p95,
      jitter_ms: s.p95 - s.p50,
      fail_rate: s.fail,
      probe_count: 10,
      throughput_bps: conns * 61,
      qualified: s.qualified ?? true,
      in_pool: s.inPool ?? true,
      strikes: s.qualified === false ? 3 : 0,
      ok_rounds: s.qualified === false ? 0 : 6 + (s.p50 % 17),
      reason: s.reason,
      probes: probesFor(s),
      passive:
        s.conns != null
          ? {
              active_conns: conns,
              closed_window: conns * 7 + 3,
              failed_window: s.fail > 0.5 ? 4 : 0,
              fail_rate: s.fail > 0.5 ? 0.57 : 0,
              sample_window_sec: 600,
            }
          : undefined,
    };
  });
}

export function nodesHealth(): NodesHealth {
  const ns = nodes();
  return {
    qualified: ns.filter((n) => n.qualified).length,
    total: ns.length,
    last_pool_update: iso(4 * MIN),
    last_scored_at: iso(4 * MIN),
    thresholds: {
      MaxRTTP50Ms: 500,
      MaxRTTP95Ms: 800,
      MaxJitterMs: 300,
      MaxFailRate: 0.25,
      Probes: [
        { Name: 'openai-api', URL: 'https://api.openai.com/v1/models' },
        { Name: 'anthropic-api', URL: 'https://api.anthropic.com/v1/models' },
        { Name: 'accounts.google.com', URL: 'https://accounts.google.com/' },
        { Name: 'github', URL: 'https://github.com/favicon.ico' },
      ],
    },
    pool_mode: 'auto',
    nodes: ns,
  };
}

const poolMembers = () => nodes().filter((n) => n.in_pool);

export function status(subs: Subscription[]): Status {
  const ns = nodes();
  return {
    engine_ok: true,
    last_refresh: iso(52 * MIN),
    node_count: subs.reduce((a, s) => a + (s.nodes_count || 0), 0),
    subscriptions: subs.length,
    pool_size: poolMembers().length,
    pool_eligible: ns.filter((n) => n.qualified).length,
    pool_total: ns.length,
    pool_last_update: iso(4 * MIN),
    sizing_mode: 'eligibility',
    pool_sizing: { k_target: 12, k_current: 12, t_active: 50, tier1_count: 12, supply_limited: false },
    pool_stability_24h: {
      window_hours: 24,
      swap_count: 9,
      rollback_count: 1,
      unique_nodes_in: 5,
      unique_nodes_out: 6,
      oldest_at: iso(23 * HOUR),
    },
    capacity: {
      sustained_max_users: 50,
      degraded_max_users: 150,
      measured_at: '2026-06-07',
      measured_with: 'stress.sh / mihomo v1.19.26 / TPROXY+per_terminal; upstream-bandwidth-bound',
    },
  };
}

export function healthz(): Healthz {
  return {
    ok: true,
    asserted: iso(12_000),
    checks: [
      { name: 'ip_rule_fwmark', ok: true, detail: 'fwmark 0x44 lookup 101 present' },
      { name: 'route_table_local', ok: true, detail: 'table 101 has local default' },
      { name: 'prerouting_jump', ok: true, detail: `PREROUTING -i ens19 -s ${SUBNET} -j TURNOUT_TPROXY present` },
    ],
  };
}

export function active(subs: Subscription[]): Active {
  const aiMembers = poolMembers().slice(0, 4);
  return {
    node: {
      hostname: 'turnout-node-a',
      kernel: '5.15.0-179-generic',
      os: 'Ubuntu 22.04.5 LTS',
      uptime_seconds: 41 * 86400 + 5 * 3600,
      client_subnet: SUBNET,
      egress_iface: 'ens18',
    },
    ingress: {
      ingress_iface_up: true,
      ingress_ip_present: true,
      return_route: 'default via 10.255.255.1 dev ens19',
      liveness_up: true,
    },
    turnout: {
      gateway_version: '96cfcb5',
      engine: 'mihomo',
      engine_version: 'v1.19.26',
      services: { 'turnout-gateway': 'active', 'turnout-mihomo': 'active', 'turnout-nft': 'active' },
      subscriptions_count: subs.length,
      nodes_parsed: subs.reduce((a, s) => a + (s.nodes_count || 0), 0),
      last_refresh: iso(52 * MIN),
    },
    active_proxy: {
      reachable: true,
      active_group: 'default-pool',
      pool_filter: '美国|🇺🇸|\\bUS',
      pool_mode: 'auto',
      last_swap_at: iso(4 * MIN),
      pool_size: poolMembers().length,
      pools: [
        {
          tag: 'default-pool',
          pool_size: poolMembers().length,
          active: true,
          egress: {
            ip: '203.0.113.42',
            country: 'US',
            region: 'California',
            city: 'Los Angeles',
            org: 'AS64500 Example Transit, Inc.',
            checked_at: iso(90_000),
          },
          nodes: poolMembers().map((n) => ({
            tag: n.name,
            delay_ms: (n.rtt_last_ms || 0) + 8,
            last_check: iso(20_000),
            fail_rate: n.fail_rate ?? 0,
          })),
        },
        {
          tag: 'ai-pool',
          pool_size: aiMembers.length,
          active: false,
          nodes: aiMembers.map((n) => ({
            tag: n.name,
            delay_ms: (n.rtt_last_ms || 0) + 8,
            last_check: iso(20_000),
            fail_rate: n.fail_rate ?? 0,
          })),
        },
      ],
    },
  };
}

export const initialSubs = (): Subscription[] => [
  {
    name: 'northwind',
    url: 'https://sub.northwind.example/api/v1/client/subscribe?token=7f3a***c91e',
    enabled: true,
    format: 'auto',
    user_agent: 'clash.meta',
    nodes_count: 35,
    last_refresh: iso(52 * MIN),
  },
  {
    name: 'skyline',
    url: 'https://198.51.100.7:8443/s/skyline?token=abcd***ef01',
    enabled: true,
    format: 'auto',
    user_agent: 'sing-box/1.10.7',
    nodes_count: 45,
    last_refresh: iso(52 * MIN),
  },
  {
    name: 'atlas',
    url: 'https://atlas-cdn.example.net/link/Qm9***xYz?clash=3',
    enabled: true,
    format: 'clash',
    nodes_count: 46,
    last_refresh: iso(52 * MIN),
  },
];

export function transitions() {
  const t = (h: number, type: string, added: string[], removed: string[], reason: string, source = 'scorer'): Transition => ({
    at: iso(h * HOUR),
    type,
    added,
    removed,
    pool_after: poolMembers().map((n) => n.name),
    reason,
    source,
  });
  // Oldest first, like the real endpoint.
  const list: Transition[] = [
    t(22.5, 'auto_swap', ['atlas/美国 HJ.2x'], ['skyline/🇺🇸 US-East 01'], 'eligibility-set membership change'),
    t(19.2, 'auto_swap', ['skyline/🇺🇸 US-East 01'], [], 'eligibility-set membership change'),
    t(16.8, 'emergency_evict', [], ['atlas/美国 HC.2x'], 'fail_rate >= 0.90 sustained 30m0s'),
    t(12.1, 'auto_swap', ['atlas/美国 HF.2x'], ['skyline/🇺🇸 US-East 02 IPv6'], 'eligibility-set membership change'),
    t(9.4, 'auto_swap', ['atlas/美国 HB.6x | 专线'], [], 'eligibility-set membership change'),
    t(9.1, 'rollback', [], ['atlas/美国 HB.6x | 专线'], 'operator rollback (1 step(s))', 'operator_api'),
    t(5.6, 'auto_swap', ['northwind/US-SJC-BGP-E'], ['skyline/🇺🇸 US-East 01'], 'eligibility-set membership change'),
    t(2.3, 'auto_swap', ['atlas/美国 IEPL 02 | 专线'], [], 'eligibility-set membership change'),
    t(0.07, 'auto_swap', [], ['atlas/美国 HA.6x | 专线', 'atlas/美国 HB.6x | 专线'], 'eligibility-set membership change'),
  ];
  return {
    transitions: list,
    quarantine: { 'atlas/美国 HB.6x | 专线': iso(-50 * MIN) },
  };
}

// Deterministic stand-in for HRW: same IP → same pair, like the real renderer.
export function terminal(ip: string): TerminalAssignment {
  const inSubnet = ip.startsWith('192.168.');
  if (!inSubnet) {
    return {
      ip,
      subnet: SUBNET,
      in_subnet: false,
      pool_mode: 'auto',
      hint: 'ip is outside client_subnet — traffic from this source falls through to MATCH,default-pool, not a per-terminal fb group',
    };
  }
  const pool = nodes().filter((n) => n.in_pool);
  const h = ip.split('.').reduce((a, o) => (a * 31 + Number(o)) >>> 0, 7);
  const p = pool[h % pool.length];
  const s = pool[(h >>> 3) % pool.length] === p ? pool[(h + 1) % pool.length] : pool[(h >>> 3) % pool.length];
  const ai = pool.slice(0, 4);
  const ap = ai[h % ai.length];
  const as = ai[(h >>> 5) % ai.length] === ap ? ai[(h + 2) % ai.length] : ai[(h >>> 5) % ai.length];
  return {
    ip,
    subnet: SUBNET,
    in_subnet: true,
    group_name: 'fb-' + ip,
    pool_mode: 'auto',
    active_node: p.alive ? 'primary' : s.alive ? 'secondary' : '',
    primary: { name: p.name, alive: p.alive, health: p },
    secondary: { name: s.name, alive: s.alive, health: s },
    pools: ai.length
      ? [
          {
            pool: 'ai-pool',
            group_name: 'fb-ai-pool-' + ip,
            active_node: ap.alive ? 'primary' : as.alive ? 'secondary' : '',
            primary: { name: ap.name, alive: ap.alive, health: ap },
            secondary: { name: as.name, alive: as.alive, health: as },
          },
        ]
      : [],
  };
}

/* ── whitelist + rule-set catalog ────────────────────────────────────────
 * Mirrors GET /api/whitelist and GET /api/rule-sets. The catalog is a
 * representative slice of internal/rulesets/catalog.json — enough categories
 * and one uninstalled entry so the "未下载" path is visible in mock mode.
 */
export function pools(): Pools {
  return [
    {
      name: 'ai-pool',
      node_pattern: '美国|🇺🇸|\\bUS',
      size: 4,
      per_terminal: true,
      rule_sets: ['geosite-openai', 'geosite-anthropic', 'geosite-category-ai-!cn', 'geosite-perplexity'],
      rule_lists: [{ tag: 'gemini', url: 'https://yfamilys.com/rule/Gemini.list' }],
      domain_suffix: ['gemini.google.com', 'generativelanguage.googleapis.com'],
    },
  ];
}

export function whitelist(): Whitelist {
  return {
    mode: 'whitelist',
    geosites: ['geosite-openai', 'geosite-anthropic', 'geosite-github', 'geosite-google-gemini'],
    geoips: [],
    domain_suffix: ['claude.ai'],
    direct_suffix: [],
    ip_cidr: [],
    fake_ip_skip: [],
  };
}

const GEOSITE_CATALOG: RuleSetEntry[] = [
  ['tech', 'google', true],
  ['tech', 'youtube', true],
  ['tech', 'openai', true],
  ['tech', 'anthropic', true],
  ['tech', 'google-gemini', true],
  ['tech', 'github', true],
  ['tech', 'microsoft', true],
  ['tech', 'cloudflare', true],
  ['tech', 'jetbrains', false],
  ['tech', 'docker', false],
  ['social', 'telegram', true],
  ['social', 'twitter', true],
  ['social', 'discord', false],
  ['streaming', 'netflix', true],
  ['streaming', 'spotify', false],
  ['productivity', 'notion', false],
  ['productivity', 'figma', false],
].map(([category, stem, installed]) => ({
  name: 'geosite-' + stem,
  url: `https://example.invalid/geosite/${stem}.mrs`,
  category: category as string,
  installed: installed as boolean,
  selected: ['openai', 'anthropic', 'github', 'google-gemini'].includes(stem as string),
}));

const GEOIP_CATALOG: RuleSetEntry[] = [
  ['tech', 'telegram', true],
  ['tech', 'cloudflare', true],
  ['tech', 'google', false],
].map(([category, stem, installed]) => ({
  name: 'geoip-' + stem,
  url: `https://example.invalid/geoip/${stem}.mrs`,
  category: category as string,
  installed: installed as boolean,
  selected: false,
}));

export function ruleSets(wl: Whitelist = whitelist()): RuleSets {
  const mark = (items: RuleSetEntry[], selected: string[]) =>
    items.map((i) => ({ ...i, selected: selected.includes(i.name) }));
  return {
    geosites: {
      catalog: mark(GEOSITE_CATALOG, wl.geosites),
      domain_suffix_examples: ['anthropic.com', 'claude.ai', 'cursor.com', 'figma.com', 'quora.com'],
    },
    geoips: {
      catalog: mark(GEOIP_CATALOG, wl.geoips),
      ip_cidr_examples: ['149.154.0.0/16', '91.108.0.0/16'],
    },
  };
}

/** GET /api/node/network — mirrors the Go handler's shape. */
export function network(): NodeNetwork {
  return {
    client_subnet: '10.1.3.0/24',
    ingress_iface: 'ens18',
    ingress_ip: '10.1.3.15',
    api_listen: '0.0.0.0:18080',
    api_tls: {
      auto_managed: true,
      not_after: '2027-12-01T10:00:00Z',
      sans: ['localhost', 'node-a', '127.0.0.1', '::1', '10.1.3.15'],
    },
  };
}

/** GET /api/node/signal — mirrors the Go handler's shape. */
export function signal(): NodeSignal {
  return {
    liveness_ip: '10.1.3.250',
    liveness_iface: 'lo',
    auto_failover: false,
    notify_on_state_change: true,
    ingress_ip: '10.1.3.15',
    return_gateway: '10.1.3.1',
  };
}

/** GET /api/watchdog/status — enough shape for the network page's signal card. */export function watchdogStatus(autoFailover: boolean) {
  return {
    state: 'healthy' as const,
    at: new Date().toISOString(),
    checks: [
      { name: 'engine_alive', ok: true, detail: 'clash-api 127.0.0.1:9090 answering' },
      { name: 'dataplane_rules', ok: true, detail: 'all 3 data-path checks passing (asserted 30s ago)' },
      { name: 'pool_healthy', ok: true, detail: '5 alive / 14 total (need 1)' },
    ],
    failing: [],
    fail_streak: 0,
    ok_streak: 49,
    fail_threshold: 3,
    recover_threshold: 3,
    liveness_ip: '10.1.3.250',
    liveness_up: true,
    auto_failover: autoFailover,
    last_transition: new Date(Date.now() - 3_600_000).toISOString(),
  };
}

/** GET /api/notifications/status — starts unconfigured like a fresh node. */
export function notifications(): NotificationsStatus {
  return {
    enabled: false,
    webhook_configured: false,
    signature_required: true,
    secret_configured: false,
    local_log_path: '/var/lib/turnout/notifications.log',
    dedup_window_sec: 300,
    aggregation_window_sec: 30,
    per_node_rate_limit_per_hour: 4,
    retry_attempts: 3,
  };
}

/** GET /api/notifications/recent — a handful of plausible JSONL rows. */
export function notificationLog(): NotificationEntry[] {
  const row = (minsAgo: number, outcome: string, type: string, subject: string, body = '') => ({
    at: new Date(Date.now() - minsAgo * 60_000).toISOString(),
    outcome,
    severity: 'info',
    type,
    node: type.startsWith('node') ? 'us-04' : undefined,
    subject,
    body,
  });
  return [
    row(3, 'delivered', 'watchdog', 'bypass node check pool_healthy: RECOVERED'),
    row(41, 'delivered', 'pool_changed', 'pool resized 6 → 7 (tier1 supply)'),
    row(97, 'webhook_failed', 'node_dead', 'node us-04 failed 3 consecutive probes', 'lark: HTTP 400 msg_type invalid'),
    row(150, 'dropped_dedup_or_rate_limit', 'node_slow', 'node us-07 RTT p50 above threshold'),
  ] as NotificationEntry[];
}

/** GET /api/ad-block — starts off, rule-set present on a healthy node. */
export function adBlock(): AdBlockState {
  return { enabled: false, rule_set_installed: true };
}

/** GET /api/adult-block — starts off, both rule-sets present, one exemption. */
export function adultBlock(): AdultBlockState {
  return {
    enabled: false,
    rule_set_installed: true,
    allow: ['example-health.org'],
  };
}

/** GET /api/xborder-log — starts disabled with defaults filled, like a fresh node. */
export function xborderLog(): XBorderLogView {
  return {
    config: {
      enabled: false,
      address: '',
      framing: 'lf',
      facility: 'local5',
      app_name: 'turnout-xborder',
      poll_interval_ms: 1000,
      queue_size: 10000,
      retain_days: 7,
    },
    status: {
      running: false,
      seq: 0,
      connected: false,
      sent: 0,
      dropped: 0,
      queued: 0,
      queue_size: 0,
      local: { dir: '/var/lib/turnout/xborder', retain_days: 7, written: 1312 },
    },
    data_plane_log_level: 'info',
  };
}

/* ── 线路观测 (GET /api/observability/user) ─────────────────────────────
 * 与后端聚合结果同形。192.168.1.43 演示「全部正常」，其余网段内地址演示
 * 线路异常（失败集中在 US-C30-02 → chatgpt.com），网段外地址演示无数据。
 */
export function observabilityUser(ip: string, window: string): ObsUserView {
  const now = new Date();
  const mins = window === '24h' ? 24 * 60 : 60;
  const from = new Date(now.getTime() - mins * MIN);
  const label = window === '24h' ? '24 小时' : '1 小时';
  const base: ObsUserView = {
    ip,
    window,
    from: from.toISOString(),
    to: now.toISOString(),
    verdict: 'no_data',
    summary: `近 ${label}没有该终端的跨境连接。`,
    connections: 0,
    failures: 0,
    total_failures: 0,
    rescued: 0,
    lines: [],
    targets: [],
    failure_list: [],
  };
  if (!/^192\.168\./.test(ip)) return base;

  const okLine: ObsLine = {
    node: 'US-A12-01', pool: 'default-pool', role: 'primary', status: 'ok',
    connections: 38, failures: 0, median_duration_ms: 320,
  };
  const idleLine: ObsLine = {
    node: 'JP-T02', pool: 'ai-pool', role: 'primary', status: 'no_data',
    connections: 0, failures: 0, median_duration_ms: 0,
  };

  if (ip.endsWith('.43')) {
    return {
      ...base,
      verdict: 'ok',
      summary: `近 ${label} 38 条连接全部正常。`,
      connections: 38,
      lines: [okLine, idleLine],
      targets: [
        { host: 'claude.ai', connections: 24, failures: 0, status: 'ok', lines: [{ node: 'US-A12-01', pool: 'default-pool', connections: 24, failures: 0, status: 'ok' }] },
        { host: 'chatgpt.com', connections: 14, failures: 0, status: 'ok', lines: [{ node: 'US-A12-01', pool: 'default-pool', connections: 14, failures: 0, status: 'ok' }] },
      ],
      failure_list: [],
    };
  }

  const edge = (node: string, conns: number, failures: number, status: ObsTarget['lines'][number]['status'], blame?: ObsTarget['lines'][number]['blame']) => ({
    node, pool: 'default-pool', connections: conns, failures, status, ...(blame ? { blame } : {}),
  });
  const okEdge = (node: string, conns: number) => edge(node, conns, 0, 'ok');
  const lines: ObsLine[] = [
    { node: 'US-C30-02', pool: 'default-pool', role: 'primary', status: 'abnormal', connections: 42, failures: 7, median_duration_ms: 1800 },
    { node: 'US-A12-01', pool: 'default-pool', role: 'secondary', status: 'ok', connections: 38, failures: 0, median_duration_ms: 320 },
    idleLine,
  ];
  const targets: ObsTarget[] = [
    {
      host: 'chatgpt.com', connections: 17, failures: 7, status: 'abnormal',
      lines: [edge('US-C30-02', 10, 7, 'abnormal', 'line'), edge('US-A12-01', 7, 0, 'ok')],
    },
    {
      host: 'claude.ai', connections: 6, failures: 0, status: 'ok',
      lines: [okEdge('US-C30-02', 3), okEdge('US-A12-01', 3)],
    },
    {
      host: 'www.youtube.com', connections: 12, failures: 0, status: 'ok',
      lines: [okEdge('US-C30-02', 5), okEdge('US-A12-01', 7)],
    },
    {
      host: 'github.com', connections: 14, failures: 0, status: 'ok',
      lines: [okEdge('US-C30-02', 4), okEdge('US-A12-01', 10)],
    },
    {
      host: 'accounts.google.com', connections: 12, failures: 0, status: 'ok',
      lines: [okEdge('US-C30-02', 6), okEdge('US-A12-01', 6)],
    },
    {
      host: 'api.anthropic.com', connections: 10, failures: 0, status: 'ok',
      lines: [okEdge('US-C30-02', 7), okEdge('US-A12-01', 3)],
    },
    {
      host: 'x.com', connections: 9, failures: 0, status: 'ok',
      lines: [okEdge('US-C30-02', 7), okEdge('US-A12-01', 2)],
    },
  ];
  const fail = (mAgo: number, reason: string, dur?: number, err?: string): ObsFailure => ({
    ts: new Date(now.getTime() - mAgo * MIN).toISOString(),
    host: 'chatgpt.com', node: 'US-C30-02', pool: 'default-pool', reason,
    ...(dur ? { duration_ms: dur } : {}),
    ...(err ? { error: err } : {}),
  });
  return {
    ...base,
    verdict: 'line',
    summary: `近 ${label} 7 次失败都走线路 US-C30-02；同样的目标走线路 US-A12-01 正常。`,
    connections: 100,
    failures: 7,
    total_failures: 8,
    rescued: 1,
    lines,
    targets,
    failure_list: [
      fail(4, 'dial_error', undefined, 'dial tcp 198.51.100.4:443: i/o timeout'),
      fail(8, 'no_response', 10400),
      fail(15, 'dial_error', undefined, 'dial tcp 198.51.100.4:443: i/o timeout'),
      fail(19, 'zero_bytes', 120),
      fail(26, 'dial_error', undefined, 'dial tcp 198.51.100.4:443: i/o timeout'),
    ],
  };
}

/* ── 池节点清单与每 IP 出口（2026-12-08） ───────────────────────────────
 * 与 GET /api/pools/nodes、GET /api/pool/terminals 同形。VIP 口径故意用
 * 节点名里的 IEPL/专线 示范「运营方声明」，不代表真实分类。
 */
const US_RE = /美国|🇺🇸|\bUS/;

// VIP 规则在 mock 里是可改的（PUT /api/pools/vip 会写这里），这样「编辑 →
// 预览 → 保存」的整条路径都能在浏览器里走通。
let vipRule = { node_pattern: 'IEPL|专线', nodes: [] as string[] };
const isVipName = (name: string) => {
  if (vipRule.nodes.includes(name)) return true;
  if (!vipRule.node_pattern) return false;
  try {
    return new RegExp(vipRule.node_pattern).test(name);
  } catch {
    return false;
  }
};

export function poolNodes(): PoolsNodesView {
  const all = nodes();
  const short = (n: NodeHealth) => n.name.slice(n.name.indexOf('/') + 1);
  const ai = all.filter((n) => US_RE.test(short(n)));
  const aiSet = new Set(ai.map((n) => n.name));

  const toEntry = (n: NodeHealth, member: boolean, candidate: boolean): PoolNodeEntry => ({
    name: n.name,
    subscription: n.sub || n.name.split('/')[0],
    type: 'trojan',
    server: 'edge.example.net',
    vip: isVipName(n.name),
    member,
    candidate,
    health: n,
  });
  const tally = (nodesIn: PoolNodeEntry[]) => ({
    vip_count: nodesIn.filter((n) => n.vip).length,
    normal_count: nodesIn.filter((n) => !n.vip).length,
  });

  const aiNodes = ai.map((n) => toEntry(n, n.in_pool, true));
  const pool: PoolClassView = {
    name: 'ai-pool',
    node_pattern: '美国|🇺🇸|\\bUS',
    size: 4,
    per_terminal: true,
    membership_published: true,
    member_count: aiNodes.filter((n) => n.member).length,
    ...tally(aiNodes),
    nodes: aiNodes,
  };

  const otherNodes = all.filter((n) => !aiSet.has(n.name)).map((n) => toEntry(n, n.in_pool, true));
  const other: PoolClassView = {
    name: '',
    per_terminal: true,
    membership_published: true,
    member_count: otherNodes.filter((n) => n.member).length,
    ...tally(otherNodes),
    nodes: otherNodes,
  };

  const seen = new Set<string>();
  let vipCount = 0;
  [...aiNodes, ...otherNodes].forEach((n) => {
    if (n.vip && !seen.has(n.name)) {
      seen.add(n.name);
      vipCount++;
    }
  });

  return {
    generated_at: iso(0),
    subnet: SUBNET,
    node_count: all.length,
    vip: { node_pattern: vipRule.node_pattern, nodes: [...vipRule.nodes], count: vipCount },
    pools: [pool],
    other,
  };
}

export type MockPin = { default?: string; pools?: Record<string, string> };

/** 把 mock 的 pin 叠加到一个 terminal 响应上，形状与真实 PUT 的返回一致。 */
export function applyMockPins(t: TerminalAssignment, pin?: MockPin): TerminalAssignment {
  if (!pin) return t;
  const out: TerminalAssignment = { ...t, pools: (t.pools || []).map((p) => ({ ...p })) };
  if (pin.default) {
    out.pinned = pin.default;
    out.group_name = 'fb-pin-' + t.ip;
    out.primary = { name: pin.default, alive: true };
  }
  (out.pools || []).forEach((p) => {
    const node = pin.pools?.[p.pool];
    if (node) {
      p.pinned = node;
      p.group_name = 'fb-' + p.pool + '-pin-' + t.ip;
      p.primary = { name: node, alive: true };
    }
  });
  return out;
}

/**
 * /16 的 suffix 桶模式，与真实 handler 一致：1024 行，每行是低 10 位相同的
 * 1024 个地址。ip 列显示的是桶的后缀形式（0.0.x.y），不是真实地址 ——
 * 生产网段就是 192.168.0.0/16，mock 跟它一致才能在浏览器里看到真实形态。
 */
export function poolTerminals(pins: Record<string, MockPin> = {}): TerminalExitsView {
  const rows: TerminalExitRow[] = [];
  for (let i = 0; i < 1024; i++) {
    const octet3 = i >> 8;
    const octet4 = i & 255;
    // 用桶里的一个真实地址去算出口，保证同一个桶每次渲染结果一致。
    const t = applyMockPins(terminal(`192.168.${octet3}.${octet4}`));
    const ip = `0.0.${octet3}.${octet4}`;
    rows.push({
      ip,
      match: ip + '/10',
      bucket: true,
      default: {
        primary: t.primary?.name,
        secondary: t.secondary?.name,
        group_name: t.group_name,
      },
      pools: (t.pools || []).map((p) => ({
        pool: p.pool,
        primary: p.primary?.name,
        secondary: p.secondary?.name,
        group_name: p.group_name,
      })),
    });
  }

  // pin 是按地址的 /32 规则，落在某个桶里；桶行不显示它，但列表必须列出来，
  // 否则运营方钉过之后在页面上找不到自己那条。
  const pinRows: TerminalPin[] = [];
  Object.entries(pins).forEach(([ip, p]) => {
    if (p.default) pinRows.push({ ip, class: '', node: p.default, applied: true });
    Object.entries(p.pools || {}).forEach(([cls, node]) => {
      if (node) pinRows.push({ ip, class: cls, node, applied: true });
    });
  });

  return {
    subnet: SUBNET,
    bucket_mode: true,
    total: rows.length,
    pools: ['ai-pool'],
    pins: pinRows,
    terminals: rows,
  };
}

/**
 * GET /api/pool/terminals/active 的 mock 视图：真实终端地址 + 出口。
 *
 * 不生成桶。真实节点上终端来自三处——已固定的地址、ARP 邻居表、mihomo
 * 当前连接的来源；mock 用一组固定地址模拟这三种证据，好让页面在没有
 * 「在线」终端时也能看到「在网」「已固定」两种状态。
 */
export function activeTerminals(pins: Record<string, MockPin> = {}): ActiveTerminalsView {
  const live: { ip: string; connections: number }[] = [
    { ip: '192.168.1.42', connections: 14 },
    { ip: '192.168.1.43', connections: 3 },
    { ip: '192.168.1.88', connections: 1 },
  ];
  const neighbours = ['192.168.1.42', '192.168.1.43', '192.168.1.57', '192.168.1.88', '192.168.1.61'];
  // 最近出现、此刻没有连接：真实节点由 30 分钟窗口的采样器提供。
  const recent: { ip: string; minutesAgo: number }[] = [{ ip: '192.168.1.77', minutesAgo: 12 }];

  const seen = new Map<string, { connections: number; neighbour: boolean; last?: string }>();
  const slot = (ip: string) => {
    let e = seen.get(ip);
    if (!e) {
      e = { connections: 0, neighbour: false };
      seen.set(ip, e);
    }
    return e;
  };
  Object.keys(pins).forEach(slot);
  live.forEach((l) => {
    slot(l.ip).connections = l.connections;
    slot(l.ip).last = iso(0);
  });
  neighbours.forEach((ip) => (slot(ip).neighbour = true));
  recent.forEach((r) => (slot(r.ip).last = iso(r.minutesAgo * MIN)));

  const ips = [...seen.keys()].sort((a, b) => {
    const v = (ip: string) => ip.split('.').reduce((n, o) => n * 256 + Number(o), 0);
    return v(a) - v(b);
  });

  const terminals: ActiveTerminalRow[] = ips.map((ip) => {
    const t = applyMockPins(terminal(ip), pins[ip]);
    const e = seen.get(ip)!;
    return {
      ip,
      connections: e.connections,
      neighbour: e.neighbour,
      last_seen: e.last,
      default: {
        primary: t.primary?.name,
        secondary: t.secondary?.name,
        group_name: t.group_name,
        pinned: t.pinned,
      },
      pools: (t.pools || []).map((p) => ({
        pool: p.pool,
        primary: p.primary?.name,
        secondary: p.secondary?.name,
        group_name: p.group_name,
        pinned: p.pinned,
      })),
    };
  });

  const pinRows: TerminalPin[] = [];
  Object.entries(pins).forEach(([ip, p]) => {
    if (p.default) pinRows.push({ ip, class: '', node: p.default, applied: true });
    Object.entries(p.pools || {}).forEach(([cls, node]) => {
      if (node) pinRows.push({ ip, class: cls, node, applied: true });
    });
  });

  return {
    subnet: SUBNET,
    total: terminals.length,
    pools: ['ai-pool'],
    pins: pinRows,
    live_read: true,
    neighbour_read: true,
    seen_window_seconds: 1800,
    terminals,
  };
}

/**
 * GET / PUT /api/pools/vip 的 mock 视图。dry_run 只回显、不改 vipRule ——
 * 预览不落盘这一点必须和真实 handler 一致，否则前端的「未保存」提示会骗人。
 *
 * 正则语义按 JS RegExp 近似（真实节点用 Go RE2）；mock 只用于看界面。
 */
export function poolVIP(dryRun = false, next?: { node_pattern?: string; nodes?: string[] }): {
  node_pattern: string;
  nodes: string[];
  matched: string[];
  unmatched: string[];
} {
  const rule = next || vipRule;
  const pattern = (rule.node_pattern || '').trim();
  const nodes = Array.from(new Set((rule.nodes || []).map((n) => n.trim()).filter(Boolean)));
  if (next && !dryRun) vipRule = { node_pattern: pattern, nodes };

  let re: RegExp | null = null;
  try {
    re = pattern ? new RegExp(pattern) : null;
  } catch {
    re = null;
  }
  const tags = nodes_().map((n) => n);
  const matched = tags.filter((t) => nodes.includes(t) || (re ? re.test(t) : false));
  const unmatched = nodes.filter((t) => !tags.includes(t));
  return { node_pattern: pattern, nodes, matched, unmatched };
}

/** 所有已加载节点 tag（供 unmatched 判断）。 */
function nodes_(): string[] {
  return nodes().map((n) => n.name);
}
