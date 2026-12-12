#!/usr/bin/env python3
"""Expands the category blueprints (60 in batch 1, 60 in batch 2) into 600 apps, lints them, and writes
app-definitions.json (for the Go engine), app-definitions.md (the reference) and
app-definitions.html (for people), in the folder above this one.

Run from anywhere:  python3 catalog/build_app_definitions.py
"""
import json, os, random, re, sys
from collections import Counter, defaultdict

HERE = os.path.dirname(os.path.abspath(__file__))
OUT = os.path.dirname(HERE)
sys.path.insert(0, HERE)
import dsl
import importlib  # noqa: E402
BATCH1_MODULES = ('bp_productivity', 'bp_business', 'bp_ecommerce', 'bp_social', 'bp_finance', 'bp_health', 'bp_education', 'bp_lifestyle', 'bp_media', 'bp_devtools')
BATCH2_MODULES = ('bp2_travel_logistics', 'bp2_hospitality_hr', 'bp2_health_community', 'bp2_iot_sports_media', 'bp2_finance_edu_ai', 'bp2_marketing_home')
for _m in BATCH1_MODULES + BATCH2_MODULES:
    try:
        importlib.import_module(_m)
    except ModuleNotFoundError as _e:
        if _e.name != _m: raise
        print('note: missing', _m)

BP = dsl.BP
SIZE_DOCS = {'XS': 1000, 'S': 10000, 'M': 50000, 'L': 100000, 'XL': 500000}
BASE_SHARE = {'XS': 75, 'S': 120, 'M': 84, 'L': 21}       # shuffled first, so existing assignments stay stable
SIZE_SHARE = {'XS': 75, 'S': 120, 'M': 84, 'L': 16, 'XL': 5}
DOC_CAP = {'XS': 200000, 'S': 200000, 'M': 200000, 'L': 200000, 'XL': 600000}
# Five apps with a main collection of 500,000 documents. They are all log-like data sets, drawn from the L apps.
XL_APPS = ['app-0269', 'app-0275', 'app-0293', 'app-0116', 'app-0201']
# Batch 2 (app-0301 to app-0600, blueprints 61 to 120): same size mix, 70% of the apps indexed (batch 1: 34%), never enabled by default.
# Target for the whole catalog: at least 60% of the read queries (find, findOne, count, distinct, aggregate) are served by an index.
N_BP1 = 60                      # blueprints of batch 1; apps 1 to 300
# Five apps of batch 2 with a main collection of 500,000 documents, drawn from the L apps: loan transactions (library-lending), a donations
# ledger (donation-tracker), a news article stream (news-aggregator), daily attendance marks (school-attendance) and ad events (campaign-analytics).
XL_APPS2 = ['app-0432', 'app-0429', 'app-0502', 'app-0532', 'app-0579']
# Default enabled set: 100 apps, chosen to keep the mix of the full 300 (see choose_default_on)
DEFAULT_ON_COUNT = 100
DEFAULT_ON_TARGET = dict(simple=60, medium=40, indexed=30, XS=27, S=40, M=28, L=5, XL=0)
BANNED = ['$search', '$searchMeta', '$vectorSearch', '$text']
ALLOWED_STAGES = {'$match', '$group', '$sort', '$limit', '$skip', '$project', '$addFields', '$unwind',
                  '$lookup', '$facet', '$bucket', '$count', '$sample', '$set'}
ERRORS, WARNS = [], []


def err(m): ERRORS.append(m)
def warn(m): WARNS.append(m)


# ---------------------------------------------------------------- parsing
def split_top(s):
    out, d, cur = [], 0, ''
    for ch in s:
        if ch == '(':
            d += 1
        elif ch == ')':
            d -= 1
        if ch == ',' and d == 0:
            out.append(cur.strip()); cur = ''
        else:
            cur += ch
    if cur.strip():
        out.append(cur.strip())
    return out


def parse_fields(spec):
    fields = []
    for item in split_top(spec):
        name, tok = item.split(':', 1)
        fields.append(dict(name=name.strip(), gen=tok.strip()))
    return fields


def tok_parts(tok):
    m = re.match(r'^(\w+)(?:\((.*)\))?$', tok, re.S)
    if not m:
        raise ValueError('bad token ' + tok)
    return m.group(1), (split_top(m.group(2)) if m.group(2) is not None else [])


SIMPLE = {'name': 'a person name', 'email': 'an email address', 'phone': 'a phone number', 'city': 'a city name',
          'country': 'a country name', 'company': 'a company name', 'url': 'a URL', 'slug': 'a URL slug',
          'uuid': 'a UUID string', 'ip': 'an IP address', 'word': 'a single word', 'title': 'a short title (3 to 8 words)',
          'text': 'a sentence of 10 to 30 words', 'para': 'a paragraph of 40 to 100 words', 'color': 'a hex colour',
          'place': 'a city from a small list of 15 places'}


def describe(tok):
    fn, a = tok_parts(tok)
    if fn in SIMPLE and not a:
        return SIMPLE[fn]
    if fn == 'int': return 'integer %s to %s' % (a[0], a[1])
    if fn == 'dec': return 'decimal %s to %s' % (a[0], a[1])
    if fn == 'money': return 'amount %s to %s (2 decimals)' % (a[0], a[1])
    if fn == 'bool': return 'true about %d%% of the time' % round(float(a[0] if a else .5) * 100)
    if fn == 'date': return 'date within the last %s days' % a[0]
    if fn == 'future': return 'date within the next %s days' % a[0]
    if fn == 'around': return 'date within %s days before or after the seed time' % a[0]
    if fn == 'grp': return 'group number: about %s documents share each value' % a[0]
    if fn == 'ref': return 'existing %s._id (a few popular ids are hot)' % a[0]
    if fn == 'enum':
        parts = [x.split(':') for x in a]
        if all(len(p) == 2 for p in parts):
            return 'one of ' + ', '.join('%s (%s%%)' % (p[0], p[1]) for p in parts)
        return 'one of ' + ', '.join(p[0] for p in parts)
    if fn == 'arr': return 'array of %s to %s items: %s' % (a[1], a[2], describe(a[0]))
    if fn == 'emb': return 'embedded document'
    raise ValueError('unknown generator ' + tok)


def enum_values(tok):
    fn, a = tok_parts(tok)
    assert fn == 'enum'
    return [x.split(':')[0] for x in a]


def apply_vocab_tok(tok, values):
    fn, a = tok_parts(tok)
    old = [x.split(':') for x in a]
    if len(old) == len(values) and all(len(p) == 2 for p in old):
        return 'enum(' + ','.join('%s:%s' % (v, p[1]) for v, p in zip(values, old)) + ')'
    return 'enum(' + ','.join(values) + ')'


# ---------------------------------------------------------------- rendering
IDENT = re.compile(r'^[A-Za-z_$][\w$]*$')


def jk(k): return k if IDENT.match(k) else json.dumps(k)


def js(v):
    if isinstance(v, dict):
        return '{ ' + ', '.join('%s: %s' % (jk(k), js(x)) for k, x in v.items()) + ' }' if v else '{}'
    if isinstance(v, list):
        return '[' + ', '.join(js(x) for x in v) + ']'
    if isinstance(v, str):
        if re.fullmatch(r'@\w+\??', v):
            return '<' + v[1:] + '>'
        return re.sub(r'@(\w+\??)', r'<\1>', json.dumps(v))
    if isinstance(v, bool): return 'true' if v else 'false'
    if v is None: return 'null'
    return str(v)


