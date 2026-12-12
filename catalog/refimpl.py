"""Reference implementation (Python) of the semantics described in app-definitions.md.

It is the executable form of the spec: deterministic field generators, parameter
generators, and execution of every API operation on a pymongo-compatible collection.
The Go engine should reproduce these semantics. validate_definitions.py runs it
against mongomock.
"""
import hashlib, math, re
from datetime import datetime, timedelta, timezone

from bson import ObjectId

EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)
ANCHOR = datetime(2026, 12, 1, tzinfo=timezone.utc)   # seed time; 'now' for parameter tokens
ANCHOR_MS = (ANCHOR - EPOCH) // timedelta(milliseconds=1)
DAY = timedelta(days=1)
M64 = (1 << 64) - 1


def to_dt(ms):
    return EPOCH + timedelta(milliseconds=ms)


def to_ms(dt):
    return (dt - EPOCH) // timedelta(milliseconds=1)


def _h(*parts):
    return hashlib.sha256('|'.join(map(str, parts)).encode()).digest()


def seed(*parts):
    return int.from_bytes(_h(*parts)[:8], 'big')


class SM:
    """SplitMix64, identical to engine/internal/gen/prng.go."""
    def __init__(self, s):
        self.s = s & M64

    def next(self):
        self.s = (self.s + 0x9E3779B97F4A7C15) & M64
        z = self.s
        z = ((z ^ (z >> 30)) * 0xBF58476D1CE4E5B9) & M64
        z = ((z ^ (z >> 27)) * 0x94D049BB133111EB) & M64
        return z ^ (z >> 31)

    def intn(self, n): return self.next() % n
    def float(self): return (self.next() >> 11) * (1.0 / 9007199254740992.0)
    def range(self, a, b): return a + self.intn(b - a + 1)
    # random.Random-style helpers used by the run-time parameter code
    def random(self): return self.float()
    def randrange(self, n): return self.intn(n)
    def randint(self, a, b): return self.range(a, b)
    def uniform(self, a, b): return a + self.float() * (b - a)
    def choice(self, seq): return seq[self.intn(len(seq))]
    def getrandbits(self, k): return self.next() >> (64 - k) if k <= 64 else (self.next() << 64 | self.next()) >> (128 - k)


def rng(*key):
    return SM(seed(*key))


def oid(app, coll, row):
    return ObjectId(_h(app, coll, row)[:12])


# ---- pools (sizes are part of the spec: they set the cardinality of generated values)
def _make_words(n, sd):
    r = SM(sd)
    cons, vow = 'bcdfghjklmnprstvwz', 'aeiou'
    out = set()
    while len(out) < n:
        syl = 2 + r.intn(2)
        w = ''
        for _ in range(syl):
            w += cons[r.intn(len(cons))]
            w += vow[r.intn(len(vow))]
        out.add(w)
    return sorted(out)


WORDS = _make_words(500, 1)
FIRST = [w.capitalize() for w in _make_words(200, 2)]
LAST = [w.capitalize() for w in _make_words(200, 3)]
CITIES = [w.capitalize() for w in _make_words(100, 4)]
COUNTRIES = [w.capitalize() + 'land' for w in _make_words(60, 5)]
CO_A = [w.capitalize() for w in _make_words(100, 6)]
CO_B = ['Labs', 'Systems', 'Group', 'Works', 'Partners', 'Foods', 'Media', 'Logistics', 'Health', 'Studio'] * 6
DOMAINS = ['example.com', 'mail.test', 'corp.example', 'demo.example', 'school.example']

HIGH_CARD = {'uuid', 'slug', 'url', 'email', 'title', 'text', 'para', 'phone', 'ip', 'name', 'company'}


def split_top(s):
    out, d, cur = [], 0, ''
    for ch in s:
        if ch == '(': d += 1
        elif ch == ')': d -= 1
        if ch == ',' and d == 0:
            out.append(cur.strip()); cur = ''
        else:
            cur += ch
    if cur.strip(): out.append(cur.strip())
    return out


