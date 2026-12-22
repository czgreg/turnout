"""Offline integration test, no real routes, subscriptions, or service credentials.

On Linux, pass an absolute mihomo binary path. Run inside a fresh network
namespace with only lo up and drop privileges before running the test.
"""
import contextlib
import http.client
import json
import os
from pathlib import Path
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time

HOST = '127.0.0.1'
DATA = 17890
CONTROL = 17990
UNITS = 1024
PAIRS = ('AB', 'BC', 'CA')


class FakeRelay(socketserver.StreamRequestHandler):
    def handle(self):
        self.request.settimeout(3)
        try:
            while True:
                line = self.rfile.readline(4096)
                if not line or self.server.down.is_set():
                    return
                while self.rfile.readline(4096) not in (b'\r\n', b''):
                    pass
                if line.startswith(b'CONNECT '):
                    self.wfile.write(b'HTTP/1.1 200 Connection established\r\n\r\n')
                elif b'/object' in line:
                    if self.server.slow.is_set() or b'/overload' in line and self.server.label == 'B':
                        time.sleep(.16)
                    self.wfile.write(b'HTTP/1.1 200 OK\r\nContent-Length: 65536\r\nConnection: close\r\n\r\n' + self.server.label.encode() * 65536)
                    return
                elif b'/hold' in line:
                    self.wfile.write(b'HTTP/1.1 200 OK\r\nContent-Length: 1\r\nConnection: keep-alive\r\n\r\n' + self.server.label.encode())
                elif b'/pulse' in line:
                    self.wfile.write(b'HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n')
                    return
                else:
                    self.wfile.write(b'HTTP/1.1 200 OK\r\nContent-Length: 1\r\nConnection: close\r\n\r\n' + self.server.label.encode())
                    return
        except (TimeoutError, ConnectionError):
            return


def config(relays):
    groups = [dict(name=pair, type='fallback', proxies=list(pair), interval=1,
                   url='http://192.0.2.1/pulse', lazy=False, timeout=500) for pair in PAIRS]
    rules = {}
    for category in ('web', 'work'):
        rules[category] = ['SRC-IP-CIDR,127.0.8.1/32,CA']
        for i in range(UNITS):
            name = f'{category}-{i}'
            groups.append(dict(name=name, type='select', proxies=list(PAIRS)))
            rules[category].append(f'SRC-IP-SUFFIX,0.0.{i // 256}.{i % 256}/10,{name}')
        rules[category].append('MATCH,REJECT')
    return {'external-controller': f'{HOST}:{CONTROL}', 'mixed-port': DATA,
            'profile': {'store-selected': True}, 'mode': 'rule', 'ipv6': False,
            'proxies': [dict(name=k, type='http', server=HOST, port=v.server_address[1]) for k, v in relays.items()],
            'listeners': [dict(name=f'probe-{k}', type='http', listen=HOST, port=18100+i, proxy=k)
                          for i, k in enumerate('ABC')],
            'proxy-groups': groups, 'sub-rules': rules,
            'rules': ['SUB-RULE,(DST-PORT,18081),work', 'SUB-RULE,(DST-PORT,18080),web', 'MATCH,REJECT']}


def request(port, method, path, source=HOST, body=None):
    conn = http.client.HTTPConnection(HOST, port, timeout=2, source_address=(source, 0))
    try:
        conn.request(method, path, json.dumps(body) if body else None, {'Content-Type': 'application/json'})
        rsp = conn.getresponse()
        data = rsp.read()
        if not 200 <= rsp.status < 300:
            raise RuntimeError((rsp.status, data[:150]))
        return data
    finally:
        conn.close()


def path_for(ip_suffix=1, port=18080):
    return request(DATA, 'GET', f'http://192.0.2.1:{port}/label', f'127.0.0.{ip_suffix}').decode()


def selected(unit):
    return json.loads(request(CONTROL, 'GET', '/proxies/' + unit))['now']


def switch(unit, choice):
    request(CONTROL, 'PUT', '/proxies/' + unit, body={'name': choice})
    assert selected(unit) == choice


def wait_for(check, limit=7):
    start = time.monotonic()
    while time.monotonic() - start < limit:
        try:
            if check():
                return round(time.monotonic() - start, 3)
        except (OSError, http.client.HTTPException, RuntimeError):
            pass
        time.sleep(.1)
    raise RuntimeError('condition not reached within timeout')


@contextlib.contextmanager
def engine(binary, directory):
    with tempfile.TemporaryFile(dir=directory) as log:
        proc = subprocess.Popen([binary, '-d', directory], stdout=log, stderr=log,
                                env={**os.environ, 'HOME': directory, 'GOMEMLIMIT': '96MiB', 'GOMAXPROCS': '1'})
        try:
            def ready():
                if proc.poll() is not None:
                    raise SystemExit('isolated engine failed to start')
                return selected('work-1023') in PAIRS
            print('control ready seconds', wait_for(ready), flush=True)
            # The controller can answer before the mixed listener can forward.
            def ready_to_route():
                try:
                    return path_for() == selected(selected('web-1')) and path_for(2) == 'A'
                except (OSError, http.client.HTTPException, RuntimeError) as exc:
                    print('not yet forwarding:', exc, flush=True)
                    return False
            print('additional wait for data path', wait_for(ready_to_route), flush=True)
            yield proc
        except BaseException:
            log.seek(0)
            print(log.read()[-1200:].decode(errors='replace'), file=sys.stderr)
            raise
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


