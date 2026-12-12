package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"simengine/internal/gen"
	"simengine/internal/model"
	"simengine/internal/secondary"
)

var errNothingToDelete = errors.New("nothing to delete")

type result struct {
	n    int
	docs []string
}

func asDoc(v any) bson.D {
	if d, ok := v.(bson.D); ok {
		return d
	}
	return bson.D{}
}

func setField(d bson.D, key string, v any) {
	for i := range d {
		if d[i].Key == key {
			d[i].Value = v
			return
		}
	}
}

func hasField(d bson.D, key string) bool {
	for i := range d {
		if d[i].Key == key {
			return true
		}
	}
	return false
}

// readColl is the collection handle that the reads of an endpoint use: the client's default, or, for an app in scope
// "ops", the handle with the secondary read preference when the endpoint tolerates stale data.
func (ar *AppRT) readColl(api *model.API) *mongo.Collection {
	if ar.scope == secondary.ScopeOps && ar.secOK[api.ID] {
		return ar.secColl[api.Coll]
	}
	return ar.db.Collection(api.Coll)
}

// primaryColl is a collection handle that reads from the primary whatever the client's read preference is.
func (ar *AppRT) primaryColl(name string) *mongo.Collection {
	if c, ok := ar.priColl[name]; ok {
		return c
	}
	return ar.db.Collection(name)
}

// exec runs one API with the app's own client. Every command carries comment = "app|api|run" and a 5 s maxTimeMS.
func (h *Host) exec(ctx context.Context, ar *AppRT, api *model.API, vals map[string]any, r *gen.SplitMix64) (result, error) {
	db := ar.db
	if db == nil {
		return result{}, errors.New("app has no open pool")
	}
	maxT := time.Duration(h.Cfg.Pool.MaxTimeMS) * time.Millisecond
	comment := ar.App.ID + "|" + api.ID + "|" + h.RunID()
	coll := ar.readColl(api)
	flt := func() bson.D { return asDoc(model.Subst(api.F, vals)) }
	keep := h.Cfg.Pool.ResultLimit
	var res result

	collect := func(cur *mongo.Cursor) error {
		defer cur.Close(ctx)
		for cur.Next(ctx) {
			res.n++
			if len(res.docs) < keep {
				res.docs = append(res.docs, cur.Current.String())
			}
		}
		return cur.Err()
	}

	switch api.Op {
	case "find":
		o := options.Find().SetLimit(int64(api.Limit)).SetMaxTime(maxT).SetComment(comment)
		if len(api.S) > 0 {
			o.SetSort(api.S)
		}
		cur, err := coll.Find(ctx, flt(), o)
		if err != nil {
			return res, err
		}
		return res, collect(cur)

	case "findOne":
		var raw bson.Raw
		err := coll.FindOne(ctx, flt(), options.FindOne().SetMaxTime(maxT).SetComment(comment)).Decode(&raw)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return res, nil
		}
		if err == nil {
			res.n = 1
			res.docs = []string{raw.String()}
		}
		return res, err

	case "countDocuments":
		n, err := coll.CountDocuments(ctx, flt(), options.Count().SetMaxTime(maxT).SetComment(comment))
		res.n = int(n)
		return res, err

	case "distinct":
		v, err := coll.Distinct(ctx, api.Field, flt(), options.Distinct().SetMaxTime(maxT))
		res.n = len(v)
		return res, err

	case "aggregate":
		pipe, _ := model.Subst(api.Pipe, vals).(bson.A)
		cur, err := coll.Aggregate(ctx, pipe, options.Aggregate().SetMaxTime(maxT).SetComment(comment))
		if err != nil {
			return res, err
		}
		return res, collect(cur)

	case "insertOne":
		doc := h.buildDoc(ar, api, vals, r)
		_, err := coll.InsertOne(ctx, doc, options.InsertOne().SetComment(comment))
		if err == nil {
			ar.pools[api.Coll].Add(doc[0].Value)
			res.n = 1
		}
		return res, err

	case "insertMany":
		docs := make([]any, api.N)
		for i := range docs {
			docs[i] = h.buildDoc(ar, api, vals, r)
		}
		_, err := coll.InsertMany(ctx, docs, options.InsertMany().SetComment(comment))
		if err == nil {
			for _, d := range docs {
				ar.pools[api.Coll].Add(d.(bson.D)[0].Value)
			}
			res.n = len(docs)
		}
		return res, err

	case "updateOne":
		u, err := coll.UpdateOne(ctx, flt(), model.Subst(api.U, vals), options.Update().SetUpsert(api.Upsert).SetComment(comment))
		if err == nil {
			res.n = int(u.MatchedCount + u.UpsertedCount)
		}
		return res, err

	case "findOneAndUpdate":
		o := options.FindOneAndUpdate().SetReturnDocument(options.After).SetMaxTime(maxT).SetComment(comment)
		if len(api.S) > 0 {
			o.SetSort(api.S)
		}
		var raw bson.Raw
		err := coll.FindOneAndUpdate(ctx, flt(), model.Subst(api.U, vals), o).Decode(&raw)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return res, nil
		}
		if err == nil {
			res.n = 1
			res.docs = []string{raw.String()}
		}
		return res, err

	case "deleteOne":
		if api.DeleteFromPool {
			id, ok := ar.pools[api.Coll].Take()
			if !ok {
				return res, errNothingToDelete
			}
			d, err := coll.DeleteOne(ctx, bson.D{{Key: "_id", Value: id}}, options.Delete().SetComment(comment))
			if err == nil {
				res.n = int(d.DeletedCount)
			}
			return res, err
		}
		d, err := coll.DeleteOne(ctx, flt(), options.Delete().SetComment(comment))
		if err == nil {
			res.n = int(d.DeletedCount)
		}
		return res, err

	case "deleteMany":
		// MongoDB has no limit on deleteMany: find the ids first, then delete them. The ids come from the primary, even
		// when the app reads from secondaries: they are deleted next.
		cur, err := ar.primaryColl(api.Coll).Find(ctx, flt(), options.Find().SetLimit(int64(api.Limit)).SetProjection(bson.D{{Key: "_id", Value: 1}}).SetMaxTime(maxT).SetComment(comment))
		if err != nil {
			return res, err
		}
		var ids []any
		for cur.Next(ctx) {
			ids = append(ids, cur.Current.Lookup("_id"))
		}
		cur.Close(ctx)
		if err := cur.Err(); err != nil {
			return res, err
		}
		if len(ids) == 0 {
			return res, nil
		}
		for i, v := range ids {
			rv := v.(bson.RawValue)
			var id any
			if err := rv.Unmarshal(&id); err != nil {
				return res, err
			}
			ids[i] = id
		}
		d, err := coll.DeleteMany(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}}, options.Delete().SetComment(comment))
		if err == nil {
			res.n = int(d.DeletedCount)
		}
		return res, err

	case "bulkWrite":
		var models []mongo.WriteModel
		for _, o := range api.Ops {
			op := asDoc(model.Subst(o, vals))
			switch model.Get(op, "op") {
			case "updateOne":
				models = append(models, mongo.NewUpdateOneModel().SetFilter(asDoc(model.Get(op, "f"))).SetUpdate(model.Get(op, "u")))
			default:
				return res, fmt.Errorf("bulkWrite: unsupported op %v", model.Get(op, "op"))
			}
		}
		b, err := coll.BulkWrite(ctx, models, options.BulkWrite().SetComment(comment))
		if err == nil {
			res.n = int(b.MatchedCount)
		}
		return res, err

	case "transaction":
		return h.transaction(ctx, ar, api, vals, r, maxT)
	}
	return res, fmt.Errorf("unsupported op %s", api.Op)
}

