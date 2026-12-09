import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Card,
  Empty,
  Input,
  Message,
  Modal,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Tooltip,
} from '@arco-design/web-react';
import type { TableColumnProps } from '@arco-design/web-react';
import { IconEdit, IconRefresh, IconSearch } from '@arco-design/web-react/icon';
import * as api from '../api';
import type {
  ActiveTerminalRow,
  ActiveTerminalsView,
  PoolNodeEntry,
  PoolsNodesView,
  TerminalExit,
  TerminalPin,
} from '../types';

// 终端出口页：一行一台终端，列出它当前走的出口节点。
//
// 数据来自 GET /api/pool/terminals/active —— 节点有证据的地址：运营方钉住
// 的、ARP 邻居表里的、mihomo 当前连接的来源。路由单元（主机 / suffix 桶）
// 是实现细节，这个页面不展示、也不需要操作者理解；桶只影响同一个地址落在
// 哪个「单元」上，钉住仍是按地址的 /32 规则，不受影响。
//
// 编辑只钉 primary：secondary 仍由 HRW + 跨订阅选出，所以钉住的终端在节点
// 故障时照样切换，不会因为一个 pin 变成单点。

const classLabel = (name: string) => (name ? name.replace(/-pool$/, '').toUpperCase() : '默认（非 AI）');

const IP_RE = /^\d{1,3}(\.\d{1,3}){3}$/;

/** 把 last_seen 变成「3 分钟前」；解析失败就原样返回，不猜。 */
function ago(iso?: string): string {
  if (!iso) return '—';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const d = Date.now() - t;
  if (d < 60_000) return '刚刚';
  if (d < 3_600_000) return `${Math.floor(d / 60_000)} 分钟前`;
  if (d < 86_400_000) return `${Math.floor(d / 3_600_000)} 小时前`;
  return `${Math.floor(d / 86_400_000)} 天前`;
}

/** 一行里某类的当前 pin（没有则 undefined）。 */
function pinOf(pins: TerminalPin[], ip: string, cls: string): TerminalPin | undefined {
  return pins.find((p) => p.ip === ip && p.class === cls);
}

