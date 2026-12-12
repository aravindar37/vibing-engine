#!/usr/bin/env python3
"""Validates the app definitions: static checks plus a functional run of every API
(through the reference implementation in refimpl.py) on mongomock.

Prints a summary and writes catalog/review_findings.json.
Usage: python3 validate_definitions.py [--functional] [--docs N] [--trials N]
"""
import collections, json, os, re, sys, time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import dsl                                  # noqa: E402
import build_app_definitions as B           # noqa: E402
import refimpl as R                         # noqa: E402

F = []   # findings: dict(sev, check, bp, api, msg)


def add(sev, check, bp, api, msg, **kw):
    F.append(dict(sev=sev, check=check, bp=bp, api=api, msg=msg, **kw))


NUM = {'int', 'dec', 'money'}
DATE = {'date', 'future', 'around'}
RANGE_OPS = {'$gte', '$gt', '$lte', '$lt'}

raw = {b['id']: b for b in dsl.BP}
blueprints, apps = B.build()
bpd = {b['id']: b for b in blueprints}
CF = {bid: {c['name']: B.parse_fields(c['fields']) for c in b['colls']} for bid, b in raw.items()}
CIDX = {bid: {c['name']: c['idx'] for c in b['colls']} for bid, b in raw.items()}
PARAMS = {}
for bid, b in raw.items():
    for a in b['apis']:
        PARAMS[(bid, a['id'])] = B.param_gen_info(a, CF[bid])


def ftype(bid, coll, f):
    fld = next((x for x in CF[bid][coll] if x['name'] == f), None)
    return B.tok_parts(fld['gen'])[0] if fld else None


# ------------------------------------------------------------------ S1 fields, types
def refs_in(v, acc):
    if isinstance(v, dict):
        for x in v.values(): refs_in(x, acc)
    elif isinstance(v, list):
        for x in v: refs_in(x, acc)
    elif isinstance(v, str) and v.startswith('$') and not v.startswith('$$'):
        acc.append(v[1:].split('.')[0])


def walk_acc(v, fn):
    if isinstance(v, dict):
        for k, x in v.items():
            fn(k, x); walk_acc(x, fn)
    elif isinstance(v, list):
        for x in v: walk_acc(x, fn)


