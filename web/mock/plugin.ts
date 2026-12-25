// Vite plugin that answers /healthz and /api/* from mock/data.ts, for both
// `vite --mode mock` (dev) and `vite preview --mode mock` (built bundle).
// Subscription writes mutate in-memory state and sleep like a real refresh,
// so loading states and confirm flows can be exercised without a node.
import type { IncomingMessage, ServerResponse } from 'node:http';
import type { Connect, Plugin } from 'vite';
import * as data from './data';

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function readBody(req: IncomingMessage): Promise<any> {
  return new Promise((resolve) => {
    let raw = '';
    req.on('data', (c) => (raw += c));
    req.on('end', () => {
      try {
        resolve(raw ? JSON.parse(raw) : {});
      } catch {
        resolve({});
      }
    });
  });
}

function send(res: ServerResponse, status: number, body?: unknown) {
  if (body === undefined) {
    res.statusCode = status;
    res.end();
    return;
  }
  res.statusCode = status;
  res.setHeader('Content-Type', 'application/json');
  res.end(JSON.stringify(body));
}

function handler(): Connect.NextHandleFunction {
  let subs = data.initialSubs();
  let interval = 0;
  let refreshing = false;
  let wl = data.whitelist();
  // Mutable so PUT /api/node/network can be exercised in mock mode.
  let network = data.network();
  let signal = data.signal();
  let notif = data.notifications();
  let notifLog = data.notificationLog();
  let adBlock = data.adBlock();
  let adultBlock = data.adultBlock();
  let xb = data.xborderLog();
  // Pins written through PUT /api/pool/terminal, so the edit flow and the
  // list page agree in mock mode.
  const pins: Record<string, data.MockPin> = {};
  // Mock sink: any address with port 514 "connects"; others fail, so both
  // status cards can be seen.
  let xbSince = '';
  // Auth mirrors internal/api/auth.go: one username/password account whose
  // record lives in memory, a session cookie, and the same 401/429 shapes.
  // Two accounts so the "still the default password" warning can be seen:
  // reload the mock to get turnout/turnout back after changing it.
  let user = 'turnout';
  let pass = 'turnout';
  const sessions = new Set<string>();
  const cookieName = 'tgw_session';
  const isDefault = () => user === 'turnout' && pass === 'turnout';
  const failures = new Map<string, { count: number; since: number }>();

  const cookieOf = (r: IncomingMessage): string => {
    const raw = String(r.headers.cookie || '');
    for (const part of raw.split(';')) {
      const [k, v] = part.trim().split('=');
      if (k === cookieName) return decodeURIComponent(v || '');
    }
    return '';
  };

  return async (req, res, next) => {
    const url = new URL(req.url || '/', 'http://mock');
    const path = url.pathname;
    const method = req.method || 'GET';
    if (path !== '/healthz' && !path.startsWith('/api/')) return next();

    if (path === '/healthz') return send(res, 200, data.healthz());

    if (path === '/api/auth/state') return send(res, 200, { state: 'active', auth_mode: 'password' });

    if (path === '/api/auth/login' && method === 'POST') {
      const b = await readBody(req);
      const ip = req.socket.remoteAddress || 'mock';
      const f = failures.get(ip);
      const now = Date.now();
      if (f && now - f.since < 10 * 60_000 && f.count >= 8) {
        res.setHeader('Retry-After', '600');
        return send(res, 429, { error: 'too_many_attempts' });
      }
      if (String(b.username || '') !== user || String(b.password || '') !== pass) {
        const cur = f && now - f.since < 10 * 60_000 ? f : { count: 0, since: now };
        cur.count++;
        failures.set(ip, cur);
        return send(res, 401, { error: 'invalid_credentials' });
      }
      failures.delete(ip);
      const id = 'mock-' + Math.random().toString(36).slice(2) + Math.random().toString(36).slice(2);
      sessions.add(id);
      res.setHeader('Set-Cookie', `${cookieName}=${id}; Path=/; HttpOnly; SameSite=Strict`);
      return send(res, 200, { username: user, default_credentials: isDefault() });
    }

    if (path === '/api/auth/logout' && method === 'POST') {
      sessions.delete(cookieOf(req));
      res.setHeader('Set-Cookie', `${cookieName}=; Path=/; HttpOnly; SameSite=Strict; Max-Age=0`);
      return send(res, 204);
    }

    // Every other /api/* is guarded, like the real server.
    if (!sessions.has(cookieOf(req))) return send(res, 401, { error: 'unauthorized' });

    if (path === '/api/auth/check') return send(res, 204);
    if (path === '/api/auth/me') return send(res, 200, { username: user, default_credentials: isDefault() });
    if (path === '/api/auth/credentials' && method === 'PUT') {
      const b = await readBody(req);
      if (String(b.current_password || '') !== pass) return send(res, 401, { error: 'invalid_credentials' });
      const nextUser = String(b.username || '').trim();
      const nextPass = String(b.new_password || '');
      if (!/^[A-Za-z0-9_.-]{3,32}$/.test(nextUser)) return send(res, 400, { error: 'username: 3–32 位，仅字母数字和 _ . -' });
      if (nextPass.length < 8) return send(res, 400, { error: 'password: 至少 8 位' });
      user = nextUser;
      pass = nextPass;
      sessions.clear();
      const id = 'mock-' + Math.random().toString(36).slice(2) + Math.random().toString(36).slice(2);
      sessions.add(id);
      res.setHeader('Set-Cookie', `${cookieName}=${id}; Path=/; HttpOnly; SameSite=Strict`);
      return send(res, 200, { username: user, default_credentials: isDefault() });
    }
    if (path === '/api/status') return send(res, 200, data.status(subs));
    if (path === '/api/proxies/active') return send(res, 200, data.active(subs));
    if (path === '/api/pools') return send(res, 200, data.pools());
    if (path === '/api/pools/nodes') return send(res, 200, data.poolNodes());
    if (path === '/api/pools/vip') {
      if (method === 'PUT') {
        const b = await readBody(req);
        const next = {
          node_pattern: String(b.node_pattern || ''),
          nodes: Array.isArray(b.nodes) ? b.nodes.map((x: unknown) => String(x)) : [],
        };
        if (next.node_pattern) {
          try {
            new RegExp(next.node_pattern);
          } catch (e) {
            return send(res, 400, { error: 'vip.node_pattern: invalid regexp: ' + (e as Error).message });
          }
        }
        await sleep(250); // 真实节点上只写 yaml，不重载 mihomo
        return send(res, 200, data.poolVIP(!!b.dry_run, next));
      }
      return send(res, 200, data.poolVIP());
    }
    if (path === '/api/pool/terminals') return send(res, 200, data.poolTerminals(pins));
    if (path === '/api/pool/terminals/active') return send(res, 200, data.activeTerminals(pins));
    if (path === '/api/nodes/health') return send(res, 200, data.nodesHealth());
    if (path === '/api/pool/transitions') return send(res, 200, data.transitions());
    if (path === '/api/pool/rollback' && method === 'POST') {
      const body = await readBody(req);
      await sleep(900); // 真实节点上会重渲染 + 热重载
      const last = data.transitions().transitions.at(-1);
      return send(res, 200, {
        steps_requested: Math.max(1, Number(body.steps) || 1),
        steps_applied: 1,
        reverted_transition_types: last ? [last.type] : undefined,
        new_pool: last?.pool_after || [],
        quarantined: last?.added || [],
        quarantine_until: new Date(Date.now() + 3600_000).toISOString(),
      });
    }
    if (path === '/api/pool/terminal') {
      const ip = url.searchParams.get('ip');
      if (!ip) return send(res, 400, { error: 'missing ?ip= query parameter' });
      if (method === 'PUT') {
        const body = await readBody(req).catch(() => ({}));
        const next: data.MockPin = { ...(pins[ip] || {}) };
        if (typeof body.default === 'string') next.default = body.default || undefined;
        if (body.pools && typeof body.pools === 'object') {
          const changed: Record<string, string> = {};
          for (const [k, v] of Object.entries(body.pools)) {
            if (typeof v === 'string' && v) changed[k] = v;
          }
          next.pools = { ...(next.pools || {}), ...changed };
        }
        pins[ip] = next;
        await sleep(400); // 热重载在真实节点上要 3–5 秒
        return send(res, 200, data.applyMockPins(data.terminal(ip), pins[ip]));
      }
      await sleep(250);
      return send(res, 200, data.applyMockPins(data.terminal(ip), pins[ip]));
    }

    if (path === '/api/subscribe/refresh-interval') {
      if (method === 'PUT') interval = Number((await readBody(req)).seconds) || 0;
      return send(res, 200, { seconds: interval });
    }
    if (path === '/api/subscribe/refresh' && method === 'POST') {
      if (refreshing) return send(res, 409, { error: 'refresh already in progress' });
      refreshing = true;
      await sleep(2500);
      refreshing = false;
      return send(res, 200, { ok: true });
    }

    if (path === '/api/subscriptions') {
      if (method === 'POST') {
        const b = await readBody(req);
        if (subs.some((s) => s.name === b.name)) return send(res, 409, { error: 'subscription already exists' });
        await sleep(1500);
        subs = [
          ...subs,
          {
            name: b.name,
            url: String(b.url).replace(/token=(\w{4})\w+(\w{4})/, 'token=$1***$2'),
            enabled: true,
            format: b.format || 'auto',
            user_agent: b.user_agent || undefined,
            nodes_count: 12,
            last_refresh: new Date().toISOString(),
          },
        ];
        return send(res, 201, subs);
      }
      return send(res, 200, subs);
    }
    const m = path.match(/^\/api\/subscriptions\/(.+)$/);
    if (m) {
      const name = decodeURIComponent(m[1]);
      if (!subs.some((s) => s.name === name)) return send(res, 404, { error: 'subscription not found' });
      await sleep(1500);
      if (method === 'DELETE') {
        subs = subs.filter((s) => s.name !== name);
        return send(res, 204);
      }
      if (method === 'PUT') {
        const b = await readBody(req);
        subs = subs.map((s) => (s.name === name ? { ...s, user_agent: b.user_agent || undefined } : s));
        return send(res, 200, subs);
      }
    }
    if (path === '/api/whitelist') {
      if (method === 'GET') return send(res, 200, wl);
      if (method === 'PUT') {
        const b = await readBody(req);
        // Mirror the handler's empty-body guard: `{}` is rejected, and the
        // message is the one the real server sends so the UI path is tested.
        const empty =
          !b.geosites?.length && !b.geoips?.length && !b.domain_suffix?.length && !b.ip_cidr?.length;
        if (String(b.mode || wl.mode) !== 'overseas' && empty) {
          return send(res, 400, {
            error:
              'whitelist body has no match entries — set mode="overseas" to intentionally clear, or include at least one of geosites/geoips/domain_suffix/ip_cidr',
          });
        }
        await sleep(3000); // mihomo reload
        wl = {
          mode: b.mode || wl.mode,
          geosites: b.geosites || [],
          geoips: b.geoips || [],
          // Server-side normalization, visible here so the UI's "saved value
          // wins over the draft" behaviour can be exercised in mock mode.
          domain_suffix: (b.domain_suffix || []).map((s: string) => s.toLowerCase()),
          direct_suffix: b.direct_suffix === undefined ? wl.direct_suffix : b.direct_suffix.map((s: string) => s.toLowerCase()),
          ip_cidr: (b.ip_cidr || []).map((s: string) => (s.includes('/') ? s : s + '/32')),
          fake_ip_skip: (b.fake_ip_skip || []).map((s: string) => (s.startsWith('+.') ? s : '+.' + s)),
        };
        return send(res, 200, wl);
      }
    }
    if (path === '/api/rule-sets') return send(res, 200, data.ruleSets(wl));

    if (path === '/api/watchdog/status') return send(res, 200, data.watchdogStatus(signal.auto_failover));

    if (path === '/api/notifications/status') return send(res, 200, notif);

    if (path === '/api/ad-block') {
      if (method === 'PUT') {
        const b = await readBody(req);
        if (b.enabled === undefined) return send(res, 400, { error: 'enabled field is required' });
        if (b.enabled && !adBlock.rule_set_installed) {
          return send(res, 409, { error: 'cannot enable ad blocking: missing category-ads-all.mrs — redeploy (scripts/stage.sh ships them) and retry' });
        }
        await sleep(2500); // mihomo re-render + hot reload
        adBlock = { ...adBlock, enabled: !!b.enabled };
        return send(res, 200, adBlock);
      }
      return send(res, 200, adBlock);
    }

    if (path === '/api/adult-block') {
      if (method === 'PUT') {
        const b = await readBody(req);
        if (b.enabled === undefined) return send(res, 400, { error: 'enabled field is required' });
        if (b.enabled && !adultBlock.rule_set_installed) {
          return send(res, 409, { error: 'cannot enable adult-content blocking: missing category-porn.mrs — redeploy (scripts/stage.sh ships them) and retry' });
        }
        await sleep(2500); // mihomo re-render + hot reload
        const allow = Array.isArray(b.allow)
          ? b.allow.map((x: string) => String(x).trim()).filter(Boolean)
          : adultBlock.allow;
        adultBlock = { ...adultBlock, enabled: !!b.enabled, allow };
        return send(res, 200, adultBlock);
      }
      return send(res, 200, adultBlock);
    }

    if (path === '/api/notifications/lark') {
      if (method === 'POST') {
        const b = await readBody(req);
        const url = String(b.webhook_url || '');
        const sigRequired = b.signature_required !== undefined ? !!b.signature_required : true;
        // Mirror the server's two guards so the UI's error path is exercised.
        if (!url) return send(res, 400, { error: 'webhook_url required' });
        if (sigRequired && !b.secret && !notif.secret_configured) {
          return send(res, 400, { error: 'secret required when signature_required=true (default)' });
        }
        notif = {
          ...notif,
          enabled: true,
          webhook_configured: true,
          signature_required: sigRequired,
          secret_configured: sigRequired ? true : notif.secret_configured,
        };
        return send(res, 200, notif);
      }
      if (method === 'DELETE') {
        notif = { ...notif, enabled: false, webhook_configured: false, secret_configured: false };
        return send(res, 200, notif);
      }
    }

    if (path === '/api/notifications/test') {
      if (!notif.webhook_configured) {
        return send(res, 502, { ok: false, error: 'mock: webhook not configured' });
      }
      notifLog = [
        {
          at: new Date().toISOString(),
          outcome: 'delivered',
          severity: 'info',
          type: 'test',
          subject: 'turnout-gateway 测试消息',
          body: '如果看到这条消息，说明 webhook 配置正确。',
        },
        ...notifLog,
      ];
      return send(res, 200, { ok: true });
    }

    if (path === '/api/notifications/recent') {
      return send(res, 200, { entries: notifLog, limit: notifLog.length });
    }

    if (path === '/api/observability/user') {
      const ip = (url.searchParams.get('ip') || '').trim();
      const win = url.searchParams.get('window') || '1h';
      if (!/^\d{1,3}(\.\d{1,3}){3}$/.test(ip)) return send(res, 400, { error: 'ip must be an IP address' });
      if (win !== '1h' && win !== '24h') return send(res, 400, { error: `unknown window ${JSON.stringify(win)} (want 1h or 24h)` });
      return send(res, 200, data.observabilityUser(ip, win));
    }

    if (path === '/api/xborder-log') {
      if (method === 'PUT') {
        const b = await readBody(req);
        const next = { ...xb.config, ...b };
        if (typeof next.address === 'string') next.address = next.address.trim();
        if (next.enabled) {
          if (!next.address) return send(res, 400, { error: 'xborder_log.address is required when xborder_log.enabled is true' });
          if (!/^(\[[0-9a-fA-F:.]+\]|[^\s:[\]]+):\d{1,5}$/.test(next.address)) {
            return send(res, 400, { error: `xborder_log.address ${JSON.stringify(next.address)}: want host:port` });
          }
        }
        if (next.enabled && !xb.config.enabled) xbSince = new Date().toISOString();
        xb = { ...xb, config: next };
      }
      const on = xb.config.enabled;
      const ok = on && xb.config.address.endsWith(':514');
      const sent = on && ok ? Math.floor((Date.now() - Date.parse(xbSince || new Date().toISOString())) / 5000) : 0;
      xb = {
        ...xb,
        status: on
          ? {
              running: true,
              since: xbSince,
              seq: 1200 + sent,
              local: { dir: '/var/lib/turnout/xborder', retain_days: xb.config.retain_days || 7, written: 1200 + sent },
              connected: ok,
              sent,
              dropped: 0,
              queued: ok ? 0 : 37,
              queue_size: xb.config.queue_size,
              ...(ok
                ? { last_sent_at: new Date().toISOString() }
                : { last_error: `dial tcp ${xb.config.address}: connect: connection refused`, last_error_at: new Date().toISOString() }),
            }
          : {
              running: false,
              seq: xb.status.seq,
              connected: false,
              sent: 0,
              dropped: 0,
              queued: 0,
              queue_size: 0,
              local: { dir: '/var/lib/turnout/xborder', retain_days: xb.config.retain_days || 7, written: xb.status.local?.written || 1312 },
            },
      };
      return send(res, 200, xb);
    }

    if (path === '/api/node/signal') {
      if (method === 'PUT') {
        const b = await readBody(req);
        if (b.liveness_ip !== undefined) {
          const ip = String(b.liveness_ip).trim();
          if (!/^(\d{1,3}\.){3}\d{1,3}$/.test(ip)) {
            return send(res, 400, { error: `liveness_ip ${JSON.stringify(ip)} is not a valid IPv4 address` });
          }
          if (ip === signal.ingress_ip) {
            return send(res, 400, { error: 'liveness_ip must not equal ingress_ip — withdrawing it would also drop SSH and the API' });
          }
          signal = { ...signal, liveness_ip: ip };
        }
        if (b.auto_failover !== undefined) signal = { ...signal, auto_failover: !!b.auto_failover };
        if (b.notify_on_state_change !== undefined) {
          signal = { ...signal, notify_on_state_change: !!b.notify_on_state_change };
        }
        // The real handler returns before the restart it schedules.
        return send(res, 200, { restart: 'scheduled', note: 'mock: no actual restart' });
      }
      return send(res, 200, signal);
    }

    if (path === '/api/node/network') {
      if (method === 'PUT') {
        const b = await readBody(req);
        const next = String(b.client_subnet || '');
        // Same guard the server applies first: a CIDR, network address, /8../31.
        if (!/^\d{1,3}(\.\d{1,3}){3}\/([89]|[12]\d|3[01])$/.test(next)) {
          return send(res, 400, { error: `client_subnet ${JSON.stringify(next)} is not a usable CIDR` });
        }
        await sleep(2500); // env + nft.conf + turnout-nft restart + mihomo reload
        const previous = network.client_subnet;
        network = { ...network, client_subnet: next };
        return send(res, 200, { client_subnet: next, previous, applied: true });
      }
      return send(res, 200, network);
    }

    return send(res, 404, { error: 'mock: no handler for ' + method + ' ' + path });
  };
}

export function mockApi(): Plugin {
  return {
    name: 'turnout-mock-api',
    configureServer(server) {
      server.middlewares.use(handler());
    },
    configurePreviewServer(server) {
      server.middlewares.use(handler());
    },
  };
}
