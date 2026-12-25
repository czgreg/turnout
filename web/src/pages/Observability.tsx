import { useCallback, useEffect, useMemo, useState } from 'react';
import { Alert, Button, Card, Radio, Select, Spin, Tooltip } from '@arco-design/web-react';
import { IconDown, IconRefresh, IconRight } from '@arco-design/web-react/icon';
import * as api from '../api';
import type {
  ActiveTerminalsView,
  NodeHealth,
  ObsLine,
  ObsStatus,
  ObsTarget,
  ObsTargetLine,
  ObsUserView,
  PoolClassView,
  PoolNodeEntry,
  PoolsNodesView,
} from '../types';
import type { Snapshot } from '../snapshot';
import { fmtMs, fmtRate, probeLabel } from '../format';

/* 线路观测：按终端（= 终端 IP）看 用户 → 线路 → 目标 的跨境连接。
 *
 * 路径图数据来自 GET /api/observability/user —— 后端聚合本机留存 7 天的
 * 跨境记录（/var/lib/turnout/xborder），按「窗口内首次失败之后」的对照记录
 * 归因到线路或目标，没有对照就是「待查」。
 *
 * 出口节点总览直接读 /api/pools/nodes 与快照里的 /api/nodes/health，
 * 和「池节点」「节点状态」两页同源，不重新算一遍。
 */

const USER_REFRESH_MS = 15000;
const IP_RE = /^\d{1,3}(\.\d{1,3}){3}$/;

const statusCls = (s?: string) =>
  s === 'abnormal' ? 'is-bad' : s === 'pending' ? 'is-pending' : s === 'no_data' ? 'is-none' : 'is-ok';

const statusText = (s?: string) =>
  s === 'abnormal' ? '异常' : s === 'pending' ? '待查' : s === 'no_data' ? '无数据' : '正常';

/** 节点 tag 是 "<订阅>/<节点名>"，图里只显示节点名，完整 tag 放 title。 */
const shortNode = (n: string) => (n.includes('/') ? n.slice(n.indexOf('/') + 1) : n);

const verdictTone = (v: string) => (v === 'line' || v === 'target' ? 'is-bad' : v === 'pending' ? 'is-pending' : v === 'ok' ? 'is-ok' : 'is-none');

function fmtWhen(ts: string, win: string): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts || '—';
  const p = (n: number) => String(n).padStart(2, '0');
  const hm = `${p(d.getHours())}:${p(d.getMinutes())}`;
  return win === '24h' ? `${p(d.getMonth() + 1)}-${p(d.getDate())} ${hm}` : hm;
}