def collect_ph(v, acc):
    if isinstance(v, dict):
        for x in v.values(): collect_ph(x, acc)
    elif isinstance(v, list):
        for x in v: collect_ph(x, acc)
    elif isinstance(v, str):
        for m in re.finditer(r'@(\w+)(\??)', v):
            acc.setdefault(m.group(1), False)
            if m.group(2): acc[m.group(1)] = True


def shell(a, coll_fields):
    c, op = a['coll'], a['op']
    if op == 'find':
        s = 'db.%s.find(%s%s)' % (c, js(a['f']), (', ' + js(a['proj'])) if a.get('proj') else '')
        if a.get('s'): s += '.sort(%s)' % js(a['s'])
        if a.get('sk'): s += '.skip(%s)' % js(a['sk'])
        return s + '.limit(%s)' % a['l']
    if op == 'findOne': return 'db.%s.findOne(%s)' % (c, js(a['f']))
    if op == 'countDocuments': return 'db.%s.countDocuments(%s)' % (c, js(a['f']))
    if op == 'distinct': return 'db.%s.distinct(%s, %s)' % (c, json.dumps(a['field']), js(a['f']))
    if op == 'insertOne':
        return 'db.%s.insertOne(%s)' % (c, js(gen_doc(a, coll_fields)))
    if op == 'insertMany':
        return 'db.%s.insertMany([ %s, ... %d documents ])' % (c, js(gen_doc(a, coll_fields)), a['n'])
    if op == 'updateOne':
        return 'db.%s.updateOne(%s, %s%s)' % (c, js(a['f']), js(a['u']), ', { upsert: true }' if a.get('upsert') else '')
    if op == 'findOneAndUpdate':
        return 'db.%s.findOneAndUpdate(%s, %s, { %sreturnDocument: "after" })' % (
            c, js(a['f']), js(a['u']), ('sort: %s, ' % js(a['s'])) if a.get('s') else '')
    if op == 'deleteOne': return 'db.%s.deleteOne(%s)' % (c, js(a['f']))
    if op == 'deleteMany':
        return 'ids = db.%s.find(%s, { _id: 1 }).limit(%d)\ndb.%s.deleteMany({ _id: { $in: ids } })' % (c, js(a['f']), a['l'], c)
    if op == 'aggregate':
        return 'db.%s.aggregate([\n%s\n])' % (c, ',\n'.join('  ' + js(st) for st in a['pipe']))
    if op == 'bulkWrite':
        rows = []
        for o in a['ops']:
            o = dict(o); k = o.pop('op')
            if k == 'insertOne':
                rows.append('  { insertOne: { document: %s } }' % js(o.get('d') or {'...': 'generated'}))
            elif k == 'updateOne':
                rows.append('  { updateOne: { filter: %s, update: %s } }' % (js(o['f']), js(o['u'])))
            elif k == 'deleteOne':
                rows.append('  { deleteOne: { filter: %s } }' % js(o['f']))
        return 'db.%s.bulkWrite([\n%s\n])' % (c, ',\n'.join(rows))
    if op == 'transaction':
        rows = []
        for st in a['steps']:
            k = st['op']
            if k == 'insertOne': rows.append('  db.%s.insertOne(%s)' % (st['coll'], js(st.get('d') or {'...': 'generated'})))
            elif k == 'updateOne': rows.append('  db.%s.updateOne(%s, %s)' % (st['coll'], js(st['f']), js(st['u'])))
            elif k == 'findOne': rows.append('  db.%s.findOne(%s)' % (st['coll'], js(st['f'])))
            elif k == 'deleteOne': rows.append('  db.%s.deleteOne(%s)' % (st['coll'], js(st['f'])))
        return 'session.withTransaction(() => {\n%s\n})' % '\n'.join(rows)
    raise ValueError(op)


def gen_doc(a, coll_fields):
    d = {}
    for f in coll_fields[a['coll']]:
        d[f['name']] = a['d'][f['name']] if f['name'] in a.get('d', {}) else '<%s>' % f['name']
    # render generated values as <field> markers (strings starting with '<' are shown raw)
    return {k: ('@' + k) if v == '<%s>' % k else v for k, v in d.items()}


# ---------------------------------------------------------------- param inference
def infer(name, coll, cf):
    """Return a generator token for placeholder `name` of an API on collection `coll`."""
    if name == 'id':
        return 'pick(%s)' % coll
    for f in cf[coll]:
        if f['name'] == name:
            return 'field(%s.%s)' % (coll, name)
    return None


def walk_ph_in_api(a):
    acc = {}
    for k in ('f', 'u', 's', 'pipe', 'ops', 'steps', 'd'):
        if k in a and a[k] is not None:
            collect_ph(a[k], acc)
    return acc


HIGH_CARD = {'uuid', 'slug', 'url', 'email', 'title', 'text', 'para', 'phone', 'ip', 'name', 'company'}


def filter_ph(a):
    acc = {}
    if a.get('f'): collect_ph(a['f'], acc)
    if a['op'] == 'aggregate':
        for st in a['pipe']:
            if '$match' in st: collect_ph(st['$match'], acc)
    return set(acc)


def param_gen_info(a, coll_fields):
    """Resolved parameters for an API: list of dicts(name, gen, where, optional)."""
    acc = walk_ph_in_api(a)
    fph = filter_ph(a)
    path_params = re.findall(r'\{(\w+)\}', a['path'])
    out = []
    names = list(acc.keys())
    for pp in path_params:
        if pp not in names:
            names.append(pp)
    for n in names:
        gen = a.get('p', {}).get(n) or infer(n, a['coll'], coll_fields)
        if gen is None and n in path_params:
            gen = infer(n, a['coll'], coll_fields)
        if gen is None:
            err('%s: cannot infer parameter @%s' % (a['id'], n))
            gen = '?'
        elif gen.startswith('field(') and (n in fph or (n in path_params and a['op'] in ('findOne', 'find', 'countDocuments', 'aggregate', 'updateOne', 'deleteOne', 'findOneAndUpdate'))):
            c_, f_ = gen[6:-1].split('.')
            fld = next(x for x in coll_fields[c_] if x['name'] == f_)
            t_ = tok_parts(fld['gen'])[0]
            if t_ == 'arr': gen = 'elem(%s.%s)' % (c_, f_)
            elif t_ in HIGH_CARD and n in fph: gen = 'existing(%s.%s)' % (c_, f_)
        where = 'path' if n in path_params else ('query' if a['method'] in ('GET', 'DELETE') else 'body')
        out.append(dict(name=n, gen=gen, where=where, optional=acc.get(n, False)))
    return out


# ---------------------------------------------------------------- index analysis
RANGE_OPS = {'$gte', '$gt', '$lte', '$lt'}


def analyse_filter(f):
    eq, rng, mode = [], [], None
    for k, v in f.items():
        if k == '_id':
            return None, None, 'id'
        if k.startswith('$'):
            mode = 'complex'; continue
        if isinstance(v, dict):
            ks = set(v)
            if '$regex' in ks:
                if str(v['$regex']).startswith('^'):
                    rng.append(k)
                else:
                    mode = 'substr'
            elif ks & RANGE_OPS:
                rng.append(k)
            elif ks <= {'$in', '$eq'}:
                eq.append(k)
            else:
                mode = mode or 'unindexable'
        else:
            eq.append(k)
    return eq, rng, mode


