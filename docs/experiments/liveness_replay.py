"""Replay the pool-loss input only. Never writes to the data plane."""
from collections import Counter
from dataclasses import dataclass, field
import json
import sys


@dataclass
class PoolGuard:
    withdrawn: bool = False
    last: int = -1
    evidence: list = field(default_factory=list)

    def update(self, now, stamp, any_success, complete_negative=False):
        if stamp <= self.last or not 0 <= now - stamp <= 15:
            return self.withdrawn
        self.last = stamp
        if not any_success and not complete_negative:
            self.evidence.clear()
            return self.withdrawn
        if self.evidence and (stamp - self.evidence[-1][0] > 15 or self.evidence[-1][1] != any_success):
            self.evidence.clear()
        if not self.evidence or stamp - self.evidence[-1][0] >= 10:
            self.evidence.append((stamp, any_success))
        count = 2 if any_success else 3
        self.evidence = self.evidence[-count:]
        if len(self.evidence) == count:
            self.withdrawn = not any_success
        return self.withdrawn


def check():
    g = PoolGuard()
    for now in (0, 10, 20):
        assert not g.update(now, 0, False, True)
    assert not g.update(30, 30, False, True)
    assert not g.update(40, 40, False)
    assert not g.update(50, 50, False, True)
    assert not g.update(60, 60, False, True)
    assert not g.update(70, 70, True, True)
    assert not g.update(80, 80, False, True)
    assert not g.update(90, 90, False, True)
    assert g.update(100, 100, False, True)
    assert g.update(110, 110, True)
    assert not g.update(120, 120, True)
    print('stale, duplicate, partial, conflicting, complete loss and recovery checks passed')


def replay(records):
    # A historical success contradicts total outage. A single failed request
    # cannot establish complete loss, nor reconstruct 10-second samples.
    outcomes = Counter()
    for line in records:
        row = json.loads(line)
        if (row.get('watchdog') or {}).get('state') != 'unhealthy':
            continue
        terminal, probe = row.get('terminal') or {}, row.get('proxy') or {}
        if (terminal.get('group') and terminal['group'] == probe.get('group')
                and terminal.get('active_node') == 'secondary' and probe.get('ok')):
            outcomes['sampled secondary group worked'] += 1
        else:
            outcomes['insufficient evidence'] += 1
    print(dict(outcomes))


if __name__ == '__main__':
    if not __debug__:
        raise SystemExit('requires assertions enabled')
    check()
    for path in sys.argv[1:]:
        with open(path) as records:
            replay(records)