// buildDoc generates the document of an insert; path parameters that name a field of the collection override it.
func (h *Host) buildDoc(ar *AppRT, api *model.API, vals map[string]any, r *gen.SplitMix64) bson.D {
	doc := ar.App.NewDoc(api.Coll, r)
	for _, p := range api.Params {
		if p.Where == "path" && hasField(doc, p.Name) {
			if v, ok := vals[p.Name]; ok {
				setField(doc, p.Name, v)
			}
		}
	}
	for _, e := range asDoc(model.Subst(api.D, vals)) {
		setField(doc, e.Key, e.Value)
	}
	return doc
}

func (h *Host) transaction(ctx context.Context, ar *AppRT, api *model.API, vals map[string]any, r *gen.SplitMix64, maxT time.Duration) (result, error) {
	var res result
	sess, err := ar.client.StartSession()
	if err != nil {
		return res, err
	}
	defer sess.EndSession(ctx)
	var inserted map[string]primitive.ObjectID
	_, err = sess.WithTransaction(ctx, func(sc mongo.SessionContext) (any, error) {
		inserted = map[string]primitive.ObjectID{}
		res.n = 0
		for _, s := range api.Steps {
			step := asDoc(s)
			op, _ := model.Get(step, "op").(string)
			cn, _ := model.Get(step, "coll").(string)
			c := ar.db.Collection(cn)
			switch op {
			case "insertOne":
				doc := ar.App.NewDoc(cn, r)
				for _, f := range ar.App.Fields[cn] {
					if f.G.Kind == "ref" {
						if id, ok := inserted[f.G.Ref]; ok {
							setField(doc, f.Name, id)
						}
					}
				}
				if _, err := c.InsertOne(sc, doc); err != nil {
					return nil, err
				}
				inserted[cn] = doc[0].Value.(primitive.ObjectID)
				res.n++
			case "updateOne":
				u, err := c.UpdateOne(sc, asDoc(model.Subst(model.Get(step, "f"), vals)), model.Subst(model.Get(step, "u"), vals))
				if err != nil {
					return nil, err
				}
				res.n += int(u.MatchedCount)
			default:
				return nil, fmt.Errorf("transaction: unsupported step %q", op)
			}
		}
		return nil, nil
	}, options.Transaction().SetMaxCommitTime(&maxT).SetReadPreference(readpref.Primary()))
	if err == nil {
		for cn, id := range inserted {
			ar.pools[cn].Add(id)
		}
	}
	return res, err
}