def tok_parts(tok):
    m = re.match(r'^(\w+)(?:\((.*)\))?$', tok, re.S)
    return m.group(1), (split_top(m.group(2)) if m.group(2) is not None else [])


_zipf_cache = {}


def zipf_index(r, n):
    if n <= 1: return 0
    cdf = _zipf_cache.get(n)
    if cdf is None:
        total = 0.0
        for i in range(n): total += 1.0 / (i + 1)
        cdf = []
        acc = 0.0
        for i in range(n):
            acc += (1.0 / (i + 1)) / total
            cdf.append(acc)
        _zipf_cache[n] = cdf
    u = r.float()
    lo, hi = 0, n - 1
    while lo < hi:
        mid = (lo + hi) // 2
        if cdf[mid] < u: lo = mid + 1
        else: hi = mid
    return lo


class Ctx:
    """Per-app generation context: row counts per collection, vocab override."""
    def __init__(self, app_id, counts, vocab_coll=None, vocab_field=None, vocab=None):
        self.app, self.counts = app_id, counts
        self.vc, self.vf, self.vocab = vocab_coll, vocab_field, vocab


def round2(x):
    return math.floor(x * 100 + 0.5) / 100


def _words(r, n):
    return ' '.join(WORDS[r.intn(len(WORDS))] for _ in range(n))


