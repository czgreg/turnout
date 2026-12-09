import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Alert,
  Badge,
  Button,
  Card,
  Empty,
  Input,
  Message,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Tooltip,
} from '@arco-design/web-react';
import type { TableColumnProps } from '@arco-design/web-react';
import { IconRefresh, IconSearch } from '@arco-design/web-react/icon';
import * as api from '../api';
import type { PoolClassView, PoolNodeEntry, PoolsNodesView, PoolVIPView } from '../types';
import { fmtMs, fmtRate, splitNode } from '../format';

// 池节点清单：哪些节点存在、被哪个分类池认领、哪些是 VIP。
//
// 数据来自 GET /api/pools/nodes —— 它读的是渲染器当前发布的成员，而不是
// 重新算一遍 HRW，所以这里显示的就是 mihomo 正在用的那份。
//
// 一个节点只会出现在「认领」它的第一个分类池里；没被任何池认领的进 other。
// VIP 是运营方在 gateway.yaml 里声明的分类（名单 + 正则），和数据面无关。

const classLabel = (name: string) => (name ? name.replace(/-pool$/, '').toUpperCase() : '其他（非 AI）');

export default function PoolInventory() {
  const [view, setView] = useState<PoolsNodesView | null>(null);
  const [vip, setVip] = useState<PoolVIPView | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState('');
  const [q, setQ] = useState('');

  const load = useCallback(async () => {
    setLoading(true);
    setErr('');
    try {
      const [inv, v] = await Promise.all([api.getPoolNodes(), api.getPoolVIP()]);
      setView(inv);
      setVip(v);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const needle = q.trim().toLowerCase();
  const matchNode = (n: PoolNodeEntry) =>
    !needle || (n.name + ' ' + n.subscription + ' ' + (n.server || '')).toLowerCase().includes(needle);

  // 所有已加载节点 tag：VIP 名单的候选项，也是分类卡里那些 tag 的并集。
  const allTags = useMemo(() => {
    if (!view) return [] as string[];
    const set = new Set<string>();
    [...view.pools, view.other].forEach((c) => c.nodes.forEach((n) => set.add(n.name)));
    return Array.from(set).sort();
  }, [view]);

  const classes = useMemo(() => {
    if (!view) return [] as PoolClassView[];
    const list = [...view.pools, view.other];
    if (!needle) return list;
    return list
      .map((c) => ({ ...c, nodes: c.nodes.filter(matchNode) }))
      .filter((c) => c.nodes.length > 0);
  }, [view, needle]);

  const columns: TableColumnProps<PoolNodeEntry>[] = [
    {
      title: '节点',
      dataIndex: 'name',
      width: 300,
      render: (_, n) => (
        <div className="node-cell">
          <Badge status={n.health ? (n.health.alive ? 'success' : 'error') : 'default'} />
          <div>
            <div className="node-name">{splitNode(n.name).node}</div>
            <Space size={4} className="node-meta">
              <span className="node-sub">{n.subscription || '—'}</span>
              {n.vip ? (
                <Tooltip content="运营方在 gateway.yaml 的 vip 名单/正则里声明的节点">
                  <Tag color="gold" size="small">VIP</Tag>
                </Tooltip>
              ) : (
                <Tag size="small">普通</Tag>
              )}
              {n.member ? (
                <Tag color="arcoblue" size="small">在池</Tag>
              ) : n.candidate ? (
                <Tooltip content="当前不承载该类流量；钉住终端时仍可选它作为出口">
                  <Tag size="small" className="dotted-tag">候选</Tag>
                </Tooltip>
              ) : (
                <Tooltip content="不属于该类的候选集（默认池的 node_pattern 之外），既不会被选中也不能钉">
                  <Tag size="small" color="gray">不可用</Tag>
                </Tooltip>
              )}
            </Space>
          </div>
        </div>
      ),
    },
    { title: '类型', dataIndex: 'type', width: 110, render: (v?: string) => v || '—' },
    {
      title: '服务器',
      dataIndex: 'server',
      width: 240,
      render: (v?: string) => <span className="mono dim">{v || '—'}</span>,
    },
    {
      title: 'p95',
      align: 'right',
      width: 96,
      render: (_, n) => <span className="num">{fmtMs(n.health?.rtt_p95_ms)}</span>,
    },
    {
      title: '失败率',
      align: 'right',
      width: 110,
      render: (_, n) => {
        const v = n.health?.fail_rate;
        return <span className={'num ' + ((v || 0) >= 0.5 ? 'v-bad' : (v || 0) > 0.1 ? 'v-warn' : '')}>{fmtRate(v)}</span>;
      },
    },
  ];

  return (
    <div className="page">
      <Card bordered={false} className="mb summary-card">
        <div className="summary">
          <div className="summary-item">
            <span className="dim">节点总数</span>
            <b>{view?.node_count ?? '—'}</b>
            <span className="dim small">网段 {view?.subnet || '未配置'}</span>
          </div>
          <div className="summary-item">
            <span className="dim">VIP 节点</span>
            <b>{view?.vip.count ?? '—'}</b>
            <span className="dim small">
              {view?.vip.node_pattern ? `正则 ${view.vip.node_pattern}` : '未配置正则'}
              {view?.vip.nodes?.length ? ` · 名单 ${view.vip.nodes.length} 条` : ''}
            </span>
          </div>
          <div className="summary-item">
            <span className="dim">分类池</span>
            <b>{(view?.pools || []).map((p) => classLabel(p.name)).join(' / ') || '—'}</b>
            <span className="dim small">未认领的节点归「其他（非 AI）」</span>
          </div>
          <div className="summary-item">
            <Input
              allowClear
              prefix={<IconSearch />}
              placeholder="按节点名 / 订阅 / 服务器筛选"
              value={q}
              onChange={setQ}
              style={{ width: 240 }}
            />
            <Button icon={<IconRefresh />} loading={loading} onClick={load}>
              刷新
            </Button>
          </div>
        </div>
      </Card>

      {err && <Alert type="error" content={err} className="mb" />}

      {!view && !err && <Spin className="page-spin" />}

      {vip && (
        <VIPCard
          // 外部刷新后表单回到磁盘上的值；组件内编辑不会被轮询冲掉。
          key={vip.node_pattern + '|' + vip.nodes.join(',')}
          tags={allTags}
          initial={vip}
          onSaved={(v) => {
            setVip(v);
            void load();
          }}
        />
      )}

      {view &&
        classes.map((c) => (
          <Card
            key={c.name || 'other'}
            bordered={false}
            className="mb"
            title={
              <Space size={8}>
                <span>{classLabel(c.name)}</span>
                {c.name ? <Tag color="purple" size="small">{c.name}</Tag> : null}
              </Space>
            }
            extra={
              <Space size={8} wrap>
                {c.node_pattern && <span className="mono dim">node_pattern: {c.node_pattern}</span>}
                {c.size ? <Tag size="small">size {c.size}</Tag> : null}
                <Tag size="small" color={c.per_terminal ? 'green' : 'gray'}>
                  {c.per_terminal ? '每终端稳定出口' : '共享出口'}
                </Tag>
                {c.membership_published ? (
                  <Tag size="small" color="arcoblue">成员 {c.member_count}</Tag>
                ) : (
                  <Tooltip content="评分器还没发布该池成员，member 标记此时全部为 false——这不是池为空">
                    <Tag size="small" color="orange">成员待发布</Tag>
                  </Tooltip>
                )}
                <Tag size="small" color="gold">VIP {c.vip_count}</Tag>
                <Tag size="small">普通 {c.normal_count}</Tag>
              </Space>
            }
          >
            <Table
              rowKey="name"
              columns={columns}
              data={c.nodes}
              pagination={false}
              scroll={{ x: 900 }}
              border={{ wrapper: false, cell: false }}
              noDataElement={<Empty description="没有匹配的节点" />}
            />
          </Card>
        ))}
    </div>
  );
}

// VIPCard 编辑 gateway.yaml 的 `vip:` 规则。
//
// 正则和名单是「或」：命中正则，或 tag 在名单里，就算 VIP。名单是给正则不适
// 用的节点兜底的（两家机场取了同名节点）。
//
// 预览走服务端 dry_run —— 不能在前端用 JS RegExp 算，两者对 lookaround、
// 字符类里 \d 的处理并不一致，预览会自信地给出错误的集合。
function VIPCard({
  tags,
  initial,
  onSaved,
}: {
  tags: string[];
  initial: PoolVIPView;
  onSaved: (v: PoolVIPView) => void;
}) {
  const [pattern, setPattern] = useState(initial.node_pattern);
  const [nodes, setNodes] = useState<string[]>(initial.nodes);
  const [preview, setPreview] = useState<PoolVIPView | null>(null);
  const [busy, setBusy] = useState<'' | 'preview' | 'save'>('');
  const [err, setErr] = useState('');

  const dirty = pattern !== initial.node_pattern || nodes.join('\n') !== initial.nodes.join('\n');

  const run = async (dry: boolean) => {
    setBusy(dry ? 'preview' : 'save');
    setErr('');
    try {
      const v = await api.putPoolVIP({ node_pattern: pattern, nodes, dry_run: dry });
      setPreview(v);
      if (!dry) {
        Message.success('VIP 分类已写入 gateway.yaml');
        onSaved(v);
      }
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy('');
    }
  };

  const shown = preview ?? initial;

  return (
    <Card
      bordered={false}
      className="mb"
      title={
        <Space size={8}>
          <span>VIP 分类</span>
          <Tag color="gold" size="small">正在生效 {initial.matched.length}</Tag>
        </Space>
      }
      extra={
        <Space size={8}>
          <Button
            size="small"
            loading={busy === 'preview'}
            disabled={!dirty || busy !== ''}
            onClick={() => run(true)}
          >
            预览
          </Button>
          <Button
            size="small"
            type="primary"
            loading={busy === 'save'}
            disabled={!dirty || busy !== ''}
            onClick={() => run(false)}
          >
            保存
          </Button>
        </Space>
      }
    >
      <p className="dim">
        VIP 只是运营方的分类标注：控制台据此区分「VIP / 普通」，数据面不读它，保存后不会重载 mihomo。
        正则按渲染后的 tag（<span className="mono">&lt;订阅&gt;/&lt;节点名&gt;</span>）匹配，Go RE2 不支持
        lookaround，用「或」代替。
      </p>
      {err && <Alert type="error" content={err} className="mb" />}
      <Space direction="vertical" size={10} style={{ width: '100%' }}>
        <div>
          <div className="dim small mb">正则（可空）</div>
          <Input
            allowClear
            className="mono"
            placeholder={`例如 美国_(BGP|IEPL)`}
            value={pattern}
            onChange={setPattern}
          />
        </div>
        <div>
          <div className="dim small mb">名单（可空；与正则取并集）</div>
          <Select
            mode="multiple"
            allowCreate
            allowClear
            placeholder="选择或输入节点 tag"
            value={nodes}
            onChange={(v) => setNodes(v as string[])}
            options={tags.map((t) => ({ label: t, value: t }))}
            filterOption={(input, option) => String(option.props.value).toLowerCase().includes(input.toLowerCase())}
            style={{ width: '100%' }}
          />
        </div>
        <div>
          <div className="dim small mb">
            匹配结果 {shown.matched.length} 个{preview ? '（预览，未保存）' : ''}
          </div>
          <Space size={4} wrap>
            {shown.matched.length ? (
              shown.matched.map((t) => (
                <Tag key={t} color="gold" size="small">{t}</Tag>
              ))
            ) : (
              <span className="dim">没有节点命中 —— 保存后所有节点都会显示为「普通」</span>
            )}
          </Space>
          {shown.unmatched.length > 0 && (
            <Alert
              type="warning"
              className="mt"
              content={
                '名单里这些 tag 当前没有任何已加载节点匹配（改名或删除后留下的过期项，不会生效）：' +
                shown.unmatched.join('、')
              }
            />
          )}
        </div>
      </Space>
    </Card>
  );
}