export default function TerminalExits() {
  const [view, setView] = useState<ActiveTerminalsView | null>(null);
  const [nodes, setNodes] = useState<PoolsNodesView | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState('');
  const [q, setQ] = useState('');
  // 空闲终端（此刻没有连接、ARP 也已过期）不会出现在列表里，所以保留一个
  // 按地址直接进入的入口。
  const [editing, setEditing] = useState<string | null>(null);
  const [editIp, setEditIp] = useState('');

  const load = useCallback(async () => {
    setLoading(true);
    setErr('');
    try {
      const [exits, inv] = await Promise.all([api.getActiveTerminals(), api.getPoolNodes()]);
      setView(exits);
      setNodes(inv);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  // VIP 集合：出口单元格里标出「这条链路落在 VIP 节点上」，这通常是运营方
  // 最想一眼确认的事（VIP 用户是否真的走了 VIP 节点）。
  const vipSet = useMemo(() => {
    const set = new Set<string>();
    if (nodes) [...nodes.pools, nodes.other].forEach((c) => c.nodes.forEach((n) => n.vip && set.add(n.name)));
    return set;
  }, [nodes]);

  // 每类可选的候选节点；默认类取「其他」里 candidate=true 的节点。
  const candidates = useMemo(() => {
    const m: Record<string, PoolNodeEntry[]> = {};
    (nodes?.pools || []).forEach((p) => {
      m[p.name] = p.nodes.filter((n) => n.candidate);
    });
    m[''] = (nodes?.other.nodes || []).filter((n) => n.candidate);
    return m;
  }, [nodes]);

  const startEdit = () => {
    const v = editIp.trim();
    if (!IP_RE.test(v)) {
      Message.error('请输入 IPv4 地址，例如 10.1.2.42');
      return;
    }
    setEditing(v);
  };

  const rows = useMemo(() => {
    const all = view?.terminals || [];
    const needle = q.trim();
    return needle ? all.filter((r) => r.ip.includes(needle)) : all;
  }, [view, q]);

  const columns: TableColumnProps<ActiveTerminalRow>[] = [
    {
      title: '终端',
      dataIndex: 'ip',
      fixed: 'left',
      width: 250,
      render: (_, r) => (
        <Space size={6}>
          <span className="mono">{r.ip}</span>
          {r.connections > 0 ? (
            <Tooltip content={`mihomo 当前有 ${r.connections} 条连接来自该终端`}>
              <Tag size="small" color="green">
                在线
              </Tag>
            </Tooltip>
          ) : r.last_seen ? (
            <Tooltip content={`最近一次观察到该终端的流量是 ${ago(r.last_seen)}，当前没有连接`}>
              <Tag size="small" color="arcoblue">
                最近
              </Tag>
            </Tooltip>
          ) : r.neighbour ? (
            <Tooltip content="邻居表里有该终端，当前没有代理流量（可能只是空闲，也可能不在代理范围内）">
              <Tag size="small">在网</Tag>
            </Tooltip>
          ) : (
            <Tooltip content="该终端只出现在已固定的出口配置里，当前未观察到流量">
              <Tag size="small" color="gold">
                已固定
              </Tag>
            </Tooltip>
          )}
          {r.connections === 0 && r.last_seen && <span className="dim small">{ago(r.last_seen)}</span>}
          {r.connections > 0 && <span className="dim small">{r.connections}</span>}
        </Space>
      ),
    },
    {
      title: '默认（非 AI）',
      width: 280,
      render: (_, r) => <ExitCell exit={r.default} vip={vipSet} />,
    },
    ...(view?.pools || []).map((p) => ({
      title: classLabel(p),
      key: p,
      width: 280,
      render: (_: unknown, r: ActiveTerminalRow) => {
        const e = (r.pools || []).find((x) => x.pool === p);
        return e ? <ExitCell exit={e} vip={vipSet} /> : <span className="dim">—</span>;
      },
    })),
    {
      title: '操作',
      width: 100,
      fixed: 'right',
      render: (_, r) => (
        <Button size="small" icon={<IconEdit />} onClick={() => setEditing(r.ip)}>
          编辑
        </Button>
      ),
    },
  ];

  return (
    <div className="page">
      <Card bordered={false} className="mb summary-card">
        <div className="summary">
          <div className="summary-item">
            <span className="dim">网段 / 终端</span>
            <b>{view?.subnet || '未配置'}</b>
            <span className="dim small">
              {view?.total ?? '—'} 台终端
              {view && view.seen_window_seconds > 0
                ? `（含最近 ${Math.round(view.seen_window_seconds / 60)} 分钟内出现过的）`
                : ''}
              {view && view.total === 0 ? '（节点当前没有观察到终端）' : ''}
            </span>
          </div>
          <div className="summary-item">
            <span className="dim">分类池</span>
            <b>{(view?.pools || []).map(classLabel).join(' / ') || '—'}</b>
            <span className="dim small">每行给出该终端在各分类下的 primary / secondary</span>
          </div>
          <div className="summary-item">
            <span className="dim">手动钉住的出口</span>
            <b>{view?.pins.length ?? '—'}</b>
            <span className="dim small">
              {view && view.pins.some((p) => !p.applied)
                ? '有 pin 的节点当前不在节点列表里（未生效）'
                : '钉住的终端总会列出，即使当前空闲'}
            </span>
          </div>
          <div className="summary-item">
            <Input
              allowClear
              prefix={<IconSearch />}
              placeholder="按 IP 筛选"
              value={q}
              onChange={setQ}
              style={{ width: 170 }}
            />
            <Button icon={<IconRefresh />} loading={loading} onClick={load}>
              刷新
            </Button>
          </div>
          <div className="summary-item">
            <span className="dim">查/改任意终端</span>
            <Space size={6}>
              <Input
                allowClear
                prefix={<IconEdit />}
                placeholder="10.1.2.42"
                value={editIp}
                onChange={setEditIp}
                onPressEnter={() => startEdit()}
                style={{ width: 160 }}
              />
              <Button onClick={startEdit} disabled={!editIp.trim()}>
                编辑
              </Button>
            </Space>
            <span className="dim small">列表里没有的地址也可以直接钉</span>
          </div>
        </div>
      </Card>

      {err && <Alert type="error" content={err} className="mb" />}

      {view && !view.live_read && (
        <Alert type="warning" className="mb" content={view.note || '读不到 mihomo 的当前连接，列表可能不完整。'} />
      )}

      {view && view.pins.some((p) => !p.applied) && (
        <Alert
          type="warning"
          className="mb"
          content={
            '这些 pin 指向的节点当前不在节点列表里，渲染器已跳过（否则 mihomo 会因 proxy not found 拒绝整份配置）：' +
            view.pins
              .filter((p) => !p.applied)
              .map((p) => `${p.ip} → ${p.node}（${classLabel(p.class)}）`)
              .join('；')
          }
        />
      )}

      {!view && !err && <Spin className="page-spin" />}

      {view && (
        <Card bordered={false} title="终端出口">
          <Table
            rowKey="ip"
            columns={columns}
            data={rows}
            pagination={rows.length > 50 ? { pageSize: 50, sizeCanChange: true } : false}
            scroll={{ x: 900 }}
            border={{ wrapper: false, cell: false }}
            noDataElement={
              <Empty
                description={
                  q.trim()
                    ? '没有匹配的终端'
                    : '当前没有观察到终端：这台上网设备近期没有流量经过节点，也没有被固定出口'
                }
              />
            }
          />
        </Card>
      )}

      {editing && view && (
        <EditModal
          ip={editing}
          pools={view.pools}
          pins={view.pins}
          candidates={candidates}
          onClose={() => setEditing(null)}
          onSaved={async () => {
            setEditing(null);
            await load();
          }}
        />
      )}
    </div>
  );
}

function ExitCell({ exit, vip }: { exit: TerminalExit; vip: Set<string> }) {
  if (!exit.primary) return <span className="dim">无渲染成员</span>;
  return (
    <div className="exit-cell">
      <div className="exit-line">
        <span className="role small">P</span>
        {vip.has(exit.primary) && (
          <Tooltip content="VIP 节点">
            <span className="vip-mark">★</span>
          </Tooltip>
        )}
        <span className="mono ellipsis">{exit.primary}</span>
        {exit.pinned ? (
          <Tag size="small" color="gold">
            已钉住
          </Tag>
        ) : null}
      </div>
      <div className="exit-line dim">
        <span className="role small">S</span>
        {exit.secondary && vip.has(exit.secondary) && (
          <Tooltip content="VIP 节点">
            <span className="vip-mark">★</span>
          </Tooltip>
        )}
        <span className="mono ellipsis">{exit.secondary || '—'}</span>
      </div>
    </div>
  );
}

// EditModal 只提交操作者真正改过的类：没动的类不出现在 body 里，服务端按
// 合并语义保留原 pin。空的 '' 表示清除该类 pin、回到自动 HRW。
function EditModal({
  ip,
  pools,
  pins,
  candidates,
  onClose,
  onSaved,
}: {
  ip: string;
  pools: string[];
  pins: TerminalPin[];
  candidates: Record<string, PoolNodeEntry[]>;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState('');

  const classes = ['', ...pools];

  const initial = (cls: string) => pinOf(pins, ip, cls)?.node ?? '';
  const valueOf = (cls: string) => (cls in draft ? draft[cls] : initial(cls));

  const save = async () => {
    const body: { default?: string; pools?: Record<string, string> } = {};
    let changed = false;
    for (const cls of classes) {
      if (!(cls in draft)) continue;
      const v = draft[cls];
      if (v === initial(cls)) continue;
      changed = true;
      if (cls === '') body.default = v;
      else (body.pools ||= {})[cls] = v;
    }
    if (!changed) {
      onClose();
      return;
    }
    setSaving(true);
    setErr('');
    try {
      await api.putTerminalPin(ip, body);
      Message.success(`已更新 ${ip} 的出口`);
      await onSaved();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal
      visible
      title={`修改出口 · ${ip}`}
      okText="保存并热重载"
      cancelText="取消"
      onOk={save}
      onCancel={onClose}
      confirmLoading={saving}
      unmountOnExit
    >
      <p className="dim">
        只钉 primary；secondary 仍按 HRW + 跨订阅选出，节点故障时会自动切换。保存会写入 gateway.yaml 并热重载
        mihomo（约 3–5 秒）。选择「自动」即清除该类的钉住。
      </p>
      {err && <Alert type="error" content={err} className="mb" />}
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        {classes.map((cls) => {
          const opts = (candidates[cls] || []).map((n) => ({ label: n.name, value: n.name }));
          return (
            <div key={cls || 'default'}>
              <div className="dim small mb">{classLabel(cls)}</div>
              <Select
                style={{ width: '100%' }}
                value={valueOf(cls)}
                onChange={(v) => setDraft((d) => ({ ...d, [cls]: v }))}
                options={[{ label: '自动（不钉，按 HRW 分配）', value: '' }, ...opts]}
                showSearch
                allowCreate={false}
                placeholder="自动（不钉）"
              />
            </div>
          );
        })}
      </Space>
    </Modal>
  );
}
