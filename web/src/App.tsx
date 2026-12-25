import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Badge,
  Button,
  Divider,
  Dropdown,
  Layout,
  Menu,
  Popover,
  Space,
  Spin,
  Switch,
  Tag,
  Tooltip,
} from '@arco-design/web-react';
import {
  IconDashboard,
  IconHistory,
  IconLink,
  IconMoonFill,
  IconPoweroff,
  IconRefresh,
  IconSearch,
  IconStorage,
  IconSunFill,
  IconDown,
  IconSafe,
  IconSettings,
  IconUser,
  IconUserGroup,
  IconNotification,
  IconFile,
  IconApps,
  IconBranch,
} from '@arco-design/web-react/icon';
import * as api from './api';
import { ApiError } from './api';
import type { AuthMe } from './types';
import type { Snapshot } from './snapshot';
import { emptySnapshot } from './snapshot';
import { fmtClock, fmtTime } from './format';
import Logo from './components/Logo';
import Login from './Login';
import Overview from './pages/Overview';
import Nodes from './pages/Nodes';
import Subscriptions from './pages/Subscriptions';
import WhitelistPage from './pages/Whitelist';
import Terminal from './pages/Terminal';
import PoolInventory from './pages/PoolInventory';
import TerminalExits from './pages/TerminalExits';
import TransitionsPage from './pages/Transitions';
import NetworkPage from './pages/Network';
import NotificationsPage from './pages/Notifications';
import XBorderLogPage from './pages/XBorderLog';
import ObservabilityPage from './pages/Observability';
import AccountPage from './pages/Account';

const REFRESH_MS = 10000;

const VIEWS = [
  { key: 'overview', title: '总览', desc: '数据通路、默认/分类出口分组与池规模', icon: <IconDashboard /> },
  { key: 'nodes', title: '节点状态', desc: '候选节点打分、默认池与分类池成员', icon: <IconStorage /> },
  { key: 'subs', title: '订阅管理', desc: '机场订阅与周期刷新', icon: <IconLink /> },
  { key: 'whitelist', title: '分流白名单', desc: '哪些域名/应用走默认池或分类池，其余一律交回防火墙', icon: <IconSafe /> },
  { key: 'terminal', title: '终端查询', desc: '按员工 IP 查默认与分类出口 —— 报「慢 / 打不开」时的第一入口', icon: <IconSearch /> },
  { key: 'exits', title: '终端出口', desc: '每个终端当前走的 AI / 普通出口，可按地址修改并落 gateway.yaml', icon: <IconUserGroup /> },
  { key: 'poolnodes', title: '池节点', desc: 'AI 池与非 AI 池下的节点，区分 VIP 与普通', icon: <IconApps /> },
  { key: 'network', title: '网段设置', desc: '被引流的办公网段 —— 改完会重建防火墙规则', icon: <IconSettings /> },
  { key: 'notifications', title: '通知设置', desc: '飞书机器人与此前的推送记录', icon: <IconNotification /> },
  { key: 'observability', title: '线路观测', desc: '按终端看 用户 → 线路 → 目标 的跨境连接，定位是线路还是目标的问题', icon: <IconBranch /> },
  { key: 'xborder', title: '跨境访问日志', desc: '本地留存 7 天的跨境记录，可选转发到 syslog 服务器', icon: <IconFile /> },
  { key: 'transitions', title: '池变更审计', desc: '池成员变更历史与隔离名单', icon: <IconHistory /> },
  { key: 'account', title: '账号安全', desc: '修改控制台登录用户名和密码', icon: <IconUser /> },
] as const;
type View = (typeof VIEWS)[number]['key'];