def check_fields():
    for bid, b in raw.items():
        for a in b['apis']:
            c = a['coll']; names = {f['name'] for f in CF[bid][c]} | {'_id'}
            def need(k, where):
                base = k.split('.')[0]
                if base not in names and not k.startswith('$'):
                    add('error', 'unknown-field', bid, a['id'], '%s uses field %r that does not exist in %s' % (where, k, c))
            for k in (a.get('f') or {}): need(k, 'filter')
            for k in (a.get('s') or {}): need(k, 'sort')
            for opk, body in (a.get('u') or {}).items():
                for k in body:
                    need(k, opk)
                    t = ftype(bid, c, k)
                    if opk == '$inc' and t not in NUM: add('error', 'type', bid, a['id'], '$inc on non-numeric field %s (%s)' % (k, t))
            for st in a.get('ops') or []:
                for k in st.get('f', {}): need(k, 'bulk filter')
            if a['op'] == 'aggregate':
                space = set(names); shaped = False; joined = {}
                for st in a['pipe']:
                    op = next(iter(st)); body = st[op]
                    if op == '$match':
                        for k in body:
                            if not shaped: need(k, '$match')
                    elif op == '$lookup':
                        fr = body['from']
                        if fr not in CF[bid]: add('error', 'unknown-field', bid, a['id'], '$lookup from unknown collection %s' % fr)
                        elif body['foreignField'] != '_id' and body['foreignField'] not in {f['name'] for f in CF[bid][fr]}:
                            add('error', 'unknown-field', bid, a['id'], '$lookup foreignField %s not in %s' % (body['foreignField'], fr))
                        if not shaped and body['localField'] not in names:
                            add('error', 'unknown-field', bid, a['id'], '$lookup localField %s not in %s' % (body['localField'], c))
                        joined[body['as']] = fr; names.add(body['as']); space.add(body['as'])
                    elif op == '$sort':
                        for k in body:
                            if k not in space and k.split('.')[0] not in space: add('error', 'unknown-field', bid, a['id'], '$sort key %r not in the pipeline output' % k)
                    elif op == '$group':
                        acc = []; refs_in({k: v for k, v in body.items()}, acc)
                        if not shaped:
                            for r in acc:
                                if r not in names: add('error', 'unknown-field', bid, a['id'], '$group references $%s which is not a field' % r)
                        def tcheck(k, x):
                            if k in ('$sum', '$avg', '$max', '$min') and isinstance(x, str) and x.startswith('$') and not shaped:
                                base_, _, rest_ = x[1:].partition('.')
                                t = ftype(bid, joined[base_], rest_) if base_ in joined else ftype(bid, c, x[1:])
                                ok = NUM | (DATE if k in ('$max', '$min') else set())
                                if t not in ok: add('error', 'type', bid, a['id'], '%s on field %s of type %s' % (k, x, t))
                            if k == '$dateToString' and isinstance(x, dict):
                                t = ftype(bid, c, str(x.get('date', ''))[1:])
                                if t not in DATE: add('error', 'type', bid, a['id'], '$dateToString on non-date field %s (%s)' % (x.get('date'), t))
                        walk_acc(body, tcheck)
                        space = {'_id'} | {k for k in body if k != '_id'}; shaped = True
                    elif op == '$project':
                        space = set(body) | {'_id'}; shaped = True
                    elif op == '$unwind':
                        r = body[1:] if isinstance(body, str) else None
                        if r and r not in space: add('error', 'unknown-field', bid, a['id'], '$unwind path $%s' % r)
                    elif op == '$bucket':
                        r = body['groupBy'][1:]
                        if r not in names: add('error', 'unknown-field', bid, a['id'], '$bucket groupBy $%s' % r)
                        elif ftype(bid, c, r) not in NUM: add('error', 'type', bid, a['id'], '$bucket on non-numeric field %s' % r)
                        space = {'_id'} | set(body.get('output', {})); shaped = True
            # range filters: parameter type vs field type
            def range_check(flt):
                for k, v in (flt or {}).items():
                    if isinstance(v, dict) and set(v) & RANGE_OPS:
                        ft = ftype(bid, c, k)
                        for op, pv in v.items():
                            m = re.fullmatch(r'@(\w+)\??', str(pv))
                            if not m: continue
                            p = next((p for p in PARAMS[(bid, a['id'])] if p['name'] == m.group(1)), None)
                            if not p: continue
                            pt = R.tok_parts(p['gen'])[0]
                            if pt == 'field':
                                pc, pf = R.tok_parts(p['gen'])[1][0].split('.'); pt = ftype(bid, pc, pf)
                            ptd = pt in DATE or pt in ('daysago', 'future'); ftd = ft in DATE
                            if ftd != ptd or (ft in NUM) != (pt in NUM):
                                add('error', 'type', bid, a['id'], 'range on %s (%s) with a %s parameter' % (k, ft, p['gen']))
            range_check(a.get('f'))
            if a['op'] == 'aggregate' and a['pipe'] and '$match' in a['pipe'][0]: range_check(a['pipe'][0]['$match'])


# ------------------------------------------------------------------ S2 lookups
def filter_placeholders(a):
    acc = {}
    def grab(d):
        B.collect_ph(d, acc)
    if a.get('f'): grab(a['f'])
    if a['op'] == 'aggregate':
        for st in a['pipe']:
            if '$match' in st: grab(st['$match'])
    return set(acc)


def check_lookups():
    for bid, b in raw.items():
        for a in b['apis']:
            for ph in filter_placeholders(a):
                p = next((p for p in PARAMS[(bid, a['id'])] if p['name'] == ph), None)
                if not p or not p['gen'].startswith('field('): continue
                c, f = R.tok_parts(p['gen'])[1][0].split('.')
                t = ftype(bid, c, f)
                if t == 'arr':
                    add('error', 'array-equality', bid, a['id'], 'filter %s equals a whole array; needs one element (elem())' % f, fix='elem(%s.%s)' % (c, f))
                elif t in R.HIGH_CARD:
                    add('error', 'lookup-miss', bid, a['id'], 'looks up %s.%s (%s) with a freshly generated value that will almost never exist; needs an existing value' % (c, f, t), fix='existing(%s.%s)' % (c, f))


# ------------------------------------------------------------------ S3 index support (ESR)
def shape(a):
    f = a.get('f') or {}
    if a['op'] == 'aggregate':
        f = a['pipe'][0].get('$match') if a['pipe'] and '$match' in a['pipe'][0] else None
        if f is None: return None
        s = {}
    else:
        s = a.get('s') or {}
    eq, rng, opt = [], [], set()
    for k, v in f.items():
        if k == '_id': return 'id'
        if k.startswith('$'): continue
        if isinstance(v, dict):
            if '$regex' in v:
                if str(v['$regex']).startswith('^'): rng.append(k)
                else: return 'substr'
            elif set(v) & RANGE_OPS: rng.append(k)
            elif set(v) <= {'$in', '$eq'}: eq.append(k)
        else:
            eq.append(k)
            if isinstance(v, str) and v.endswith('?'): opt.add(k)
    return eq, rng, list(s), opt