def gen_value(tok, r, ctx, coll, field, row):
    fn, a = tok_parts(tok)
    if fn == 'word': return WORDS[r.intn(len(WORDS))]
    if fn == 'name':
        f = FIRST[r.intn(len(FIRST))]
        return f + ' ' + LAST[r.intn(len(LAST))]
    if fn == 'city': return CITIES[r.intn(len(CITIES))]
    if fn == 'place': return CITIES[r.intn(15)]
    if fn == 'country': return COUNTRIES[r.intn(len(COUNTRIES))]
    if fn == 'company':
        x = CO_A[r.intn(len(CO_A))]
        return x + ' ' + CO_B[r.intn(len(CO_B))]
    if fn == 'email':
        f = FIRST[r.intn(len(FIRST))]
        l = LAST[r.intn(len(LAST))]
        d = DOMAINS[r.intn(len(DOMAINS))]
        return '%s.%s%d@%s' % (f.lower(), l.lower(), row, d)
    if fn == 'phone': return '+1%010d' % (r.next() % 10000000000)
    if fn == 'url':
        x = WORDS[r.intn(len(WORDS))]
        y = WORDS[r.intn(len(WORDS))]
        return 'https://%s.example/%s/%d' % (x, y, row)
    if fn == 'slug':
        x = WORDS[r.intn(len(WORDS))]
        y = WORDS[r.intn(len(WORDS))]
        return '%s-%s-%d' % (x, y, row)
    if fn == 'uuid':
        x = r.next()
        y = r.next()
        return '%016x%016x' % (x, y)
    if fn == 'ip': return '.'.join(str(1 + r.intn(254)) for _ in range(4))
    if fn == 'title': return _words(r, 3 + r.intn(6))
    if fn == 'text': return _words(r, 10 + r.intn(21))
    if fn == 'para': return _words(r, 40 + r.intn(61))
    if fn == 'color': return '#%06x' % (r.next() % (1 << 24))
    if fn == 'int': return r.range(int(float(a[0])), int(float(a[1])))
    if fn in ('dec', 'money'): return round2(float(a[0]) + r.float() * (float(a[1]) - float(a[0])))
    if fn == 'bool': return r.float() < float(a[0] if a else .5)
    if fn == 'date': return to_dt(ANCHOR_MS - int(r.float() * float(a[0]) * 86400000))
    if fn == 'future': return to_dt(ANCHOR_MS + int(r.float() * float(a[0]) * 86400000))
    if fn == 'around': return to_dt(ANCHOR_MS + int((r.float() * 2 - 1) * float(a[0]) * 86400000))
    if fn == 'grp': return 1 + r.intn(max(1, ctx.counts[coll] // int(a[0])))
    if fn == 'enum':
        vals = [x.split(':') for x in a]
        names = [v[0] for v in vals]
        weights = [float(v[1]) for v in vals] if all(len(v) == 2 for v in vals) else None
        if ctx and coll == ctx.vc and field == ctx.vf and ctx.vocab:
            if len(ctx.vocab) == len(vals) and weights is not None:
                names = list(ctx.vocab)
            else:
                names, weights = list(ctx.vocab), None
        if weights is None: return names[r.intn(len(names))]
        u = r.float() * sum(weights)
        acc = 0.0
        for nme, w in zip(names, weights):
            acc += w
            if u < acc: return nme
        return names[-1]
    if fn == 'ref': return oid(ctx.app, a[0], zipf_index(r, max(1, ctx.counts[a[0]])))
    if fn == 'arr':
        k = r.range(int(a[1]), int(a[2]))
        return [gen_value(a[0], r, ctx, coll, field, row) for _ in range(k)]
    raise ValueError(tok)


def field_value(ctx, coll, fld, row):
    """Deterministic value of field `fld` (dict name/gen) for document number `row`."""
    return gen_value(fld['gen'], rng(ctx.app, coll, fld['name'], row), ctx, coll, fld['name'], row)


def make_doc(ctx, coll, fields, row):
    d = {'_id': oid(ctx.app, coll, row)}
    for f in fields:
        d[f['name']] = field_value(ctx, coll, f, row)
    return d


# ---- parameter tokens
def param_value(tok, ctx, fields_by_coll, r):
    """Generate a parameter value. `r` is the run-time random source."""
    fn, a = tok_parts(tok)
    if fn == 'pick':
        n = ctx.counts[a[0]]
        return oid(ctx.app, a[0], zipf_index(r, n))
    if fn == 'field':
        c, f = a[0].split('.')
        fld = next(x for x in fields_by_coll[c] if x['name'] == f)
        return gen_value(fld['gen'], r, ctx, c, f, r.randrange(10 ** 6))
    if fn == 'existing':
        c, f = a[0].split('.')
        fld = next(x for x in fields_by_coll[c] if x['name'] == f)
        row = r.randrange(ctx.counts[c])
        return field_value(ctx, c, fld, row)
    if fn == 'elem':
        c, f = a[0].split('.')
        fld = next(x for x in fields_by_coll[c] if x['name'] == f)
        row = r.randrange(ctx.counts[c])
        v = field_value(ctx, c, fld, row)
        return r.choice(v) if v else r.choice(WORDS)
    if fn == 'daysago': return ANCHOR - timedelta(days=float(a[0]))
    if fn == 'future': return ANCHOR + timedelta(days=float(a[0]))
    if fn == 'int': return r.randint(int(float(a[0])), int(float(a[1])))
    if fn in ('dec', 'money'): return round(r.uniform(float(a[0]), float(a[1])), 2)
    if fn in ('prefix', 'substr'):
        c, f = a[0].split('.')
        fld = next(x for x in fields_by_coll[c] if x['name'] == f)
        v = str(field_value(ctx, c, fld, r.randrange(ctx.counts[c])))
        if fn == 'prefix': return re.escape(v[:r.randint(2, 4)])
        k = r.randint(3, 6)
        i = r.randrange(max(1, len(v) - k + 1))
        return re.escape(v[i:i + k])
    raise ValueError(tok)


def subst(spec, vals, optional_keep):
    """Replace '@name' placeholders. Optional '@name?' dict entries are dropped when not kept."""
    if isinstance(spec, dict):
        out = {}
        for k, v in spec.items():
            if isinstance(v, str) and re.fullmatch(r'@\w+\?', v) and not optional_keep(v[1:-1]):
                continue
            out[k] = subst(v, vals, optional_keep)
        return out
    if isinstance(spec, list):
        return [subst(x, vals, optional_keep) for x in spec]
    if isinstance(spec, str):
        m = re.fullmatch(r'@(\w+)\??', spec)
        if m: return vals[m.group(1)]
        if '@' in spec:
            return re.sub(r'@(\w+)', lambda mm: str(vals[mm.group(1)]), spec)
    return spec


def run_api(api, params, coll_of, ctx, fields_by_coll, r):
    """Execute one API. `params` = resolved list of dict(name, gen, where, optional).
    Returns (kind, n) where n = documents returned / matched."""
    vals = {p['name']: param_value(p['gen'], ctx, fields_by_coll, r) for p in params}
    keep = {p['name']: (r.random() < .5) for p in params if p['optional']}
    opt = lambda n: keep.get(n, True)
    op, c = api['op'], coll_of(api['coll'])
    if op in ('find', 'findOne', 'countDocuments'):
        flt = subst(api.get('f') or {}, vals, opt)
        if op == 'find':
            cur = c.find(flt)
            if api.get('s'): cur = cur.sort(list(api['s'].items()))
            return 'read', len(list(cur.limit(api['l'])))
        if op == 'findOne': return 'read', 1 if c.find_one(flt) else 0
        return 'read', c.count_documents(flt)
    if op == 'distinct':
        return 'read', len(c.distinct(api['field'], subst(api.get('f') or {}, vals, opt)))
    if op == 'aggregate':
        pipe = subst(api['pipe'], vals, opt)
        return 'read', len(list(c.aggregate(pipe)))
    if op == 'insertOne':
        row = ctx.counts[api['coll']] + r.randrange(10 ** 6)
        d = make_doc(ctx, api['coll'], fields_by_coll[api['coll']], row)
        for p in params:
            if p['where'] == 'path' and p['name'] in d: d[p['name']] = vals[p['name']]
        d.update(subst(api.get('d') or {}, vals, opt))
        c.insert_one(d); return 'write', 1
    if op == 'insertMany':
        base = ctx.counts[api['coll']] + r.randrange(10 ** 6)
        docs = [make_doc(ctx, api['coll'], fields_by_coll[api['coll']], base + i) for i in range(api['n'])]
        c.insert_many(docs); return 'write', len(docs)
    if op in ('updateOne', 'findOneAndUpdate'):
        flt = subst(api['f'], vals, opt); upd = subst(api['u'], vals, opt)
        if op == 'updateOne':
            res = c.update_one(flt, upd, upsert=bool(api.get('upsert')))
            return 'write', res.matched_count
        d = c.find_one_and_update(flt, upd, sort=list(api['s'].items()) if api.get('s') else None)
        return 'write', 1 if d else 0
    if op == 'deleteOne':
        return 'write', c.delete_one(subst(api['f'], vals, opt)).deleted_count
    if op == 'deleteMany':
        return 'write', c.delete_many(subst(api['f'], vals, opt)).deleted_count
    if op == 'bulkWrite':
        from pymongo import UpdateOne
        models = [UpdateOne(subst(o['f'], vals, opt), subst(o['u'], vals, opt)) for o in api['ops']]
        res = c.bulk_write(models)
        return 'write', res.matched_count
    if op == 'transaction':
        n = 0
        for st in api['steps']:
            cc = coll_of(st['coll'])
            if st['op'] == 'insertOne':
                row = ctx.counts[st['coll']] + r.randrange(10 ** 6)
                cc.insert_one(make_doc(ctx, st['coll'], fields_by_coll[st['coll']], row)); n += 1
            elif st['op'] == 'updateOne':
                n += cc.update_one(subst(st['f'], vals, opt), subst(st['u'], vals, opt)).matched_count
        return 'write', n
    raise ValueError(op)