def measure(lane, target, routed=False, overload=False):
    port = DATA if routed else 18100 + 'ABC'.index(lane)
    start = time.monotonic()
    try:
        data = request(port, 'GET', f'http://{target}:18080/object' + ('/overload' if overload else ''))
    except (OSError, http.client.HTTPException, RuntimeError):
        return None
    if data != lane.encode() * 65536:
        raise AssertionError('wrong exit or truncated transfer')
    return time.monotonic() - start


def takeover_trial(overload=False):
    """Lab-only policy: compressed time, simulated targets and a single affected unit."""
    unit = 'web-1'
    before = selected(unit)
    current = selected(before)
    targets = ['192.0.2.1', '198.51.100.1']
    rounds = []
    for _ in range(3):
        rounds.append({lane: [measure(lane, t) for t in targets] for lane in 'ABC'})
    def always(lane, condition):
        return all(condition(x) for r in rounds for x in r[lane])
    down = all(always(lane, lambda x: x is None) for lane in before)
    if not down and not always(current, lambda x: x is not None and x > .12):
        return 'hold'
    choices = [pair for pair in PAIRS if pair[0] != current and always(pair[0], lambda x: x is not None and x < .08)]
    if not choices:
        return 'no-better-exit'
    new = choices[0]
    assert selected(unit) == before
    switch(unit, new)
    samples = [measure(new[0], t, routed=True, overload=overload) for t in targets]
    if any(x is None or x >= .08 for x in samples):
        if not down and path_for() == new[0] and measure(current, targets[0]) is not None:
            switch(unit, before)
            return 'rolled-back'
        raise AssertionError('no safe rollback')
    return 'rescued' if down else 'improved'


def run(binary):
    if os.geteuid() == 0 or not os.path.isabs(binary) or socket.if_nameindex() != [(1, 'lo')]:
        raise SystemExit('needs a loopback-only network namespace, non-root uid and absolute binary path')
    if not __debug__:
        raise SystemExit('requires Python assertions enabled')
    with contextlib.ExitStack() as stack:
        folder = stack.enter_context(tempfile.TemporaryDirectory(dir='/dev/shm'))
        relays = {}
        for label in 'ABC':
            srv = stack.enter_context(socketserver.ThreadingTCPServer((HOST, 0), FakeRelay))
            srv.daemon_threads = True
            srv.label, srv.down, srv.slow = label, threading.Event(), threading.Event()
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            stack.callback(srv.shutdown)
            relays[label] = srv
        (Path(folder) / 'config.yaml').write_text(json.dumps(config(relays)))
        with engine(binary, folder) as proc:
            assert [path_for(), path_for(2), path_for(port=18081)] == ['A', 'A', 'A']
            with contextlib.closing(http.client.HTTPConnection(HOST, DATA, timeout=3)) as tunnel:
                tunnel.set_tunnel('192.0.2.1', 18080)
                tunnel.request('GET', '/hold')
                assert tunnel.getresponse().read() == b'A'
                original = tunnel.sock
                switch('web-1', 'BC')
                tunnel.request('GET', '/label')
                assert original and tunnel.sock is original and tunnel.getresponse().read() == b'A'
                print('existing tunnel stays on A', flush=True)
            colliding = [request(DATA, 'GET', 'http://192.0.2.1:18080/label', ip).decode()
                         for ip in ('127.0.4.1', '127.0.8.1')]
            assert colliding == ['B', 'C']
            print('same suffix follows B; exact /32 pin stays on C', flush=True)
            actual = [path_for(), path_for(2), path_for(port=18081)]
            print('after unit switch (web-1, web-2, work-1)', actual, flush=True)
            assert actual == ['B', 'A', 'A']
            relays['B'].down.set()
            delay = wait_for(lambda: selected('BC') == 'C' and path_for() == 'C')
            print('B down: C via native fallback, seconds', delay, flush=True)
            assert path_for(2) == 'A'
            switch('web-1', 'CA')
            relays['B'].down.clear()
            wait_for(lambda: selected('BC') == 'B')
            assert path_for() == 'C'
            print('B recovered: native BC prefers B again; web-1 held on CA', flush=True)
            switch('web-1', 'AB')
            assert path_for() == 'A'
            print('rollback to AB verified', flush=True)
            switch('web-1', 'BC')
            print('RSS', next(l for l in Path(f'/proc/{proc.pid}/status').read_text().splitlines() if l.startswith('VmRSS:')))
        with engine(binary, folder):
            print('after clean restart: selector', selected('web-1'), 'actual', path_for(), flush=True)
            switch('web-1', 'BC')
            assert [path_for(), path_for(2), path_for(port=18081)] == ['B', 'A', 'A']
            print('restart reconciliation verified')
            switch('web-1', 'AB')
            for relay in relays.values():
                relay.slow.set()
            assert takeover_trial() == 'no-better-exit' and path_for() == 'A'
            print('all slow: no churn', flush=True)
            relays['B'].slow.clear()
            relays['C'].slow.clear()
            assert takeover_trial(overload=True) == 'rolled-back' and path_for() == 'A'
            print('candidate overloaded on routed request: automatic rollback', flush=True)
            assert takeover_trial() == 'improved' and path_for() == 'B' and path_for(2) == 'A'
            print('healthy small probes but slow transfer: automatic A to B', flush=True)
            relays['A'].slow.clear()
            relays['B'].down.set()
            relays['C'].down.set()
            assert takeover_trial() == 'rescued' and path_for() == 'A'
            print('both B and C unavailable: automatic rescue to A', flush=True)


if __name__ == '__main__':
    run(sys.argv[1])