def supports(K, E, S, Rg):
    n = len(E)
    if set(K[:n]) != set(E): return False
    rest = K[n:]
    if S: return rest[:len(S)] == [x for x in S]
    if Rg: return bool(rest) and rest[0] == Rg[0]
    return True


def needed_index(E, S, Rg):
    return ','.join(list(E) + list(S) + [r for r in Rg if r not in S])


def check_indexes():
    out = []
    for bid, b in raw.items():
        for a in b['apis']:
            if a['op'] in ('insertOne', 'insertMany', 'bulkWrite', 'transaction'): continue
            sh = shape(a)
            if sh in (None, 'id', 'substr'): continue
            eq, rng, srt, opt = sh
            if not eq and not rng and not srt: continue
            idx = [B.idx_keys(i) for i in CIDX[bid][a['coll']]]
            variants = [('with all filters', eq)]
            if opt: variants.append(('without optional ' + '/'.join(sorted(opt)), [e for e in eq if e not in opt]))
            for label, E in variants:
                if not any(supports(K, E, srt, rng) for K in idx):
                    need = needed_index(E, srt, rng)
                    add('warn', 'index-not-ideal', bid, a['id'], 'no index serves the filter and sort in order (%s); a partial index scan plus in-memory sort or filter is likely' % label, need=need, coll=a['coll'])
                    out.append((bid, a['coll'], need))


# ------------------------------------------------------------------ S4 refs, cycles
def check_refs():
    for bid, b in raw.items():
        g = collections.defaultdict(set)
        for c, flds in CF[bid].items():
            for f in flds:
                fn, a = B.tok_parts(f['gen'])
                if fn == 'ref':
                    g[c].add(a[0])
                    if a[0] == c: add('note', 'self-reference', bid, None, '%s.%s refers to its own collection (seeder must pre-compute ids, which deterministic ids allow)' % (c, f['name']))
        # cycles (ignoring self loops)
        def dfs(n, seen, stack):
            for m in g[n]:
                if m == n: continue
                if m in stack: add('note', 'ref-cycle', bid, None, 'reference cycle %s' % ' -> '.join(stack + [m])); return
                if m not in seen:
                    seen.add(m); dfs(m, seen, stack + [m])
        for n in list(g): dfs(n, set(), [n])


# ------------------------------------------------------------------ S5 routes
def seg(p): return [s for s in p.strip('/').split('/')]
def is_w(s): return s.startswith('{')


def route_conflicts():
    for bid, b in raw.items():
        apis = b['apis']
        for i in range(len(apis)):
            for j in range(i + 1, len(apis)):
                x, y = apis[i], apis[j]
                if x['method'] != y['method']: continue
                sx, sy = seg(x['path']), seg(y['path'])
                if len(sx) != len(sy): continue
                if any(not is_w(p) and not is_w(q) and p != q for p, q in zip(sx, sy)): continue
                x_in_y = all(is_w(q) or not is_w(p) for p, q in zip(sx, sy))   # x matches a subset of y
                y_in_x = all(is_w(p) or not is_w(q) for p, q in zip(sx, sy))
                if x_in_y and y_in_x:
                    add('error', 'route-conflict', bid, x['id'] + ' / ' + y['id'], '%s %s and %s %s are the same route (wildcard names differ); Go would panic on registration' % (x['method'], x['path'], y['method'], y['path']))
                elif not x_in_y and not y_in_x:
                    add('error', 'route-conflict', bid, x['id'] + ' / ' + y['id'], '%s and %s overlap and neither is more specific' % (x['path'], y['path']))


# ------------------------------------------------------------------ S6 inventory
def inventory():
    ops = collections.Counter(); stages = collections.Counter(); ex = collections.Counter()
    for a in apps:
        for x in raw[a['bp']]['apis']:
            if x['id'] not in a['apis']: continue
            ops[x['op']] += 1
            if x['op'] == 'aggregate':
                for st in x['pipe']: stages[next(iter(st))] += 1
            for k in (x.get('u') or {}): ex[k] += 1
    return ops, stages, ex


