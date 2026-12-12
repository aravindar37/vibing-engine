"""Compact DSL used to author the 60 category blueprints.

A blueprint describes one app category: its collections (with field generators and
indexes) and its API endpoints (each with the MongoDB operation it runs).
build_app_definitions.py expands the blueprints into 300 apps.

Placeholders inside query specs are written '@name'. A trailing '?' ('@name?')
means the clause is included in about half of the requests.
Level (lvl) controls which apps get a collection or an API:
    1 core (every app)            2 extra for simple variant B
    3 extra for simple variant C  4 medium apps only
"""

BP = []


def C(name, size, lvl, fields, idx=()):
    """Collection: name, size ('main', 'x5', 'x0.1' ...), level, field spec string, index strings."""
    return dict(name=name, size=size, lvl=lvl, fields=fields, idx=list(idx))


def _api(id, lvl, op, method, path, coll, **kw):
    d = dict(id=id, lvl=lvl, op=op, method=method, path=path, coll=coll)
    d.update(kw)
    return d


def get(id, lvl, path, coll, key='_id', proj=None):
    ph = 'id' if key == '_id' else key
    return _api(id, lvl, 'findOne', 'GET', path, coll, f={key: '@' + ph}, proj=proj, cost='light')


def lst(id, lvl, path, coll, f=None, s=None, l=20, sk=None, p=None, c='light', proj=None):
    return _api(id, lvl, 'find', 'GET', path, coll, f=f or {}, s=s, l=l, sk=sk, p=p or {}, cost=c, proj=proj)


def cnt(id, lvl, path, coll, f=None, p=None, c='light'):
    return _api(id, lvl, 'countDocuments', 'GET', path, coll, f=f or {}, p=p or {}, cost=c)


def dst(id, lvl, path, coll, field, f=None, p=None, c='medium'):
    return _api(id, lvl, 'distinct', 'GET', path, coll, field=field, f=f or {}, p=p or {}, cost=c)


def rx(id, lvl, path, coll, field, mode='prefix', s=None, l=20, f=None):
    """Search-like filter. mode 'prefix' = anchored regex (can use an index),
    'substr' = case-insensitive substring regex (always a collection scan)."""
    filt = dict(f or {})
    if mode == 'prefix':
        filt[field] = {'$regex': '^@q'}
    else:
        filt[field] = {'$regex': '@q', '$options': 'i'}
    return _api(id, lvl, 'find', 'GET', path, coll, f=filt, s=s, l=l, sk=None,
                p={'q': ('prefix(%s.%s)' if mode == 'prefix' else 'substr(%s.%s)') % (coll, field)},
                cost='light' if mode == 'prefix' else 'medium', regex=mode)


def ins(id, lvl, path, coll, d=None):
    return _api(id, lvl, 'insertOne', 'POST', path, coll, d=d or {}, cost='light')


def insm(id, lvl, path, coll, n=10, d=None):
    return _api(id, lvl, 'insertMany', 'POST', path, coll, n=n, d=d or {}, cost='light')


def upd(id, lvl, path, coll, f, u, p=None, m='PUT'):
    return _api(id, lvl, 'updateOne', m, path, coll, f=f, u=u, p=p or {}, cost='light')


def ups(id, lvl, path, coll, f, u, p=None):
    return _api(id, lvl, 'updateOne', 'PUT', path, coll, f=f, u=u, p=p or {}, upsert=True, cost='light')


def fau(id, lvl, path, coll, f, u, s=None, p=None):
    return _api(id, lvl, 'findOneAndUpdate', 'POST', path, coll, f=f, u=u, s=s, p=p or {}, cost='light')


def dele(id, lvl, path, coll, f=None, p=None):
    return _api(id, lvl, 'deleteOne', 'DELETE', path, coll, f=f or {'_id': '@id'}, p=p or {}, cost='light')


def deld(id, lvl, path, coll, f, p=None, l=20):
    """Bounded delete: finds up to l matching _ids, then deletes them with deleteMany({_id: {$in: ids}})."""
    return _api(id, lvl, 'deleteMany', 'DELETE', path, coll, f=f, l=l, p=p or {}, cost='medium')


def agg(id, lvl, path, coll, pipe, p=None, c='medium'):
    return _api(id, lvl, 'aggregate', 'GET', path, coll, pipe=pipe, p=p or {}, cost=c)


def blk(id, lvl, path, coll, ops, p=None):
    """bulkWrite: ops is a list of dicts like {'op':'updateOne','f':{...},'u':{...}}"""
    return _api(id, lvl, 'bulkWrite', 'POST', path, coll, ops=ops, p=p or {}, cost='medium')


def txn(id, lvl, path, coll, steps, p=None):
    """Multi-document transaction. steps: list of dicts {'op','coll','f','u','d'}"""
    return _api(id, lvl, 'transaction', 'POST', path, coll, steps=steps, p=p or {}, cost='medium')


def bp(id, group, title, desc, colls, apis, vocab, names):
    """vocab = (collection, field, [5 comma-separated value lists]); names = [(name, tagline)] x 5."""
    assert len(names) == 5, id
    assert len(vocab[2]) == 5, id
    BP.append(dict(id=id, group=group, title=title, desc=desc, colls=colls, apis=apis, vocab=vocab, names=names))