def idx_keys(s): return [k.lstrip('-') for k in s.split(',')]


def coverage(a, idxs):
    """Return (kind, index_string) kind in id|covered|uncovered|substr|scan|none"""
    op = a['op']
    f = a.get('f') or {}
    sort = a.get('s') or {}
    if op == 'aggregate':
        first = a['pipe'][0] if a['pipe'] else {}
        if '$match' in first:
            f = first['$match']
            sort = {}
        else:
            return 'scan', None
    if op in ('insertOne', 'insertMany', 'bulkWrite', 'transaction'):
        return 'write', None
    if op == 'distinct' and not f:
        return 'scan', None
    eq, rng, mode = analyse_filter(f)
    if mode == 'id':
        return 'id', None
    if mode == 'substr':
        return 'substr', None
    if not eq and not rng:
        if sort:
            sf = next(iter(sort))
            for i in idxs:
                if idx_keys(i)[0] == sf: return 'covered', i
            return 'uncovered', None
        return 'none', None
    for i in idxs:
        k = idx_keys(i)
        if eq and set(k[:len(eq)]) == set(eq):
            return 'covered', i
        if not eq and rng and k[0] == rng[0]:
            return 'covered', i
    return 'uncovered', None


PLAN_IDX = {'id': 'Uses the built-in _id index (same in both profiles).',
            'substr': 'Collection scan in both profiles: a case-insensitive substring regex cannot use an index.',
            'scan': 'Reads the whole collection in both profiles (aggregation or distinct without a leading filter).',
            'none': 'No index needed: unfiltered read with a limit.',
            'write': 'Write. In an indexed app every secondary index is also updated (more work per write).'}


def plan_text(kind, idx):
    if kind in PLAN_IDX:
        a = b = PLAN_IDX[kind]
        if kind == 'write':
            b = 'Write with only the _id index to maintain.'
        return a, b
    if kind == 'covered':
        return 'The filter uses the index on (%s).' % idx, 'There is no index beyond _id, so the filter reads every document in the collection.'
    return 'Not covered by any index in the blueprint (review).', 'Collection scan.'


# ---------------------------------------------------------------- index derivation
def ix_shape(a):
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


def ix_supports(K, E, S, Rg):
    n = len(E)
    if set(K[:n]) != set(E): return False
    rest = K[n:]
    if S: return rest[:len(S)] == list(S)
    if Rg: return bool(rest) and rest[0] == Rg[0]
    return True


def ix_needed(E, S, Rg):
    return ','.join(list(E) + list(S) + [r for r in Rg if r not in S])


DERIVED = []


def derive_indexes(b):
    """Add the indexes that every filtered read/update needs for an index-ordered plan (equality, then sort, then range),
    with and without optional filter clauses. Existing indexes are kept; a needed index that is already a prefix is skipped."""
    idx = {c['name']: c['idx'] for c in b['colls']}
    for a in b['apis']:
        if a['op'] in ('insertOne', 'insertMany', 'bulkWrite', 'transaction'): continue
        sh = ix_shape(a)
        if sh in (None, 'id', 'substr'): continue
        eq, rng, srt, opt = sh
        if not eq and not rng and not srt: continue
        variants = [eq] + ([[e for e in eq if e not in opt]] if opt else [])
        for E in variants:
            ks = [idx_keys(i) for i in idx[a['coll']]]
            if any(ix_supports(K, E, srt, rng) for K in ks): continue
            need = ix_needed(E, srt, rng)
            idx[a['coll']].append(need)
            DERIVED.append((b['id'], a['coll'], need, a['id']))


# ---------------------------------------------------------------- expansion
def human(id): return id.replace('_', ' ').capitalize()


def size_docs(size, tier):
    base = SIZE_DOCS[tier]
    if size == 'main': mult = 1.0
    else: mult = float(size[1:])
    return int(min(DOC_CAP[tier], max(20, round(base * mult))))


def level_set(v): return {1: {1}, 2: {1, 2}, 3: {1, 3}}.get(v, {1, 2, 3, 4})