# ------------------------------------------------------------------ S7-S10 sizing
TB = {'word': 9, 'name': 16, 'city': 9, 'country': 12, 'company': 16, 'email': 32, 'phone': 16, 'url': 38, 'slug': 24, 'uuid': 38, 'ip': 12,
      'title': 36, 'text': 130, 'para': 480, 'color': 10, 'int': 5, 'dec': 9, 'money': 9, 'bool': 2, 'date': 9, 'future': 9, 'enum': 12, 'ref': 13, 'place': 9, 'around': 9, 'grp': 5}


def tok_bytes(tok):
    fn, a = B.tok_parts(tok)
    if fn == 'arr': return 5 + (int(a[1]) + int(a[2])) / 2 * tok_bytes(a[0])
    return TB[fn]


def doc_bytes(bid, coll):
    return 22 + sum(len(f['name']) + 2 + tok_bytes(f['gen']) for f in CF[bid][coll])


def idx_entry_bytes(bid, coll, istr):
    sz = 0
    for k in B.idx_keys(istr):
        t = ftype(bid, coll, k)
        sz += TB.get(t, 16) if t != 'arr' else 40
    return sz + 12


def sizing():
    per_app = {}
    for a in apps:
        b = raw[a['bp']]; docs = 0; by = 0; ib = 0
        for c in b['colls']:
            if c['name'] not in a['colls']: continue
            n = B.size_docs(c['size'], a['size'])
            docs += n; by += n * doc_bytes(a['bp'], c['name'])
            if a['index'] == 'indexed':
                for i in c['idx']:
                    ib += n * idx_entry_bytes(a['bp'], c['name'], i)
        per_app[a['id']] = dict(docs=docs, data=by, idx=ib)
    return per_app


def traffic(app_ids):
    """Per-second figures at 1 request per second per endpoint for the listed apps."""
    ids = set(app_ids)
    resp = scan_docs = scan_docs_ml = ins_docs = ins_bytes = del_docs = 0.0
    nrd = nwr = 0
    for a in apps:
        if a['id'] not in ids: continue
        b = raw[a['bp']]; counts = {c['name']: B.size_docs(c['size'], a['size']) for c in b['colls'] if c['name'] in a['colls']}
        for x in b['apis']:
            if x['id'] not in a['apis']: continue
            c = x['coll']; db = doc_bytes(a['bp'], c); op = x['op']
            if op == 'find': resp += x['l'] * db
            elif op in ('findOne', 'findOneAndUpdate'): resp += db
            elif op == 'aggregate':
                lim = next((st['$limit'] for st in x['pipe'] if '$limit' in st), None)
                resp += (lim or 12) * 70
            elif op == 'countDocuments': resp += 40
            else: resp += 60
            if op == 'insertOne': ins_docs += 1; ins_bytes += db
            elif op == 'insertMany': ins_docs += x['n']; ins_bytes += x['n'] * db
            elif op == 'transaction':
                for st in x['steps']:
                    if st['op'] == 'insertOne': ins_docs += 1; ins_bytes += doc_bytes(a['bp'], st['coll'])
            elif op == 'deleteOne': del_docs += 1
            elif op == 'deleteMany': del_docs += 20
            sh = shape(x) if op not in ('insertOne', 'insertMany', 'transaction') else None
            idxd = a['index'] == 'indexed'
            scans = False
            if sh == 'substr': scans = True
            elif sh is None and op in ('aggregate', 'distinct'): scans = True
            elif sh in (None, 'id'): scans = False
            else:
                eq, rng, srt, opt = sh
                if eq or rng:
                    idx = [B.idx_keys(i) for i in CIDX[a['bp']][c]]
                    scans = (not idxd) or not any(set(K[:len(eq)]) == set(eq) for K in idx) if eq else (not idxd or not any(K[0] == rng[0] for K in idx))
            if scans:
                scan_docs += counts[c]
                if a['size'] in ('M', 'L'): scan_docs_ml += counts[c]
    return dict(resp=resp, scan=scan_docs, scan_ml=scan_docs_ml, ins_docs=ins_docs, ins_bytes=ins_bytes, del_docs=del_docs)


# ------------------------------------------------------------------ S11 state-draining, unbounded deletes
def check_misc():
    for bid, b in raw.items():
        for a in b['apis']:
            f = a.get('f') or {}; u = (a.get('u') or {}).get('$set') or {}
            for k, v in f.items():
                if isinstance(v, bool) and k in u and isinstance(u[k], bool) and u[k] != v:
                    add('note', 'state-draining', bid, a['id'], 'matches only documents with %s=%s and flips it to %s, so the work shrinks as documents flip' % (k, v, u[k]))
            if a['op'] in ('deleteOne', 'deleteMany'):
                if not any(x['op'] in ('insertOne', 'insertMany') and x['coll'] == a['coll'] for x in b['apis']) and not any(
                        st['op'] == 'insertOne' and st['coll'] == a['coll'] for x in b['apis'] if x['op'] == 'transaction' for st in x['steps']):
                    add('warn', 'delete-without-insert', bid, a['id'], 'deletes from %s, which no API in this category inserts into, so it can only delete seeded documents' % a['coll'])


