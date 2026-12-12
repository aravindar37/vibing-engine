#!/usr/bin/env python3
"""Turn a scenario into one where some apps read from secondaries.

  secondary_scenario.py BASE.yaml OUT.yaml [--url 0.10] [--ops 0.10] [--seed 1] [--name NAME] [--duration 5m] [--warmup 0s]

Of the apps that are ON in BASE.yaml, --url (a share) get `secondary_reads: url` (readPreference in the connection string)
and a different --ops share get `secondary_reads: ops` (read preference per operation). The apps are chosen at random
(seeded) among the apps that ../secondary-reads.json classifies as able to, spread over as many blueprints as possible.
"""
import argparse, json, os, random, re, sys
import yaml

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
ap = argparse.ArgumentParser()
ap.add_argument('base'); ap.add_argument('out')
ap.add_argument('--url', type=float, default=0.10)
ap.add_argument('--ops', type=float, default=0.10)
ap.add_argument('--seed', type=int, default=1)
ap.add_argument('--name'); ap.add_argument('--duration'); ap.add_argument('--warmup')
ap.add_argument('--defs', default=os.path.join(ROOT, 'app-definitions.json'))
ap.add_argument('--class', dest='cls', default=os.path.join(ROOT, 'secondary-reads.json'))
a = ap.parse_args()

sc = yaml.safe_load(open(a.base))
defs = json.load(open(a.defs))
cls = json.load(open(a.cls))
bp = {x['id']: x['bp'] for x in defs['apps']}
apis = {x['id']: x['apis'] for x in defs['apps']}
on = sorted(k for k, v in sc['apps'].items() if v.get('enabled'))
n = len(on)
k_url, k_ops = round(a.url * n), round(a.ops * n)
rnd = random.Random(a.seed)

def spread(cands, k):
    """k apps at random, taking blueprints in turn so that few share one."""
    by = {}
    for x in cands:
        by.setdefault(bp[x], []).append(x)
    for v in by.values():
        rnd.shuffle(v)
    order = sorted(by)
    rnd.shuffle(order)
    out = []
    while len(out) < k and any(by.values()):
        for b in order:
            if by[b] and len(out) < k:
                out.append(by[b].pop())
    return sorted(out)

url_c = [x for x in on if bp[x] in cls['app']]
url = spread(url_c, k_url)
ops_c = [x for x in on if x not in url and bp[x] not in cls['app'] and any(i in cls['ops'].get(bp[x], []) for i in apis[x])]
ops = spread(ops_c, k_ops)
if len(url) < k_url or len(ops) < k_ops:
    sys.exit('not enough apps: url %d of %d, ops %d of %d' % (len(url), k_url, len(ops), k_ops))

for x in url:
    sc['apps'][x]['secondary_reads'] = 'url'
for x in ops:
    sc['apps'][x]['secondary_reads'] = 'ops'
sc['read_preference'] = cls.get('mode', 'secondaryPreferred')
if a.name: sc['name'] = a.name
if a.duration: sc['duration'] = a.duration
if a.warmup: sc['warmup'] = a.warmup

with open(a.out, 'w') as f:
    f.write('# %d apps ON; %d read from a secondary through the connection string (url), %d per operation (ops); seed %d\n' % (n, len(url), len(ops), a.seed))
    f.write('# chosen by engine/scripts/secondary_scenario.py among the apps that secondary-reads.json allows\n')
    head = {k: v for k, v in sc.items() if k != 'apps'}
    f.write(yaml.safe_dump(head, sort_keys=False))
    f.write('apps:\n')
    for k in sorted(sc['apps']):
        v = sc['apps'][k]
        parts = ['enabled: %s' % str(v.get('enabled')).lower()]
        if v.get('secondary_reads'):
            parts.append('secondary_reads: %s' % v['secondary_reads'])
        f.write('  %s: {%s}\n' % (k, ', '.join(parts)))
print('%d apps ON: url %d, ops %d (candidates url %d, ops %d)' % (n, len(url), len(ops), len(url_c), len(ops_c)))
print('url:', ' '.join(url)); print('ops:', ' '.join(ops))
print('url blueprints:', ' '.join(sorted(set(bp[x] for x in url))))
print('ops blueprints:', ' '.join(sorted(set(bp[x] for x in ops))))