def indexed_variants():
    """Deterministic choice of the 90 indexed apps (30%): (blueprint index, variant) pairs."""
    s = set()
    for b in range(60):
        if b % 2 == 0:
            s.add((b, 1 + (b // 2) % 3)); s.add((b, 4 + (b // 2) % 2))
        else:
            j = b // 2
            s.add((b, (4 + j % 2) if j % 5 == 0 else (1 + j % 3)))
    return s


# Twelve more batch-1 apps are indexed (102 of 300 in batch 1, 34%) so that 60% or more of all read queries in the catalog use an index
# (58.8% before). They are spread over the blueprints, none is on by default (so the default-on mix does not change) and none is XL.
# (blueprint index, variant) pairs: app-0014, 0039, 0057, 0085, 0103, 0125, 0149, 0176, 0200, 0226, 0250, 0273.
INDEXED_EXTRA = {(2, 4), (7, 4), (11, 2), (16, 5), (20, 3), (24, 5), (29, 4), (35, 1), (39, 5), (45, 1), (49, 5), (54, 3)}
MIN_INDEXED_READ_SHARE = 0.60
QUERY_OPS = ('find', 'findOne', 'countDocuments', 'distinct', 'aggregate')


def indexed_variants2(n_bp):
    """Batch 2: 70% of the apps are indexed. Per blueprint, 4 of the 5 variants (even position) or 3 of 5 (odd position) are indexed,
    so 60 blueprints give 210 of 300 apps. Which variants are left out rotates, so every complexity and size mix is covered."""
    s = set()
    for j in range(n_bp):
        b = N_BP1 + j
        out = {(j * 2) % 5 + 1} if j % 2 == 0 else {(j * 2) % 5 + 1, (j * 2 + 2) % 5 + 1}
        for v in range(1, 6):
            if v not in out: s.add((b, v))
    return s


def choose_default_on(apps):
    """Pick DEFAULT_ON_COUNT apps: every category at least once, the rest twice, with the complexity, index and size mix of
    DEFAULT_ON_TARGET and no XL apps. Deterministic (seeded hill climbing)."""
    r = random.Random(7)
    bycat = defaultdict(list)
    for a in apps:
        if a['size'] != 'XL': bycat[a['bp']].append(a)
    cats = list(bycat)
    T = DEFAULT_ON_TARGET

    def cost(sel):
        c = Counter()
        for a in sel:
            c[a['complexity']] += 1; c[a['size']] += 1
            if a['index'] == 'indexed': c['indexed'] += 1
        return sum(abs(c[k] - v) for k, v in T.items())

    best = None
    for restart in range(40):
        twice = set(r.sample(cats, DEFAULT_ON_COUNT - len(cats)))
        sel = []
        for cat in cats:
            sel += r.sample(bycat[cat], 2 if cat in twice else 1)
        cur = cost(sel)
        for _ in range(20000):
            if cur == 0: break
            i = r.randrange(len(sel)); old = sel[i]
            cand = r.choice(bycat[old['bp']])
            if cand in sel: continue
            sel[i] = cand
            nc = cost(sel)
            if nc <= cur: cur = nc
            else: sel[i] = old
        if best is None or cur < best[0]: best = (cur, list(sel))
        if cur == 0: break
    assert best[0] == 0, 'could not meet the default-on targets (%d off)' % best[0]
    return {a['id'] for a in best[1]}


def build():
    tiers = []
    for t, n in BASE_SHARE.items(): tiers += [t] * n
    random.Random(42).shuffle(tiers)
    for xid in XL_APPS:
        i = int(xid.split('-')[1]) - 1
        assert tiers[i] == 'L', xid
        tiers[i] = 'XL'
    # batch 2 sizes: the same shares as batch 1, shuffled with another seed (so the shuffle itself is independent of batch 1)
    tiers2 = []
    for t, n in BASE_SHARE.items(): tiers2 += [t] * n
    random.Random(43).shuffle(tiers2)
    for xid in XL_APPS2:
        i = int(xid.split('-')[1]) - 301
        assert tiers2[i] == 'L', xid
        tiers2[i] = 'XL'
    tiers += tiers2
    idxset = indexed_variants() | INDEXED_EXTRA | indexed_variants2(max(0, len(BP) - N_BP1))
    blueprints, apps = [], []
    for bi, b in enumerate(BP):
        derive_indexes(b)
        cf = {c['name']: parse_fields(c['fields']) for c in b['colls']}
        cnames = {c['name'] for c in b['colls']}
        bpd = dict(id=b['id'], group=b['group'], title=b['title'], desc=b['desc'], vocab=dict(coll=b['vocab'][0], field=b['vocab'][1]),
                   colls=[], apis=[])
        for c in b['colls']:
            bpd['colls'].append(dict(name=c['name'], size=c['size'], lvl=c['lvl'], idx=c['idx'],
                                     fields=[dict(name=f['name'], gen=f['gen'], desc=describe(f['gen'])) for f in cf[c['name']]]))
            for f in cf[c['name']]:
                fn, a = tok_parts(f['gen'])
                if fn == 'ref' and a[0] not in cnames: err('%s.%s refs unknown %s' % (b['id'], c['name'], a[0]))
        vc, vf = b['vocab'][0], b['vocab'][1]
        vtok = next((f['gen'] for f in cf[vc] if f['name'] == vf), None)
        if vtok is None or tok_parts(vtok)[0] != 'enum':
            err('%s vocab field %s.%s is not an enum' % (b['id'], vc, vf))
        orig_vals = (enum_values(vtok) if vtok else []) + [x for lst_ in b['vocab'][2] for x in lst_.split(',')]
        for a in b['apis']:
            if a['coll'] not in cnames: err('%s api %s: unknown collection %s' % (b['id'], a['id'], a['coll']))
            blob = json.dumps({k: a.get(k) for k in ('f', 'u', 's', 'pipe', 'ops', 'steps', 'd')})
            strvals = []
            def _sv(x):
                if isinstance(x, dict):
                    for y in x.values(): _sv(y)
                elif isinstance(x, list):
                    for y in x: _sv(y)
                elif isinstance(x, str): strvals.append(x)
            _sv([a.get(k) for k in ('f', 'u', 'pipe', 'ops', 'steps', 'd')])
            for ban in BANNED:
                if '"%s"' % ban in blob: err('%s api %s: banned %s' % (b['id'], a['id'], ban))
            if a['op'] == 'aggregate':
                for st in a['pipe']:
                    sk = next(iter(st))
                    if sk not in ALLOWED_STAGES: err('%s api %s: stage %s not allowed' % (b['id'], a['id'], sk))
                    if sk == '$lookup' and st['$lookup']['from'] not in cnames: err('%s api %s: lookup from unknown coll' % (b['id'], a['id']))
            # vocab literal check
            for v in orig_vals:
                if v in strvals and a['coll'] == vc:
                    err('%s api %s: literal vocab value %r used in query' % (b['id'], a['id'], v))
            params = param_gen_info(a, cf)
            idxs = next(c['idx'] for c in b['colls'] if c['name'] == a['coll']) if a['coll'] in cnames else []
            kind, ix = coverage(a, idxs)
            pi, pu = plan_text(kind, ix)
            if kind == 'uncovered': warn('%s api %s: no covering index (%s)' % (b['id'], a['id'], json.dumps(a.get('f') or a.get('pipe', [{}])[0])[:80]))
            ad = dict(id=a['id'], lvl=a['lvl'], op=a['op'], method=a['method'], path=a['path'], coll=a['coll'], cost=a['cost'],
                      query=shell(a, cf), params=params, plan_idx=pi, plan_scan=pu, plan_kind=kind,
                      plan_code={'id': 'id', 'substr': 'substr', 'scan': 'scan', 'none': 'none', 'write': 'w', 'uncovered': 'unc'}.get(kind) or ('ix:' + ix),
                      spec={k: a[k] for k in ('f', 'u', 's', 'l', 'sk', 'proj', 'field', 'pipe', 'ops', 'steps', 'd', 'n', 'upsert') if k in a and a[k] not in (None, {})})
            if a.get('regex'): ad['regex'] = a['regex']
            bpd['apis'].append(ad)
        # unique (method, path) and ids
        seen = set()
        for a in b['apis']:
            k = (a['method'], a['path'])
            if k in seen: err('%s duplicate endpoint %s %s' % (b['id'], *k))
            seen.add(k)
        if len({a['id'] for a in b['apis']}) != len(b['apis']): err('%s duplicate api ids' % b['id'])
        blueprints.append(bpd)

        for v in range(1, 6):
            lv = level_set(v)
            complexity = 'simple' if v <= 3 else 'medium'
            colls = [c['name'] for c in b['colls'] if c['lvl'] in lv]
            apis = [a['id'] for a in b['apis'] if a['lvl'] in lv]
            # drop ref fields to excluded collections: they must not be used
            for a in b['apis']:
                if a['id'] in apis and a['coll'] not in colls: err('%s v%d api %s uses excluded coll %s' % (b['id'], v, a['id'], a['coll']))
            for c in colls:
                for f in cf[c]:
                    fn, args = tok_parts(f['gen'])
                    if fn == 'ref' and args[0] not in colls:
                        err('%s v%d: %s.%s refs excluded %s' % (b['id'], v, c, f['name'], args[0]))
            ncol, napi = len(colls), len(apis)
            if complexity == 'simple' and not (1 <= ncol <= 3 and 4 <= napi <= 7): err('%s v%d simple has %d colls %d apis' % (b['id'], v, ncol, napi))
            if complexity == 'medium' and not (3 <= ncol <= 5 and 8 <= napi <= 14): err('%s v%d medium has %d colls %d apis' % (b['id'], v, ncol, napi))
            ops = {a['op'] for a in b['apis'] if a['id'] in apis}
            reads = ops & {'find', 'findOne', 'countDocuments', 'distinct', 'aggregate'}
            writes = ops & {'insertOne', 'insertMany', 'updateOne', 'findOneAndUpdate', 'deleteOne', 'deleteMany', 'bulkWrite', 'transaction'}
            if not reads or not writes: err('%s v%d lacks read or write api' % (b['id'], v))
            n = bi * 5 + v
            tier = tiers[n - 1]
            apps.append(dict(id='app-%04d' % n, db='app_%04d' % n, batch=1 if bi < N_BP1 else 2, bp=b['id'], variant=v, name=b['names'][v - 1][0],
                             tagline=b['names'][v - 1][1], complexity=complexity, size=tier,
                             index='indexed' if (bi, v) in idxset else 'unindexed', colls=colls, apis=apis,
                             vocab=b['vocab'][2][v - 1].split(',')))
    # The default-on set is chosen with the index profile the apps had before INDEXED_EXTRA, so it does not change when more apps are indexed.
    extra_ids = {'app-%04d' % (bi * 5 + v) for bi, v in INDEXED_EXTRA}
    on = choose_default_on([dict(a, index='unindexed') if a['id'] in extra_ids else a for a in apps if a['batch'] == 1])
    if on & extra_ids: err('an app of INDEXED_EXTRA is on by default: %s' % sorted(on & extra_ids))
    for a in apps: a['on'] = a['id'] in on
    return blueprints, apps


# ---------------------------------------------------------------- stats
def api_index_stats(blueprints, apps):
    """Per batch: apps, indexed apps, and how many of the endpoints are served by an index. A read API is index-served when its plan is
    `id` (the built-in _id index) or `ix:...` in an indexed app. Writes, `none` (unfiltered read with a limit), `scan` and `substr` are
    not counted as index-served; `all` is over every endpoint, `filtered` over the reads that have a filter (id, ix, uncovered, substr, scan)."""
    bpd = {b['id']: {x['id']: x for x in b['apis']} for b in blueprints}
    out = {}
    for batch in sorted({a['batch'] for a in apps}):
        o = dict(apps=0, indexed=0, endpoints=0, ep_indexed=0, writes=0, reads=0, served=0, id=0, ix=0, scan=0, substr=0, none=0, unc=0, q=0, q_served=0)
        for a in apps:
            if a['batch'] != batch: continue
            o['apps'] += 1
            o['indexed'] += a['index'] == 'indexed'
            for aid in a['apis']:
                code = bpd[a['bp']][aid]['plan_code']
                o['endpoints'] += 1
                if a['index'] == 'indexed': o['ep_indexed'] += 1
                if bpd[a['bp']][aid]['op'] in QUERY_OPS:
                    # a query: it reads documents (find, findOne, count, distinct, aggregate); updates and deletes by key are not counted
                    o['q'] += 1
                    if code == 'id' or (code.startswith('ix:') and a['index'] == 'indexed'): o['q_served'] += 1
                if code == 'w': o['writes'] += 1; continue
                o['reads'] += 1
                if code == 'id': o['id'] += 1; o['served'] += 1
                elif code.startswith('ix:'):
                    o['ix'] += 1
                    if a['index'] == 'indexed': o['served'] += 1
                else: o[code] += 1
        out[batch] = o
    return out


def stats(blueprints, apps):
    bpd = {b['id']: b for b in blueprints}
    s = dict(apps=len(apps), cats=len(blueprints))
    s['complexity'] = Counter(a['complexity'] for a in apps)
    s['index'] = Counter(a['index'] for a in apps)
    s['size'] = Counter(a['size'] for a in apps)
    ncoll = napi = 0; opc = Counter(); docs = 0
    per_cluster_docs = 0
    for a in apps:
        b = bpd[a['bp']]
        ncoll += len(a['colls']); napi += len(a['apis'])
        for c in b['colls']:
            if c['name'] in a['colls']: docs += size_docs(c['size'], a['size'])
        for x in b['apis']:
            if x['id'] in a['apis']: opc[x['op']] += 1
    onn = [a for a in apps if a.get('on')]
    s['batch'] = api_index_stats(blueprints, apps)
    s.update(collections=ncoll, endpoints=napi, ops=opc, docs=docs, on=len(onn), on_cx=Counter(a['complexity'] for a in onn),
             on_idx=sum(1 for a in onn if a['index'] == 'indexed'), on_size=Counter(a['size'] for a in onn),
             on_endpoints=sum(len(a['apis']) for a in onn))
    return s


# ---------------------------------------------------------------- markdown
def md_doc(blueprints, apps, st):
    bpd = {b['id']: b for b in blueprints}
    L = []
    w = L.append
    w('# App definitions: %d simulated apps\n' % st['apps'])
    w('Machine-readable reference for generating the simulation engine (Go app runtime, seeder and load generator). '
      'The human-friendly version is [app-definitions.html](app-definitions.html). Both files are generated by '
      '[catalog/build_app_definitions.py](catalog/build_app_definitions.py) from the blueprints in `catalog/bp_*.py`; edit those, not this file.\n')
    w('Used by the simulation engine in [engine/](engine/README.md).\n')
    w('## 0. How to read this file (instructions for Claude)\n')
    w('There are **%d category blueprints** (section 4) and a **roster of %d apps** (section 3). An app is a blueprint plus a roster row. ' % (st['cats'], st['apps']) +
      'To build app `app-NNNN`:\n')
    w('1. Find its roster row (section 3): `bp` (blueprint id), `v` (variant), `size`, `idx` and `vocab`.')
    w('2. Load the blueprint (section 4). Keep the collections and APIs whose `lvl` is in the variant\'s level set (section 1.1). The roster `c/a` column gives the expected counts.')
    w('3. Replace the values of the blueprint\'s vocab field (`vocab.coll.vocab.field`) with the roster row\'s `vocab` list (weights are kept when the count matches, otherwise uniform).')
    w('4. Seed each included collection with `docs = min(CAP[size], round(SIZE_DOCS[size] * size_multiplier))` (CAP is 200,000, or 600,000 for XL) documents using the field generators (section 1.2) and the determinism rules (section 1.4). `size_multiplier` is `main` = 1, `xN` = N.')
    w('5. Create the collection\'s indexes **only if the app\'s `index` is `indexed`**. An `unindexed` app has only the built-in `_id` index.')
    w('6. Register one HTTP route per included API (section 1.5) and run its MongoDB operation (section 1.3) with the generated parameters (section 1.2).')
    w('7. The load generator calls each API at `tps` (default **1**). Per-API tps, per-app ON/OFF and the database URL are configuration, not part of the definition. The one exception is the **default enabled set**: the roster column `on` marks the 100 apps that are switched ON by default; the other 200 start OFF. Seed and run only the ON apps unless told otherwise.\n')
    w('Every parameter generator in section 4 is already resolved: nothing needs to be inferred.\n')
    w('**This file is large (about 700 KB). Do not read it all at once.** Read sections 0 to 2 first, then look up what you need: grep the roster for `| app-0042 |`, and grep for the blueprint heading, for example the text `(kanban-board)` in backticks, then read from that heading to the next `####` heading. '
      'Section 4 lists the blueprints in the same order as the roster (blueprint number = (app number - 1) // 5 + 1). Apps 1 to 300 (blueprints 1 to 60) are batch 1; apps 301 to 600 (blueprints 61 to 120) are batch 2.\n')

    w('## 1. Conventions\n')
    w('### 1.1 Sizes and levels\n')
    w('| Size tier | Main-collection documents | Number of apps |\n|---|---|---|')
    for t in ('XS', 'S', 'M', 'L', 'XL'):
        w('| %s | %s | %d |' % (t, format(SIZE_DOCS[t], ','), st['size'][t]))
    w('')
    w('Collection size multipliers: `main` = 1, `x0.1` = a tenth, `x2` = double, and so on. The result is capped at 200,000 documents per collection (600,000 for tier XL).\n')
    w('Variants of a category (`variant` 1 to 5) pick blueprint levels. Each collection and each API has a level `lvl`:\n')
    w('| variant | complexity | includes levels |\n|---|---|---|\n| 1 | simple | 1 |\n| 2 | simple | 1, 2 |\n| 3 | simple | 1, 3 |\n| 4 | medium | 1, 2, 3, 4 |\n| 5 | medium | 1, 2, 3, 4 |\n')
    w('Simple apps have 1 to 3 collections and 4 to 7 APIs. Medium apps have 3 to 5 collections and 8 to 14 APIs. Both are verified by the build script.\n')
    w('### 1.2 Field and parameter generators\n')
    w('All generation is deterministic from a seed (`seed = hash(app id, collection, field, row number)`).\n')
    w('| Token | Meaning |\n|---|---|')
    for k, v in SIMPLE.items():
        w('| `%s` | %s |' % (k, v))
    w('| `int(a,b)` | integer from a to b |\n| `dec(a,b)` | decimal from a to b, 2 places |\n| `money(a,b)` | amount from a to b, 2 places |\n'
      '| `bool(p)` | true with probability p (default 0.5) |\n| `date(d)` | timestamp uniformly within the last d days of the anchor time |\n| `future(d)` | timestamp within the next d days after the anchor time |\n| `around(d)` | timestamp within d days either side of the anchor time (used for due dates so that some are overdue) |\n| `grp(k)` | integer group number from 1 to max(1, docs_in_this_collection / k), so about k documents share each value |\n'
      '| `enum(a:w,b:w)` | one of the values, with weights w (percent) when given, otherwise uniform |\n'
      '| `ref(coll)` | `_id` of an existing document in `coll`, picked with a Zipf distribution so a few ids are hot |\n'
      '| `arr(token,min,max)` | array of min to max values of `token` |\n| `emb(...)` | embedded document with the listed fields |')
    w('')
    w('Parameter tokens used in API specs (all resolved in section 4):\n')
    w('| Token | Meaning |\n|---|---|\n'
      '| `pick(coll)` | `_id` of an existing seeded document in `coll`: choose a row with a Zipf distribution, then compute its `_id` (section 1.6) |\n'
      '| `field(coll.f)` | a **fresh** value drawn from the generator of field `f` (for enums the app\'s vocab values; for `ref` fields an existing id). Use for low-cardinality fields and for values written by updates |\n'
      '| `existing(coll.f)` | the value that a **seeded document** holds in field `f`: pick a random row, regenerate its value (section 1.6). Used for equality lookups on high-cardinality fields (email, slug, uuid, title, name and similar), where a fresh value would never match |\n'
      '| `elem(coll.f)` | one element of the array in field `f` of a random seeded document (equality on an array field means "contains this element") |\n'
      '| `daysago(n)` | timestamp n days before the anchor time (`daysago(0)` = the anchor) |\n| `future(d)`, `int(a,b)`, `dec(a,b)`, `money(a,b)` | same as in the field generators |\n'
      '| `prefix(coll.f)` | the first 2 to 4 characters of an existing value of `f` (for anchored regex) |\n'
      '| `substr(coll.f)` | a 3 to 6 character substring of an existing value of `f` (for substring regex) |\n')
    w('A placeholder written `@name` in a filter, update, pipeline or document is replaced by the generated value. `@name?` means the clause is included in about half of the requests (omit the key when not included). '
      'Each entry in `params` ends with `@path`, `@query` or `@body`: where the value travels (URL path, query string for GET and DELETE, JSON body for POST and PUT). A trailing `?` on the generator means optional. '
      'For insert APIs the body is the generated document; a path parameter that has the name of one of the collection\'s fields (for example `{task_id}`) overrides that field in the inserted document.\n')
    w('### 1.3 Operations to MongoDB Go driver calls\n')
    w('| `op` | Driver call |\n|---|---|\n| `find` | `Find(filter, sort, skip, limit, projection)`; limit is mandatory |\n| `findOne` | `FindOne(filter)` |\n'
      '| `countDocuments` | `CountDocuments(filter)` |\n| `distinct` | `Distinct(field, filter)` |\n| `insertOne` | `InsertOne(doc)`; doc = every field of the collection generated, with the `d` overrides |\n'
      '| `insertMany` | `InsertMany(n docs)` |\n| `updateOne` | `UpdateOne(filter, update, upsert?)` |\n| `findOneAndUpdate` | `FindOneAndUpdate(filter, update, returnDocument=After, sort?)` |\n'
      '| `deleteOne` | `DeleteOne(filter)`; see the delete rule below |\n| `deleteMany` (bounded, spec key `l`) | `Find(filter, projection {_id:1}, limit l)`, then `DeleteMany({_id: {$in: ids}})`; MongoDB has no limit option on `deleteMany` |\n'
      '| `aggregate` | `Aggregate(pipeline)`, results fully read |\n| `bulkWrite` | `BulkWrite(models)`; each model is the listed op |\n'
      '| `transaction` | `session.WithTransaction(...)` running the listed steps in order |\n')
    w('Rules for all operations:\n')
    w('- Every command carries `comment = "<app-id>|<api-id>|<run-id>"` and `maxTimeMS = 5000`. Every `find` has a `limit` (the spec value).')
    w('- **Writes use existing documents:** `@id` is `pick(coll)`. **Delete rule:** `deleteOne` with filter `{_id: @id}` takes the id from the rolling pool of documents inserted into that collection by this app\'s insert APIs during the run. If the pool is empty it does nothing and returns HTTP 404 `nothing to delete`, counted as skipped (not an error), so seeded data is not drained. Time-range purge APIs (`deleteMany` with `l`) act on seeded data by design.')
    w('- Insert APIs add their new ids to that rolling pool (bounded at 1,000 ids per collection), so reads after inserts can find them.')
    w('- A `findOneAndUpdate` or `updateOne` whose filter matches nothing is a normal result, not an error.')
    w('- `transaction` and `bulkWrite` use only collections of the same app (same database). In a `transaction`, an `insertOne` into a collection that has a `ref` to a collection inserted earlier in the same transaction uses that new document\'s `_id` for the `ref`.\n')
    w('### 1.4 Determinism, pools and time (normative)\n')
    w('The seeder and the load generator must agree on these rules, because they are what lets the generator find real documents without storing millions of keys.\n')
    w('- **Hash and PRNG (exact).** `H(s)` is SHA-256 of the UTF-8 string `s`. The random source is **SplitMix64**: `state += 0x9E3779B97F4A7C15; z = state; z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9; z = (z ^ (z >> 27)) * 0x94D049BB133111EB; return z ^ (z >> 31)` with 64-bit wraparound. `Intn(n) = next() % n`, `Float() = (next() >> 11) / 2^53`, `Range(a, b) = a + Intn(b - a + 1)`.')
    w('- **Rows.** Collection `coll` of app `A` has `N = docs(A, coll)` seeded documents numbered 0 to N-1. Document `row` has `_id = ObjectID(H("A|coll|row")[:12])` (row as a decimal string).')
    w('- **Field values.** The value of field `f` of document `row` is generated by a SplitMix64 seeded with the first 8 bytes (big-endian) of `H("A|coll|f|row")`. Re-computing it later gives the same value, which is how `existing()`, `pick()`, `prefix()` and `substr()` find real data. The exact order in which each generator consumes random numbers is defined by the reference code, `engine/internal/gen/gen.go`; `catalog/refimpl.py` implements the same rules and `catalog/crosscheck_go.py` checks that both produce identical documents.')
    w('- **Zipf.** Zipf picks use exponent 1.0 over the rows of the target collection: row index `i` (0-based) has weight `1/(i+1)`.')
    w('- **Pools (cardinality of generated values).** Built with the same SplitMix64 (syllable words, seeds 1 to 6). `word` 500 values, `name` 200 first names x 200 last names, `city` 100 values, `place` the first 15 of `city`, `country` 60, `company` 100 x 60 combinations. `email`, `slug`, `url` embed the row number so they are unique. `uuid` is 128 random bits in hex. These sizes decide how selective equality filters are; keep them.')
    w('- **Anchor time.** All dates are generated relative to one anchor timestamp stored in the seed manifest, and `daysago(n)` is relative to that anchor, not to the wall clock. A run days after seeding therefore sees the same selectivity. Documents inserted during a run get generated timestamps in the same way.')
    w('- **Insert rows.** Inserted documents use row numbers N, N+1, ... (any counter that does not collide with seeded rows).')
    w('- **Self-references.** A `ref` to the same collection (for example `employees.manager_id`) needs no ordering: ids are computed, not looked up.\n')
    w('### 1.5 HTTP mapping\n')
    w('Each API is served at `<method> /apps/<app-id><path>`, for example `GET /apps/app-0007/boards/{board_id}/cards`. '
      'Response: HTTP 200 with JSON `{ok:true, n:<documents returned or affected>}` plus the documents for reads (at most the `limit`). '
      'Errors: 400 for a bad parameter, 503 `app disabled` when the app is switched OFF, 504 on `maxTimeMS`, 500 for other database errors.\n')
    w('### 1.6 Expected query plans (used to check the index split: 34% of batch 1 and 70% of batch 2 are indexed, 60% or more of all read queries use an index)\n')
    w('Each API in section 4 carries a `plan` code, the expected `explain` result:\n')
    w('| `plan` | Indexed app | Unindexed app |\n|---|---|---|\n| `ix:<keys>` | index scan on that index (`-` prefix = descending) | collection scan |\n'
      '| `id` | built-in `_id` index | built-in `_id` index |\n| `substr` | collection scan (case-insensitive substring regex cannot use an index) | collection scan |\n'
      '| `scan` | reads the whole collection (aggregation or distinct with no leading filter) | same |\n| `none` | no index needed (unfiltered read with a limit) | same |\n'
      '| `w` | write: also maintains the secondary indexes | write: only the `_id` index |\n')
    w('Use these to check the split: in every `indexed` app each `ix:` API must show an index scan, and in every `unindexed` app a collection scan.\n')

    w('## 2. Summary\n')
    w('| Item | Value |\n|---|---|')
    w('| Apps | %d |' % st['apps'])
    w('| Categories | %d |' % st['cats'])
    w('| Collections (all apps) | %d (average %.2f per app) |' % (st['collections'], st['collections'] / st['apps']))
    w('| Endpoints (all apps) | %d (average %.2f per app) |' % (st['endpoints'], st['endpoints'] / st['apps']))
    w('| Complexity | simple %d, medium %d |' % (st['complexity']['simple'], st['complexity']['medium']))
    w('| Index profile | indexed %d, unindexed %d |' % (st['index']['indexed'], st['index']['unindexed']))
    w('| Size tier | XS %d, S %d, M %d, L %d, XL %d |' % tuple(st['size'][t] for t in ('XS', 'S', 'M', 'L', 'XL')))
    for bn, o in st['batch'].items():
        w('| Batch %d (apps %d) | %d indexed (%.0f%%), %d unindexed. %d endpoints, %d of them (%.0f%%) in indexed apps: %d writes, %d reads. Reads served by an index: %d of %d (%.0f%%) = %d on `_id` + %d on a secondary index in an indexed app; collection scans: %d unfiltered or substring or aggregate, %d with a filter an unindexed app cannot serve |' % (
            bn, o['apps'], o['indexed'], 100 * o['indexed'] / o['apps'], o['apps'] - o['indexed'], o['endpoints'], o['ep_indexed'], 100 * o['ep_indexed'] / o['endpoints'], o['writes'], o['reads'], o['served'], o['reads'],
            100 * o['served'] / o['reads'], o['id'], o['served'] - o['id'], o['scan'] + o['substr'] + o['none'] + o['unc'], o['ix'] - (o['served'] - o['id'])))
    rd_all = sum(o['q'] for o in st['batch'].values()); sv_all = sum(o['q_served'] for o in st['batch'].values())
    w('| **Queries served by an index (find, findOne, count, distinct, aggregate; all %d apps)** | **%d of %d (%.1f%%)**, target at least 60%%. Every API has the same default rate (1 request per second), so this is also the share of the read traffic |' % (st['apps'], sv_all, rd_all, 100 * sv_all / rd_all))
    w('| Enabled by default | %d apps (%d simple, %d medium; %d indexed; sizes %s) |' % (st['on'], st['on_cx']['simple'], st['on_cx']['medium'], st['on_idx'], ', '.join('%s %d' % (t, st['on_size'][t]) for t in ('XS', 'S', 'M', 'L', 'XL'))))
    w('| Seeded documents (all apps) | %s (average %s per app) |' % (format(st['docs'], ','), format(st['docs'] // st['apps'], ',')))
    tot = sum(st['ops'].values())
    w('| Operation mix (endpoints) | ' + ', '.join('%s %d (%.0f%%)' % (k, v, v * 100 / tot) for k, v in st['ops'].most_common()) + ' |')
    w('')
    w('## 3. Roster of %d apps\n' % st['apps'])
    w('Columns: `app` id (database name is `app_NNNN`, same number), `bp` blueprint, `v` variant (selects the included levels, see 1.1), complexity (`S` simple, `M` medium), size tier, '
      'index profile (`idx` indexed, `no` unindexed), `on` = enabled by default (`Y` or `-`), `c/a` number of collections / APIs after level filtering (use it as a check), `docs` total seeded documents, '
      '`vocab` (values for the blueprint\'s vocab field).\n')
    w('| app | name | bp | v | cx | size | idx | on | c/a | docs | vocab |\n|---|---|---|---|---|---|---|---|---|---|---|')
    for a in apps:
        b_ = bpd[a['bp']]
        docs_ = sum(size_docs(c['size'], a['size']) for c in b_['colls'] if c['name'] in a['colls'])
        w('| %s | %s | %s | %d | %s | %s | %s | %s | %d/%d | %d | `%s` |' % (
            a['id'], a['name'], a['bp'], a['variant'], 'S' if a['complexity'] == 'simple' else 'M', a['size'],
            'idx' if a['index'] == 'indexed' else 'no', 'Y' if a['on'] else '-', len(a['colls']), len(a['apis']), docs_, ','.join(a['vocab'])))
    w('')
    w('## 4. Category blueprints (%d)\n' % st['cats'])
    groups = []
    for b in blueprints:
        if b['group'] not in groups: groups.append(b['group'])
    for g in groups:
        w('### Group: %s\n' % g)
        for b in [x for x in blueprints if x['group'] == g]:
            w('#### %s (`%s`)\n' % (b['title'], b['id']))
            w(b['desc'] + '\n')
            w('Vocab field: `%s.%s`. Apps: %s.\n' % (b['vocab']['coll'], b['vocab']['field'], ', '.join('%s (%s)' % (a['id'], a['name']) for a in apps if a['bp'] == b['id'])))
            w('**Collections**\n')
            for c in b['colls']:
                w('- `%s` lvl %d, size `%s`' % (c['name'], c['lvl'], c['size']))
                w('  - fields: ' + ', '.join('`%s: %s`' % (f['name'], f['gen']) for f in c['fields']))
                w('  - indexes (indexed apps only): ' + (', '.join('`{%s}`' % ', '.join('%s: %s' % (k.lstrip('-'), -1 if k.startswith('-') else 1) for k in i.split(',')) for i in c['idx']) or 'none'))
            w('')
            w('**APIs** (one JSON object per line; `lvl` = blueprint level)\n')
            w('```json')
            for a in b['apis']:
                o = dict(id=a['id'], lvl=a['lvl'], method=a['method'], path=a['path'], op=a['op'], coll=a['coll'], cost=a['cost'])
                for k, v in a['spec'].items(): o[k] = v
                o['params'] = {p['name']: p['gen'] + ('?' if p['optional'] else '') + ' @' + p['where'] for p in a['params']}
                o['plan'] = a['plan_code']
                w(json.dumps(o, ensure_ascii=False, separators=(',', ':')))
            w('```\n')
    w('## 5. Build checks\n')
    w('The build script verified: %d apps, %d categories, exactly %d indexed apps (102 in batch 1, 210 in batch 2), size-tier counts above,' % (st['apps'], st['cats'], st['index']['indexed']) + ' 1 to 5 collections per app, API counts per complexity, '
      'at least one read and one write API per app, unique routes per app, all `ref` targets and `$lookup` sources present in every app that includes them, no banned operators (`$search`, `$searchMeta`, `$vectorSearch`, `$text`), '
      'allowed aggregation stages only, and no literal vocab values inside queries.\n')
    if WARNS:
        w('Index-coverage notes (filtered reads with no covering blueprint index): %d.\n' % len(WARNS))
    return '\n'.join(L) + '\n'


# ---------------------------------------------------------------- html
def html_doc(blueprints, apps, st):
    data = dict(blueprints=blueprints, apps=apps, sizeDocs=SIZE_DOCS, docCap=DOC_CAP,
                stats=dict(apps=st['apps'], cats=st['cats'], collections=st['collections'], endpoints=st['endpoints'], docs=st['docs'],
                           complexity=st['complexity'], index=st['index'], size=st['size'], ops=st['ops'], on=st['on'], on_endpoints=st['on_endpoints'],
                           queries=sum(o['q'] for o in st['batch'].values()), queries_indexed=sum(o['q_served'] for o in st['batch'].values())))
    tpl = open(os.path.join(HERE, 'app_definitions_template.html'), encoding='utf-8').read()
    return tpl.replace('/*__DATA__*/null', json.dumps(data, ensure_ascii=False, separators=(',', ':')).replace('</', '<\\/'))


def json_doc(blueprints, apps):
    """Machine-readable definitions for the Go engine and seeder (loaded by engine/internal/defs)."""
    out = dict(version=1, sizeDocs=SIZE_DOCS, docCap=DOC_CAP, anchorDefault='2026-12-01T00:00:00Z', blueprints=[], apps=[])
    for b in blueprints:
        out['blueprints'].append(dict(
            id=b['id'], group=b['group'], title=b['title'], vocab=b['vocab'],
            colls=[dict(name=c['name'], size=c['size'], lvl=c['lvl'], idx=c['idx'], fields=[dict(name=f['name'], gen=f['gen']) for f in c['fields']]) for c in b['colls']],
            apis=[dict(id=a['id'], lvl=a['lvl'], method=a['method'], path=a['path'], op=a['op'], coll=a['coll'], cost=a['cost'], spec=a['spec'],
                       params=[dict(name=p['name'], gen=p['gen'], where=p['where'], optional=p['optional']) for p in a['params']], plan=a['plan_code']) for a in b['apis']]))
    for a in apps:
        out['apps'].append(dict(id=a['id'], db=a['db'], batch=a['batch'], bp=a['bp'], variant=a['variant'], name=a['name'], complexity=a['complexity'], size=a['size'],
                                index=a['index'], on=a['on'], vocab=a['vocab'], colls=a['colls'], apis=a['apis'],
                                docs={c['name']: size_docs(c['size'], a['size']) for b_ in blueprints if b_['id'] == a['bp'] for c in b_['colls'] if c['name'] in a['colls']}))
    return json.dumps(out, ensure_ascii=False, separators=(',', ':'))


def main():
    blueprints, apps = build()
    if len(blueprints) != 2 * N_BP1: err('expected %d blueprints, got %d' % (2 * N_BP1, len(blueprints)))
    if sum(1 for a in apps if a['on']) != DEFAULT_ON_COUNT: err('default-on apps != %d' % DEFAULT_ON_COUNT)
    if sum(1 for a in apps if a['size'] == 'XL') != 10: err('XL apps != 10')
    st = stats(blueprints, apps)
    if st['index']['indexed'] != 312: err('indexed apps = %d (expected 102 + 210)' % st['index']['indexed'])
    if st['batch'][1]['indexed'] != 102: err('batch 1 indexed apps = %d (expected 102 of 300)' % st['batch'][1]['indexed'])
    rd = sum(o['q'] for o in st['batch'].values()); sv = sum(o['q_served'] for o in st['batch'].values())
    if sv < MIN_INDEXED_READ_SHARE * rd: err('reads served by an index: %d of %d (%.1f%%), expected at least 60%%' % (sv, rd, 100 * sv / rd))
    if st['batch'][2]['indexed'] != 210: err('batch 2 indexed apps = %d (expected 210 of 300)' % st['batch'][2]['indexed'])
    if st['complexity']['simple'] != 360: err('simple apps = %d' % st['complexity']['simple'])
    print('apps', len(apps), 'bps', len(blueprints), dict(st['complexity']), dict(st['index']), dict(st['size']), 'on', st['on'], dict(st['on_size']), 'on endpoints', st['on_endpoints'])
    print('collections', st['collections'], 'endpoints', st['endpoints'], 'docs', st['docs'], dict(st['ops']))
    for bn, o in st['batch'].items(): print('batch', bn, {k: v for k, v in o.items()}, 'reads served by an index %.1f%%' % (100 * o['served'] / max(1, o['reads'])))
    for w in WARNS: print('WARN', w)
    for e in ERRORS: print('ERROR', e)
    if ERRORS:
        print(len(ERRORS), 'errors; not writing outputs'); sys.exit(1)
    open(os.path.join(OUT, 'app-definitions.md'), 'w', encoding='utf-8').write(md_doc(blueprints, apps, st))
    tpl = os.path.join(HERE, 'app_definitions_template.html')
    if os.path.exists(tpl):
        open(os.path.join(OUT, 'app-definitions.html'), 'w', encoding='utf-8').write(html_doc(blueprints, apps, st))
    open(os.path.join(OUT, 'app-definitions.json'), 'w', encoding='utf-8').write(json_doc(blueprints, apps))
    print('written')


if __name__ == '__main__':
    main()