# ------------------------------------------------------------------ functional run
def functional(main_docs=600, trials=8):
    import mongomock
    res = {}
    t0 = time.time()
    for bid, b in raw.items():
        a = next(x for x in apps if x['bp'] == bid and x['variant'] == 4)
        cf = CF[bid]
        counts = {}
        for c in b['colls']:
            m = 1.0 if c['size'] == 'main' else float(c['size'][1:])
            counts[c['name']] = max(20, min(int(main_docs * m), main_docs * 4))
        ctx = R.Ctx('t-' + bid, counts, b['vocab'][0], b['vocab'][1], b['vocab'][2][3].split(','))
        client = mongomock.MongoClient(); db = client['t']
        for c in b['colls']:
            n = counts[c['name']]
            db[c['name']].insert_many([R.make_doc(ctx, c['name'], cf[c['name']], i) for i in range(n)])
        r = R.SM(R.seed(bid))
        for x in b['apis']:
            hits = 0; err = None; kind = None
            for _ in range(trials):
                try:
                    kind, n = R.run_api(x, PARAMS[(bid, x['id'])], lambda nm: db[nm], ctx, cf, r)
                    hits += 1 if n else 0
                except NotImplementedError as e:
                    err = 'mock-unsupported: %s' % e; break
                except Exception as e:  # noqa
                    err = '%s: %s' % (type(e).__name__, str(e)[:120]); break
            res[(bid, x['id'])] = dict(hits=hits, trials=trials, err=err, kind=kind)
            if err:
                sev = 'note' if err.startswith('mock-unsupported') else 'error'
                add(sev, 'run-error', bid, x['id'], err)
            elif hits < trials * .5 and x['op'] not in ('deleteOne', 'deleteMany'):
                add('warn', 'low-hit', bid, x['id'], 'returned or matched nothing in %d of %d runs with the current parameter rules' % (trials - hits, trials))
    print('functional run: %.0fs, %d APIs' % (time.time() - t0, len(res)))
    return res


def main():
    functional_on = '--functional' in sys.argv
    check_fields(); check_lookups(); check_indexes(); check_refs(); route_conflicts(); check_misc()
    ops, stages, ex = inventory()
    per = sizing()
    ids = [a['id'] for a in apps]
    t_all = traffic(ids); t200 = traffic(ids[:200]); t100 = traffic(ids[200:])
    # worst-case 200 apps by data size
    big = sorted(per, key=lambda k: per[k]['data'] + per[k]['idx'], reverse=True)[:200]
    func = None
    if functional_on:
        a = sys.argv
        md = int(a[a.index('--docs') + 1]) if '--docs' in a else 600
        tr = int(a[a.index('--trials') + 1]) if '--trials' in a else 8
        func = functional(md, tr)
    GB = 1e9
    summary = dict(
        counts={'%s:%s' % k: v for k, v in collections.Counter((f['sev'], f['check']) for f in F).items()},
        ops=dict(ops), stages=dict(stages), updates=dict(ex),
        storage_gb=dict(all=sum(v['data'] + v['idx'] for v in per.values()) / GB,
                        first200=sum(per[i]['data'] + per[i]['idx'] for i in ids[:200]) / GB,
                        biggest200=sum(per[i]['data'] + per[i]['idx'] for i in big) / GB,
                        data_all=sum(v['data'] for v in per.values()) / GB, idx_all=sum(v['idx'] for v in per.values()) / GB),
        docs=dict(all=sum(v['docs'] for v in per.values()), first200=sum(per[i]['docs'] for i in ids[:200])),
        traffic_all=t_all, traffic_first200=t200, traffic_last100=t100)
    print(json.dumps({k: (dict((str(kk), vv) for kk, vv in v.items()) if isinstance(v, dict) else v) for k, v in summary.items()}, indent=1, default=str))
    json.dump(dict(findings=F, summary=json.loads(json.dumps(summary, default=str))), open(os.path.join(HERE, 'review_findings.json'), 'w'), indent=1)
    print('findings:', len(F))


if __name__ == '__main__':
    main()
