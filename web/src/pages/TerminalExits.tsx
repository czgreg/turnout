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
import type { PoolNodeEntry, PoolsNodesView, TerminalExitRow, TerminalExitsView, TerminalPin } from '../types';

// 每个 IP 的出口：查（默认类 + 各 AI 类）与改（钉住 primary）。
//
// 列表是「路由单元」而不是「终端」：/24 一行一个地址；网段大到切 suffix
// 桶时，一行是 1024 个地址的桶，ip 列显示的是桶的后缀形式，禁止编辑 ——
// pin 是按地址的 /32 规则，桶没有唯一主人。
//
// 编辑只钉 primary：secondary 仍由 HRW + 跨订阅选出，所以钉住的终端在
// 节点故障时照样切换，不会因为一个 pin 变成单点。

const classLabel = (name: string) => (name ? name.replace(/-pool$/, '').toUpperCase() : '默认（非 AI）');

const IP_RE = /^\d{1,3}(\.\d{1,3}){3}$/;

/** 一行里某类的当前 pin（没有则 undefined）。 */
function pinOf(pins: TerminalPin[], ip: string, cls: string): TerminalPin | undefined {
  return pins.find((p) => p.ip === ip && p.class === cls);
}

export default function TerminalExits() {
  const [view, setView] = useState<TerminalExitsView | null>(null);
  const [nodes, setNodes] = useState<PoolsNodesView | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState('');
  const [q, setQ] = useState('');
  // 编辑的目标是一个具体地址，不是表格行：桶模式下表格里没有可编辑的行。
  const [editing, setEditing] = useState<string | null>(null);
  const [editIp, setEditIp] = useState('');

  const load = useCallback(async () => {
    setLoading(true);
    setErr('');
    try {
      const [exits, inv] = await Promise.all([api.getPoolTerminals(), api.getPoolNodes()]);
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

  // 打开任意地址的编辑框：桶模式下表格里全是桶，具体地址只能从这里进。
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
    const needle = q.trim().toLowerCase();
    if (!needle) return all;
    return all.filter((r) => r.ip.includes(needle) || r.match.includes(needle));
  }, [view, q]);

  const columns: TableColumnProps<TerminalExitRow>[] = [
    {
      title: '终端 / 桶',
      dataIndex: 'ip',
      fixed: 'left',
      width: 230,
      render: (_, r) =>
        r.bucket ? (
          <Space size={6}>
            <Tooltip
              content={
                `suffix 桶：${r.match} 匹配低 ${r.match.split('/')[1]} 位相同的全部 1024 个地址` +
                '（例如 x.x.x.' + r.ip.split('.')[3] + ' 与 x.x.x.' + (Number(r.ip.split('.')[3]) + 256) + ' …）。' +
                'pin 按单个地址生效，用上方「编辑 IP」'
              }
            >
              <span className="mono">{r.match}</span>
            </Tooltip>
            <Tag size="small" color="orange">桶</Tag>
          </Space>
        ) : (
          <span className="mono">{r.ip}</span>
        ),
    },
    {
      title: '默认（非 AI）',
      width: 260,
      render: (_, r) => <ExitCell exit={r.default} vip={vipSet} />,
    },
    ...(view?.pools || []).map((p) => ({
      title: classLabel(p),
      key: p,
      width: 260,
      render: (_: unknown, r: TerminalExitRow) => {
        const e = (r.pools || []).find((x) => x.pool === p);
        return e ? <ExitCell exit={e} vip={vipSet} /> : <span className="dim">—</span>;
      },
    })),
    {
      title: '操作',
      width: 110,
      fixed: 'right',
      render: (_, r) =>
        r.bucket ? (
          <Tooltip content="桶代表 1024 个地址，没有唯一主人；要钉具体地址请用上方「编辑 IP」">
            <span className="dim">—</span>
          </Tooltip>
        ) : (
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
            <span className="dim">网段 / 路由单元</span>
            <b>{view?.subnet || '未配置'}</b>
            <span className="dim small">
              {view?.total ?? '—'} 个单元{view?.bucket_mode ? '（suffix 桶模式）' : '（按主机）'}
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
                : '未生效的 pin 仍保留在 gateway.yaml'}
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
            <span className="dim">编辑某个 IP 的出口</span>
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
            <span className="dim small">可钉在同一桶内的任意地址</span>
          </div>
        </div>
      </Card>

      {err && <Alert type="error" content={err} className="mb" />}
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
        <Card bordered={false} title="每个 IP 的出口">
          <Table
            rowKey="ip"
            columns={columns}
            data={rows}
            pagination={rows.length > 50 ? { pageSize: 50, sizeCanChange: true } : false}
            scroll={{ x: 900 }}
            border={{ wrapper: false, cell: false }}
            noDataElement={<Empty description="没有匹配的地址" />}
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

function ExitCell({ exit, vip }: { exit: TerminalExitRow['default']; vip: Set<string> }) {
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
        {exit.pinned ? <Tag size="small" color="gold">已钉住</Tag> : null}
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