function viewFromHash(): View {
  const k = location.hash.replace(/^#\/?/, '');
  return (VIEWS.find((v) => v.key === k)?.key ?? 'overview') as View;
}

const prefersDark = () => window.matchMedia?.('(prefers-color-scheme: dark)').matches ?? false;

export default function App() {
  const [connected, setConnected] = useState(false);
  // booting: the first paint must not flash the login card while the
  // session cookie probe is in flight — that flash is exactly what makes a
  // reload feel like being logged out.
  const [booting, setBooting] = useState(true);
  const [me, setMe] = useState<AuthMe | null>(null);
  const [authError, setAuthError] = useState('');
  const [view, setView] = useState<View>(viewFromHash);
  const [snap, setSnap] = useState<Snapshot>(emptySnapshot);
  const [auto, setAuto] = useState(true);
  const [loading, setLoading] = useState(false);
  const [collapsed, setCollapsed] = useState(false);
  // Theme follows the OS until toggled; deliberately not persisted (the
  // page keeps nothing in web storage, see api.ts).
  const [dark, setDark] = useState(prefersDark);
  const busy = useRef(false);

  useEffect(() => {
    if (dark) document.body.setAttribute('arco-theme', 'dark');
    else document.body.removeAttribute('arco-theme');
  }, [dark]);

  useEffect(() => {
    const onHash = () => setView(viewFromHash());
    window.addEventListener('hashchange', onHash);
    return () => window.removeEventListener('hashchange', onHash);
  }, []);

  // Boot: ask the server whether the session cookie is still good. Until it
  // answers we render a spinner, not the login card — otherwise every reload
  // would flash the login form before the (usually still valid) session is
  // confirmed, which is exactly the "refresh logs me out" symptom.
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        await api.checkAuth();
        const who = await api.getMe();
        if (cancelled) return;
        setMe(who);
        setConnected(true);
      } catch (e) {
        if (!cancelled) setAuthError((e as ApiError).status === 401 ? '' : (e as Error).message);
      } finally {
        if (!cancelled) setBooting(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  const loadAll = useCallback(async (manual: boolean) => {
    if (busy.current) return;
    busy.current = true;
    if (manual) setLoading(true);

    // Each panel fails independently: a 503 from one endpoint (e.g. the
    // scorer disabled) must not blank the whole page.
    const slot = <T,>(p: Promise<T>) =>
      p.then((data) => ({ data }), (e: Error) => ({ err: e.message, status: (e as ApiError).status }));

    const [healthz, status, active, pools, health, subs, interval, wl, ruleSets, trans, network, signal, watchdog] = await Promise.all([
      api.getHealthz().catch(() => null),
      slot(api.getStatus()),
      slot(api.getActive()),
      slot(api.getPools()),
      slot(api.getNodesHealth()),
      slot(api.getSubscriptions()),
      slot(api.getRefreshInterval()),
      slot(api.getWhitelist()),
      slot(api.getRuleSets()),
      slot(api.getTransitions()),
      slot(api.getNodeNetwork()),
      slot(api.getNodeSignal()),
      // Not wrapped in slot(): the endpoint answers 503 WITH a body when the
      // verdict is unhealthy, and slot()'s reject path would discard it.
      // See getWatchdogStatus in api.ts.
      api.getWatchdogStatus().catch(() => null),
    ]);

    busy.current = false;
    setLoading(false);

    if ('status' in status && status.status === 401) {
      // Session expired (12h TTL) or killed by a credential change elsewhere.
      setConnected(false);
      setMe(null);
      setAuthError('登录已过期 —— 请重新登录');
      return;
    }
    setSnap({ healthz, status, active, pools, health, subs, interval, wl, ruleSets, trans, network, signal, watchdog, updatedAt: new Date() });
  }, []);

  useEffect(() => {
    if (!connected || !auto) return;
    const t = setInterval(() => loadAll(false), REFRESH_MS);
    return () => clearInterval(t);
  }, [connected, auto, loadAll]);

  const onConnected = async () => {
    setAuthError('');
    setConnected(true);
    try {
      setMe(await api.getMe());
    } catch {
      /* non-fatal: only drives the "still the default password" tag */
    }
    await loadAll(true);
  };

  // Logout clears the server-side session and the cookie; awaiting it means
  // a reload right afterwards cannot resurrect the session.
  const onDisconnect = async () => {
    try {
      await api.logout();
    } catch {
      /* already gone: fall through and clear local state */
    }
    api.disconnect();
    setMe(null);
    setConnected(false);
    setSnap(emptySnapshot);
  };

  const go = (key: string) => {
    location.hash = '#/' + key;
  };

  if (booting) {
    return (
      <div className="login booting">
        <Spin size={36} tip="正在恢复登录状态…" />
      </div>
    );
  }

  if (!connected) {
    return <Login onConnected={onConnected} initialError={authError} dark={dark} onToggleTheme={() => setDark(!dark)} />;
  }

  const meta = VIEWS.find((v) => v.key === view)!;
  const st = snap.status.data;
  const ac = snap.active.data;
  const host = ac?.node?.hostname;
  const version = ac?.turnout?.gateway_version;
  const deadCount = snap.health.data?.nodes.filter((n) => !n.alive).length;

  return (
    <Layout className="shell">
      <Layout.Sider
        className="sider"
        collapsible
        collapsed={collapsed}
        onCollapse={setCollapsed}
        width={224}
        breakpoint="lg"
      >
        <div className="brand">
          <Logo size={30} />
          {!collapsed && (
            <div className="brand-text">
              <div className="brand-name">Turnout</div>
              <div className="brand-cn">道岔网关 · 控制台</div>
            </div>
          )}
        </div>
        <Menu selectedKeys={[view]} onClickMenuItem={go} className="nav">
          {VIEWS.map((v) => (
            <Menu.Item key={v.key}>
              {v.icon}
              {v.title}
              {v.key === 'nodes' && !!deadCount && !collapsed && (
                <Badge count={deadCount} className="nav-badge" maxCount={99} />
              )}
            </Menu.Item>
          ))}
        </Menu>
        {!collapsed && (
          <div className="sider-foot">
            <div>控制面 {version || '—'}</div>
            <div>{ac?.turnout?.engine || 'mihomo'} {ac?.turnout?.engine_version || ''}</div>
          </div>
        )}
      </Layout.Sider>

      <Layout>
        <Layout.Header className="header">
          <div className="header-title">
            <h1>{meta.title}</h1>
            <span className="header-desc">{meta.desc}</span>
          </div>
          <Space size={14} className="header-actions">
            <HealthPill snap={snap} />
            {me?.default_credentials && (
              <Tooltip content="仍在使用默认密码 turnout —— 点此修改">
                <Tag color="orange" className="cred-warn" onClick={() => go('account')}>
                  默认密码
                </Tag>
              </Tooltip>
            )}
            <Divider type="vertical" />
            <Tooltip content={`每 ${REFRESH_MS / 1000} 秒轮询一次全部接口`}>
              <span className="auto-refresh">
                <Switch size="small" checked={auto} onChange={setAuto} />
                自动刷新
              </span>
            </Tooltip>
            <span className="updated">
              {snap.updatedAt ? '更新于 ' + fmtClock(snap.updatedAt) : ''}
            </span>
            <Button icon={<IconRefresh />} loading={loading} onClick={() => loadAll(true)}>
              刷新
            </Button>
            <Tooltip content={dark ? '切换到浅色' : '切换到深色'}>
              <Button
                shape="circle"
                icon={dark ? <IconSunFill /> : <IconMoonFill />}
                onClick={() => setDark(!dark)}
                aria-label="切换主题"
              />
            </Tooltip>
            <Dropdown
              position="br"
              droplist={
                <Menu
                  onClickMenuItem={(k) => {
                    if (k === 'logout') void onDisconnect();
                    if (k === 'account') go('account');
                  }}
                >
                  <Menu.Item key="node" disabled>
                    {api.currentBase() || location.origin}
                  </Menu.Item>
                  <Menu.Item key="who" disabled>
                    <IconUser /> {me?.username || '—'}
                  </Menu.Item>
                  <Menu.Item key="account">
                    <IconSafe /> 账号安全
                  </Menu.Item>
                  <Menu.Item key="logout">
                    <IconPoweroff /> 退出登录
                  </Menu.Item>
                </Menu>
              }
            >
              <Button type="secondary" className="node-btn">
                <span className={'dot ' + (st?.engine_ok ? 'dot-ok' : 'dot-bad')} />
                {host || '节点'}
                <IconDown />
              </Button>
            </Dropdown>
          </Space>
        </Layout.Header>

        <Layout.Content className="content">
          {view === 'overview' && <Overview snap={snap} onNavigate={go} />}
          {view === 'nodes' && <Nodes snap={snap} />}
          {view === 'subs' && <Subscriptions snap={snap} reload={() => loadAll(true)} />}
          {view === 'whitelist' && <WhitelistPage snap={snap} reload={() => loadAll(true)} onNavigate={go} />}
          {view === 'terminal' && <Terminal snap={snap} />}
          {view === 'exits' && <TerminalExits />}
          {view === 'poolnodes' && <PoolInventory />}
          {view === 'transitions' && <TransitionsPage snap={snap} reload={() => loadAll(true)} />}
          {view === 'network' && <NetworkPage snap={snap} reload={() => loadAll(true)} />}
          {view === 'notifications' && <NotificationsPage />}
          {view === 'observability' && <ObservabilityPage snap={snap} />}
          {view === 'xborder' && <XBorderLogPage />}
          {view === 'account' && (
            <AccountPage
              me={me}
              onChanged={(next) => {
                setMe(next);
                setAuthError('');
              }}
            />
          )}
        </Layout.Content>
      </Layout>
    </Layout>
  );
}

function HealthPill({ snap }: { snap: Snapshot }) {
  const hz = snap.healthz;
  if (snap.updatedAt === undefined) return <Tag>healthz</Tag>;
  if (!hz) return <Tag color="red">healthz 不可达</Tag>;

  const checks = hz.body?.checks || [];
  const bad = checks.filter((c) => !c.ok);
  const ok = hz.httpStatus === 200;
  const label = ok
    ? hz.body?.scope === 'process-liveness-only'
      ? 'healthz 仅存活'
      : 'healthz 通过'
    : `healthz ${hz.httpStatus}`;

  return (
    <Popover
      position="br"
      title="/healthz 数据通路断言"
      content={
        <div className="hz-pop">
          {checks.length ? (
            checks.map((c) => (
              <div key={c.name} className="hz-row">
                <Badge status={c.ok ? 'success' : 'error'} />
                <span className="mono">{c.name}</span>
              </div>
            ))
          ) : (
            <div className="dim">{hz.body?.detail || '未返回断言明细'}</div>
          )}
          {hz.body?.asserted && <div className="dim hz-at">断言于 {fmtTime(hz.body.asserted)}</div>}
          {bad.length > 0 && <div className="err">失败：{bad.map((c) => c.name).join(', ')}</div>}
        </div>
      }
    >
      <Tag color={ok ? 'green' : 'red'} className="hz-tag">
        <Badge status={ok ? 'success' : 'error'} /> {label}
      </Tag>
    </Popover>
  );
}
