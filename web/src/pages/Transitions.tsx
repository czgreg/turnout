import { useMemo, useState } from 'react';
import {
  Alert,
  Button,
  Card,
  Empty,
  Grid,
  Message,
  Modal,
  Space,
  Statistic,
  Table,
  Tag,
} from '@arco-design/web-react';
import { IconHistory } from '@arco-design/web-react/icon';
import * as api from '../api';
import type { Snapshot } from '../snapshot';
import type { Transition } from '../types';
import { ago, fmtTime, splitNode } from '../format';

const { Row, Col } = Grid;

const TYPE_META: Record<string, { label: string; color: string }> = {
  auto_swap: { label: '自动换池', color: 'arcoblue' },
  emergency_evict: { label: '紧急剔除', color: 'red' },
  emergency_swap: { label: '紧急顶替', color: 'orangered' },
  rollback: { label: '回滚', color: 'orange' },
};
const SOURCE_LABEL: Record<string, string> = {
  scorer: '系统打分',
  operator_api: '操作员 API',
  operator_yaml: '操作员 yaml',
};

function NodeTags({ list, color }: { list?: string[]; color: string }) {
  if (!list?.length) return <span className="dim">—</span>;
  return (
    <Space size={4} wrap>
      {list.map((n) => (
        <Tag key={n} size="small" color={color} title={n}>
          {splitNode(n).node}
        </Tag>
      ))}
    </Space>
  );
}

export default function TransitionsPage({ snap, reload }: { snap: Snapshot; reload?: () => Promise<void> }) {
  const [rolling, setRolling] = useState(false);
  const data = snap.trans.data;
  const stab = snap.status.data?.pool_stability_24h;
  const list = useMemo(() => (data?.transitions || []).slice().reverse(), [data]);
  const quarantine = Object.entries(data?.quarantine || {});
  const types = Array.from(new Set(list.map((t) => t.type)));

  // 回滚是破坏性操作（会把刚选进来的节点撤下并隔离 1 小时），所以先确认，
  // 并把「会发生什么」写清楚 —— 运营方在事故中点的按钮不该有歧义。
  const onRollback = () => {
    Modal.confirm({
      title: '回滚最近一次池变更？',
      content: (
        <div>
          <p>
            撤销审计日志里最近一条换池 / 紧急剔除，并把被撤下的节点隔离 1 小时 —— 期间打分不会再把它们
            选回池里。只有 pool_mode=auto 时可用。
          </p>
          <p className="dim">完成后会立即重渲染并热重载 mihomo，终端出口可能变化。</p>
        </div>
      ),
      okText: '回滚',
      cancelText: '取消',
      onOk: async () => {
        setRolling(true);
        try {
          const r = await api.poolRollback(1);
          Message.success(
            `已回滚 ${r.steps_applied} 步` +
              (r.quarantined?.length ? `，隔离 ${r.quarantined.length} 个节点` : ''),
          );
          await reload?.();
        } catch (e) {
          Message.error((e as Error).message);
        } finally {
          setRolling(false);
        }
      },
    });
  };

  if (snap.trans.err) {
    return (
      <div className="page">
        <Alert type="warning" title="无法读取池变更" content={`${snap.trans.err}（scorer 未启用时返回 503）`} />
      </div>
    );
  }

  return (
    <div className="page">
      <Row gutter={16} className="mb">
        {[
          { title: '24h 池变更', value: stab?.swap_count, suffix: '次' },
          { title: '24h 回滚', value: stab?.rollback_count, suffix: '次' },
          { title: '24h 移入节点', value: stab?.unique_nodes_in, suffix: '个' },
          { title: '24h 移出节点', value: stab?.unique_nodes_out, suffix: '个' },
        ].map((s) => (
          <Col key={s.title} xs={12} lg={6}>
            <Card bordered={false} className="mini-stat">
              <Statistic title={s.title} value={s.value ?? '—'} suffix={s.suffix} groupSeparator />
            </Card>
          </Col>
        ))}
      </Row>

      {quarantine.length > 0 && (
        <Alert
          type="warning"
          className="mb"
          title={`隔离中 ${quarantine.length} 个节点`}
          content={
            <Space size={8} wrap>
              {quarantine.map(([name, until]) => (
                <span key={name}>
                  <span className="mono">{name}</span> <span className="dim">至 {fmtTime(until)}</span>
                </span>
              ))}
            </Space>
          }
        />
      )}

      <Card
        bordered={false}
        title="池组成变更"
        extra={
          <Space size={10}>
            <span className="dim">频繁变更说明打分在抖动 · 最近 {list.length} 条</span>
            <Button
              size="small"
              icon={<IconHistory />}
              loading={rolling}
              disabled={!list.length}
              onClick={onRollback}
            >
              回滚最近一次
            </Button>
          </Space>
        }
      >
        <Table
          rowKey={(t: Transition) => t.at + t.type}
          data={list}
          border={{ wrapper: false, cell: false }}
          pagination={{ pageSize: 15, sizeCanChange: false, hideOnSinglePage: true }}
          noDataElement={<Empty description="暂无池变更记录 —— 稳定是好事。" />}
          expandedRowRender={(t) =>
            t.pool_after?.length ? (
              <div className="pool-diff">
                <div className="dim">变更后池（{t.pool_after.length}）</div>
                <NodeTags list={t.pool_after} color="gray" />
              </div>
            ) : null
          }
          columns={[
            {
              title: '时间',
              dataIndex: 'at',
              width: 190,
              render: (v: string) => (
                <div>
                  <div>{fmtTime(v)}</div>
                  <div className="dim small">{ago(v)}</div>
                </div>
              ),
            },
            {
              title: '类型',
              dataIndex: 'type',
              width: 120,
              filters: types.map((t) => ({ text: TYPE_META[t]?.label || t, value: t })),
              onFilter: (value, row) => row.type === value,
              render: (v: string) => <Tag color={TYPE_META[v]?.color}>{TYPE_META[v]?.label || v}</Tag>,
            },
            {
              title: '来源',
              dataIndex: 'source',
              width: 110,
              render: (v: string) => <span className="dim">{SOURCE_LABEL[v] || v || '—'}</span>,
            },
            { title: '加入', dataIndex: 'added', render: (v: string[]) => <NodeTags list={v} color="green" /> },
            { title: '移出', dataIndex: 'removed', render: (v: string[]) => <NodeTags list={v} color="red" /> },
            { title: '原因', dataIndex: 'reason', width: 260, render: (v: string) => <span className="dim">{v}</span> },
          ]}
        />
      </Card>
    </div>
  );
}