export default function ObservabilityPage({ snap }: { snap: Snapshot }) {
  const [ip, setIp] = useState('');
  const [win, setWin] = useState<'1h' | '24h'>('1h');
  const [view, setView] = useState<ObsUserView | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState('');
  const [terminals, setTerminals] = useState<ActiveTerminalsView | null>(null);
  const [poolNodes, setPoolNodes] = useState<PoolsNodesView | null>(null);

  // 终端候选：已钉住的、在网的都在 /api/pool/terminals/active 里；空闲终端
  // 允许在输入框里直接填 IP。
  useEffect(() => {
    let cancelled = false;
    api
      .getActiveTerminals()
      .then((v) => {
        if (cancelled) return;
        setTerminals(v);
        setIp((cur) => cur || v.terminals[0]?.ip || '');
      })
      .catch(() => {
        /* 列表拿不到时仍可在输入框填 IP */
      });
    api
      .getPoolNodes()
      .then((v) => {
        if (!cancelled) setPoolNodes(v);
      })
      .catch(() => {
        /* 总览卡片单独显示原因 */
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const ipValid = IP_RE.test(ip);

  const loadUser = useCallback(
    async (quiet: boolean) => {
      if (!ipValid) return;
      if (!quiet) setLoading(true);
      try {
        const v = await api.getObservabilityUser(ip, win);
        setView(v);
        setErr('');
      } catch (e) {
        setErr((e as Error).message);
        if (!quiet) setView(null);
      } finally {
        if (!quiet) setLoading(false);
      }
    },
    [ip, ipValid, win],
  );

  useEffect(() => {
    void loadUser(false);
    const t = setInterval(() => void loadUser(true), USER_REFRESH_MS);
    return () => clearInterval(t);
  }, [loadUser]);

  const ips = useMemo(() => {
    const set = new Set<string>();
    (terminals?.terminals || []).forEach((t) => set.add(t.ip));
    return Array.from(set);
  }, [terminals]);

  const reload = () => {
    void loadUser(false);
    api.getPoolNodes().then(setPoolNodes, () => {});
  };

  return (
    <div className="page">
      <Card bordered={false} className="mb">
        <div className="obs-top">
          <div>
            <div className="obs-title">线路观测</div>
            <div className="obs-sub">用户 → 线路 → 目标 · 仅跨境连接</div>
          </div>
          <div className="obs-controls">
            <Select
              className="obs-user"
              showSearch
              allowCreate
              placeholder="选择或输入终端 IP"
              value={ip || undefined}
              onChange={(v) => setIp(String(v || '').trim())}
              options={ips.map((x) => ({ label: x, value: x }))}
              filterOption={(input, option) => String(option.props.value).includes(input)}
            />
            <Radio.Group type="button" size="small" value={win} onChange={setWin}>
              <Radio value="1h">1 小时</Radio>
              <Radio value="24h">24 小时</Radio>
            </Radio.Group>
            <Button size="small" icon={<IconRefresh />} loading={loading} onClick={reload}>
              刷新
            </Button>
          </div>
        </div>

        {!ip && <div className="obs-empty">选择一个终端 IP 查看它的跨境路径。</div>}
        {ip && !ipValid && <Alert type="warning" content="请输入 IPv4 地址，例如 10.100.6.42。" />}
        {err && <Alert type="error" content={err} className="mb" />}
        {view && ipValid && (
          <>
            <div className={'obs-verdict ' + verdictTone(view.verdict)}>
              <span className="dot" />
              <span>{view.summary}</span>
              {view.rescued > 0 && <span className="dim small">（另有 {view.rescued} 次失败已被备用线路自动绕开）</span>}
            </div>
            <PathDiagram view={view} />
            <FailureTable view={view} />
          </>
        )}
        {ipValid && !view && loading && (
          <div className="obs-empty">
            <Spin tip="正在读取本地跨境记录…" />
          </div>
        )}
      </Card>

      <ExitOverview snap={snap} poolNodes={poolNodes} />
    </div>
  );
}

/* ── 路径图 ───────────────────────────────────────────────────────────── */

const SVG_W = 680;
const LINE_H = 58;
const LINE_PITCH = 92;
const TGT_H = 48;
const TGT_PITCH = 72;

interface DTarget extends ObsTarget {
  label: string;
  agg?: boolean;
}

function displayTargets(targets: ObsTarget[]): DTarget[] {
  const list = targets || [];
  if (list.length <= 4) return list.map((t) => ({ ...t, label: t.host }));
  const main = list.slice(0, 3);
  const rest = list.slice(3);
  const byKey = new Map<string, ObsTargetLine>();
  rest.forEach((t) =>
    t.lines.forEach((e) => {
      const k = e.node + '\x00' + e.pool;
      const cur = byKey.get(k);
      if (cur) {
        cur.connections += e.connections;
        cur.failures += e.failures;
        if (cur.failures > 0) cur.status = 'abnormal';
      } else {
        byKey.set(k, { ...e });
      }
    }),
  );
  const failures = rest.reduce((n, t) => n + t.failures, 0);
  const status: ObsStatus = rest.some((t) => t.status === 'abnormal')
    ? 'abnormal'
    : rest.some((t) => t.status === 'pending')
      ? 'pending'
      : 'ok';
  return [
    ...main.map((t) => ({ ...t, label: t.host })),
    {
      host: '',
      label: `其他 ${rest.length} 个目标`,
      connections: rest.reduce((n, t) => n + t.connections, 0),
      failures,
      status,
      lines: Array.from(byKey.values()),
      agg: true,
    },
  ];
}

interface Edge {
  li: number;
  ti: number;
  conns: number;
  failures: number;
  tone: string;
}

function PathDiagram({ view }: { view: ObsUserView }) {
  const lines: ObsLine[] = view.lines || [];
  const tgts = displayTargets(view.targets);
  if (!lines.length) {
    return <div className="obs-empty">当前没有可展示的线路（终端不在网段内或路由池为空），窗口内也没有观察到出口节点。</div>;
  }
  const linesH = (lines.length - 1) * LINE_PITCH + LINE_H;
  const tgtsH = tgts.length ? (tgts.length - 1) * TGT_PITCH + TGT_H : 0;
  const contentH = Math.max(linesH, tgtsH, 96);
  const top = 26;
  const cy = top + contentH / 2;
  const userY = cy - 36;
  const linesTop = cy - linesH / 2;
  const tgtsTop = cy - tgtsH / 2;
  const legendY = top + contentH + 30;
  const footY = legendY + 26;
  const H = footY + 12;

  const lineCy = lines.map((_, i) => linesTop + LINE_H / 2 + i * LINE_PITCH);
  const tgtCy = tgts.map((_, i) => tgtsTop + TGT_H / 2 + i * TGT_PITCH);

  const edges: Edge[] = [];
  lines.forEach((l, li) =>
    tgts.forEach((t, ti) => {
      const e = t.lines.find((x) => x.node === l.node && x.pool === l.pool);
      if (!e || (e.connections === 0 && e.failures === 0)) return;
      const tone = e.failures > 0 ? 'is-bad' : l.status === 'abnormal' ? 'is-mute' : l.status === 'pending' ? 'is-pending' : 'is-ok';
      edges.push({ li, ti, conns: e.connections, failures: e.failures, tone });
    }),
  );
  const maxConns = Math.max(1, ...edges.map((e) => e.conns));
  const edgeW = (c: number) => 1.5 + 6.5 * Math.sqrt(c / maxConns);

  const userToLine = (ly: number) => `M156 ${cy} C192 ${cy} 192 ${ly} 228 ${ly}`;
  const lineToTgt = (ly: number, ty: number) => `M404 ${ly} C438 ${ly} 438 ${ty} 474 ${ty}`;

  const pools = Array.from(new Set(lines.map((l) => l.pool).filter(Boolean))).join(' · ') || '无线路';
  const a11y = `用户 ${view.ip} 到 ${lines.length} 条线路再到 ${tgts.length} 个目标的路径图：${view.summary}`;

  return (
    <svg className="obs-svg" viewBox={`0 0 ${SVG_W} ${H}`} role="img" aria-label={a11y}>
      <title>用户路径图</title>
      <desc>{view.summary}</desc>

      {/* 用户 → 线路 */}
      {lines.map((l, i) => {
        const ly = lineCy[i];
        const hasOk = edges.some((e) => e.li === i);
        if (!hasOk) return null;
        const tone = l.status === 'abnormal' ? 'is-bad' : l.status === 'pending' ? 'is-pending' : 'is-ok';
        const c = lines[i].connections;
        const w = edgeW(Math.max(1, c));
        return (
          <g key={'ul' + i}>
            <path className={'obs-edge obs-edge-base ' + tone} d={userToLine(ly)} strokeWidth={w} />
            {c > 0 && (
              <path className={'obs-edge obs-edge-flow obs-flow ' + tone} d={userToLine(ly)} strokeWidth={Math.max(1, w * 0.38)} />
            )}
          </g>
        );
      })}

      {/* 线路 → 目标：正常流动，失败静止断开 */}
      {edges.map((e) => {
        const ly = lineCy[e.li];
        const ty = tgtCy[e.ti];
        const d = lineToTgt(ly, ty);
        const w = edgeW(e.conns);
        if (e.failures > 0) {
          const midY = (ly + ty) / 2;
          const mx = 438.75;
          // 标签放在两张卡片上沿之上，避免压住卡片文字。
          const labelY = Math.min(linesTop + e.li * LINE_PITCH, tgtsTop + e.ti * TGT_PITCH) - 8;
          return (
            <g key={`e${e.li}-${e.ti}`}>
              <path className={'obs-edge obs-edge-solid ' + e.tone} d={d} strokeWidth={Math.max(2.5, w * 0.6)} />
              <rect className="obs-break-gap" x={mx - 3.5} y={midY - 9} width={7} height={18} rx={1.5} />
              <line className="obs-break-line" x1={mx} y1={midY - 10.5} x2={mx} y2={midY + 10.5} />
              <text className="ts obs-break-label" x={mx} y={labelY} textAnchor="middle">
                {e.failures} 次失败 · 断流
              </text>
            </g>
          );
        }
        return (
          <g key={`e${e.li}-${e.ti}`}>
            <path className={'obs-edge obs-edge-base ' + e.tone} d={d} strokeWidth={w} />
            <path className={'obs-edge obs-edge-flow obs-flow ' + e.tone} d={d} strokeWidth={Math.max(1, w * 0.38)} />
          </g>
        );
      })}

      {/* 用户卡片 */}
      <g>
        <rect className="obs-node" x={20} y={userY} width={136} height={72} rx={10} />
        <circle className="obs-dot is-ok" cx={36} cy={userY + 21} r={3.5} />
        <text className="th" x={46} y={userY + 21} dominantBaseline="central">
          {view.ip}
        </text>
        <text className="ts" x={34} y={userY + 42} dominantBaseline="central">
          终端用户
        </text>
        <text className="ts" x={34} y={userY + 59} dominantBaseline="central">
          {pools}
        </text>
      </g>

      {/* 线路卡片 */}
      {lines.map((l, i) => {
        const y = linesTop + i * LINE_PITCH;
        const none = l.status === 'no_data';
        return (
          <g key={'l' + l.node + l.pool}>
            <title>{l.node}</title>
            <rect
              className={'obs-node ' + statusCls(l.status) + (none ? ' obs-node-none' : '')}
              x={228}
              y={y}
              width={176}
              height={LINE_H}
              rx={10}
            />
            <circle className={'obs-dot ' + statusCls(l.status)} cx={242} cy={y + 19} r={3.5} />
            <text className={'th' + (none ? ' obs-dim-text' : '')} x={252} y={y + 19} dominantBaseline="central">
              {shortNode(l.node)}
            </text>
            <text className={'ts obs-st-text ' + statusCls(l.status)} x={396} y={y + 19} textAnchor="end" dominantBaseline="central">
              {statusText(l.status)}
            </text>
            <text className="ts" x={242} y={y + 40} dominantBaseline="central">
              {none
                ? '这段时间没有连接'
                : `${l.connections} 条 · 失败 ${l.failures}${l.median_duration_ms ? ` · 中位 ${fmtMs(l.median_duration_ms)}` : ''}`}
            </text>
          </g>
        );
      })}

      {/* 目标卡片 */}
      {tgts.map((t, j) => {
        const y = tgtsTop + j * TGT_PITCH;
        const none = t.status === 'no_data';
        return (
          <g key={'t' + (t.host || t.label)}>
            <rect
              className={'obs-node ' + statusCls(t.status) + (none ? ' obs-node-none' : '')}
              x={474}
              y={y}
              width={186}
              height={TGT_H}
              rx={10}
            />
            <circle className={'obs-dot ' + statusCls(t.status)} cx={488} cy={y + 17} r={3.5} />
            <text className={'th' + (t.agg || none ? ' obs-dim-text' : '')} x={498} y={y + 17} dominantBaseline="central">
              {t.label.length > 24 ? t.label.slice(0, 23) + '…' : t.label}
            </text>
            <text className="ts" x={488} y={y + 34} dominantBaseline="central">
              {none ? '这段时间没有连接' : `${t.connections} 条 · 失败 ${t.failures}`}
            </text>
          </g>
        );
      })}

      {/* 图例 */}
      <g>
        <circle className="obs-dot is-ok" cx={24} cy={legendY} r={3.5} />
        <text className="ts" x={32} y={legendY} dominantBaseline="central">正常</text>
        <circle className="obs-dot is-bad" cx={88} cy={legendY} r={3.5} />
        <text className="ts" x={96} y={legendY} dominantBaseline="central">异常</text>
        <circle className="obs-dot is-pending" cx={152} cy={legendY} r={3.5} />
        <text className="ts" x={160} y={legendY} dominantBaseline="central">待查</text>
        <circle className="obs-dot is-none" cx={216} cy={legendY} r={3.5} />
        <text className="ts" x={224} y={legendY} dominantBaseline="central">无数据</text>
        <text className="ts obs-dim-text" x={660} y={legendY} textAnchor="end" dominantBaseline="central">
          线宽 = 连接数
        </text>
        <text className="ts obs-dim-text" x={24} y={footY} dominantBaseline="central">
          虚线流动方向 = 用户 → 目标，所有连线速度一致；线条停止并断开 = 失败。
        </text>
      </g>
    </svg>
  );
}

/* ── 失败明细 ─────────────────────────────────────────────────────────── */

function reasonText(reason: string, durMs?: number): string {
  if (reason === 'dial_error') return '拨号失败';
  if (reason === 'no_response') return `无响应 ${durMs ? Math.max(1, Math.round(durMs / 1000)) + 's' : ''}`.trim();
  if (reason === 'zero_bytes') return '字节为 0';
  return reason;
}

function FailureTable({ view }: { view: ObsUserView }) {
  const rows = view.failure_list || [];
  const hidden = Math.max(0, view.total_failures - view.failures);
  const meta = rows.length
    ? `最近 ${rows.length} 条${view.total_failures > rows.length ? ` · 共 ${view.total_failures} 次` : ''} · 只列失败`
    : '只列失败';
  return (
    <div>
      <div className="obs-fail-head">
        <span className="obs-fail-title">失败明细</span>
        <span className="dim small">
          {meta}
          {hidden > 0 && ` · 已自动绕开 ${hidden} 次`}
        </span>
      </div>
      {rows.length === 0 ? (
        <div className="obs-empty">这段时间没有失败记录。</div>
      ) : (
        <table className="obs-table">
          <thead>
            <tr>
              <th className="t-time">时间</th>
              <th>目标</th>
              <th className="t-line">线路</th>
              <th className="t-reason">原因</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((f, i) => (
              <tr key={f.ts + f.host + i}>
                <td className="t-time">{fmtWhen(f.ts, view.window)}</td>
                <td title={f.host}>{f.host}</td>
                <td className="t-line obs-line-bad" title={f.node || '未知'}>
                  {f.node || '—'}
                </td>
                <td className="t-reason">
                  <Tooltip content={f.error || reasonText(f.reason, f.duration_ms)}>
                    <span className={'obs-pill' + (f.reason === 'dial_error' ? ' is-bad' : '')}>
                      {reasonText(f.reason, f.duration_ms)}
                    </span>
                  </Tooltip>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

/* ── 出口节点总览 ─────────────────────────────────────────────────────── */

interface NodeState {
  cls: string;
  text: string;
  meta: string;
  probe: string;
  probeBad: boolean;
}

function nodeState(h?: NodeHealth): NodeState {
  if (!h) return { cls: 'is-none', text: '无数据', meta: '无探测结果', probe: '', probeBad: false };
  const probes = Object.entries(h.probes || {});
  const failed = probes.filter(([, p]) => !p.ok).map(([n]) => probeLabel(n));
  const probe = failed.length
    ? `${failed.join('、')} 失败`
    : probes.length
      ? `${probeLabel(probes[0][0])} 通过`
      : h.passive && h.passive.failed_window > 0
        ? `被动失败 ${h.passive.failed_window} 次`
        : '';
  const probeBad = failed.length > 0 || (!probes.length && !!h.passive && h.passive.failed_window > 0);
  const failRate = fmtRate(h.fail_rate);
  if (h.alive && h.qualified) {
    return { cls: 'is-ok', text: '正常', meta: `失败率 ${failRate} · p50 ${fmtMs(h.rtt_p50_ms)}`, probe, probeBad };
  }
  if (!h.alive) {
    if ((h.fail_rate || 0) >= 0.5 || (h.strikes || 0) >= 3) {
      return { cls: 'is-bad', text: '异常', meta: `失败率 ${failRate}`, probe, probeBad };
    }
    return { cls: 'is-pending', text: '待查', meta: `失败率 ${failRate} · 样本不足`, probe, probeBad };
  }
  // alive 但未达标
  return {
    cls: 'is-pending',
    text: '待查',
    meta: `失败率 ${failRate}${h.reason ? ' · ' + h.reason : ' · 未达标'}`,
    probe,
    probeBad,
  };
}

const rank = (cls: string) => (cls === 'is-bad' ? 0 : cls === 'is-pending' ? 1 : cls === 'is-none' ? 2 : 3);

function NodeTile({ n, compact }: { n: PoolNodeEntry; compact?: boolean }) {
  const st = nodeState(n.health);
  const name = n.name.includes('/') ? n.name.slice(n.name.indexOf('/') + 1) : n.name;
  return (
    <div className={'ov-tile ' + st.cls} title={n.name}>
      <div className="ov-tile-head">
        <span className={'ov-dot ' + st.cls} />
        <span className="ov-tile-name">{name}</span>
        <span className={'ov-tile-st ' + st.cls}>{st.text}</span>
      </div>
      {!compact && (
        <>
          <div className="ov-tile-meta">{st.meta}</div>
          {st.probe && <div className={'ov-tile-probe ' + (st.probeBad ? 'err' : 'dim')}>{st.probe}</div>}
        </>
      )}
      {compact && <div className="ov-tile-meta">{st.meta}</div>}
    </div>
  );
}

function poolLabel(c: PoolClassView): string {
  return c.name || 'default-pool';
}

function ExitOverview({ snap, poolNodes }: { snap: Snapshot; poolNodes: PoolsNodesView | null }) {
  const [showOk, setShowOk] = useState<Record<string, boolean>>({});
  const [showCand, setShowCand] = useState<Record<string, boolean>>({});
  const health = snap.health.data;

  const probeName = health?.thresholds?.Probes?.[0]?.Name;
  const probeMeta = useMemo(() => {
    if (!poolNodes) return '';
    if (!health) return '评分器未运行';
    const all: PoolNodeEntry[] = [];
    const seen = new Set<string>();
    [...poolNodes.pools, poolNodes.other].forEach((c) =>
      c.nodes.forEach((n) => {
        if (n.member && !seen.has(n.name)) {
          seen.add(n.name);
          all.push(n);
        }
      }),
    );
    if (!probeName) return `成员 ${all.length} 个`;
    const withProbe = all.filter((n) => n.health?.probes?.[probeName]);
    const passed = withProbe.filter((n) => n.health?.probes?.[probeName]?.ok).length;
    return `探测 ${probeLabel(probeName)} 通过 ${passed} / ${withProbe.length || all.length}`;
  }, [poolNodes, health, probeName]);

  if (!poolNodes) {
    if (snap.health.err) {
      return (
        <Card bordered={false} title="出口节点总览">
          <Alert type="warning" content={'节点清单暂不可用：' + snap.health.err} />
        </Card>
      );
    }
    return (
      <Card bordered={false} title="出口节点总览">
        <Spin />
      </Card>
    );
  }

  // 默认池（other）排在前面：它是大多数终端的出口。
  const classes = [poolNodes.other, ...poolNodes.pools].filter((c) => c.nodes.length > 0);

  return (
    <Card
      bordered={false}
      title="出口节点总览"
      extra={<span className="dim small">{probeMeta}</span>}
    >
      {classes.map((c) => {
        const key = poolLabel(c);
        const members = c.nodes.filter((n) => n.member).map((n) => ({ n, st: nodeState(n.health) }));
        const candidates = c.nodes.filter((n) => !n.member && n.candidate);
        members.sort((a, b) => rank(a.st.cls) - rank(b.st.cls) || a.n.name.localeCompare(b.n.name));
        const bad = members.filter((x) => x.st.cls !== 'is-ok');
        const ok = members.filter((x) => x.st.cls === 'is-ok');
        const okOpen = !!showOk[key];
        const candOpen = !!showCand[key];
        const shownOk = okOpen ? ok : ok.slice(0, 6);
        const hiddenOk = ok.length - shownOk.length;
        return (
          <div className="ov-class" key={key}>
            <div className="ov-class-head">
              <span className="ov-class-name">{key}</span>
              <span className="dim small">
                {members.length} 个节点
                {!c.membership_published && ' · 成员待发布'}
              </span>
            </div>
            {members.length === 0 ? (
              <div className="dim small">该池还没有成员节点。</div>
            ) : (
              <div className="ov-grid">
                {[...bad, ...shownOk].map(({ n }) => (
                  <NodeTile key={n.name} n={n} />
                ))}
              </div>
            )}
            {hiddenOk > 0 && (
              <button className="ov-toggle" onClick={() => setShowOk((s) => ({ ...s, [key]: true }))}>
                <IconDown /> 其余 {hiddenOk} 个节点正常
              </button>
            )}
            {okOpen && ok.length > 6 && (
              <button className="ov-toggle" onClick={() => setShowOk((s) => ({ ...s, [key]: false }))}>
                <IconRight /> 收起正常节点
              </button>
            )}
            {candidates.length > 0 && (
              <>
                <button className="ov-toggle" onClick={() => setShowCand((s) => ({ ...s, [key]: !s[key] }))}>
                  {candOpen ? <IconDown /> : <IconRight />}
                  {candOpen ? `收起候选（${candidates.length}）` : `其他候选 ${candidates.length} 个已折叠`}
                </button>
                {candOpen && (
                  <div className="ov-grid mt">
                    {candidates.map((n) => (
                      <NodeTile key={n.name} n={n} compact />
                    ))}
                  </div>
                )}
              </>
            )}
          </div>
        );
      })}
    </Card>
  );
}
