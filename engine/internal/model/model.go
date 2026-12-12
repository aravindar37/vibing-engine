// Package model compiles app-definitions.json into runnable form: ordered query specs, typed
// parameter generators and the wire encoding between the load generator and the app runtime.
package model

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"simengine/internal/defs"
	"simengine/internal/gen"
	"simengine/internal/seed"
)

type Param struct {
	Name     string
	Where    string // path | query | body
	Optional bool
	Token    string
	Kind     Kind

	fn          string
	coll, field string
	fg          *gen.Gen
	a, b        float64
	pickColl    string
}

type API struct {
	ID, Method, Path, Op, Coll, Cost, Plan string
	Lvl                                    int
	Params                                 []*Param
	Shape                                  string
	Read                                   bool

	Spec   bson.D
	Raw    json.RawMessage // the spec as written in the definitions (for display)
	F, U   bson.D
	S      bson.D
	D      bson.D
	Pipe   bson.A
	Ops    bson.A
	Steps  bson.A
	Field  string
	Limit  int
	N      int
	Upsert bool

	// DeleteFromPool: a deleteOne by _id takes the id from the pool of documents inserted during the run.
	DeleteFromPool bool
}

type App struct {
	Def    *defs.App
	ID, DB string
	Name   string
	BP     string
	Group  string
	Ctx    *gen.Ctx
	Fields map[string][]gen.CompiledField
	Counts map[string]int
	APIs   []*API
	ByID   map[string]*API
	Colls  []string
}

type Model struct {
	Defs   *defs.Defs
	Apps   []*App
	ByID   map[string]*App
	Anchor time.Time
	Scale  float64
}

// Build compiles every app of the definitions.
func Build(d *defs.Defs, scale float64, anchor time.Time) (*Model, error) {
	if scale <= 0 {
		scale = 1
	}
	m := &Model{Defs: d, ByID: map[string]*App{}, Anchor: anchor, Scale: scale}
	bpAPIs := map[string]map[string]*API{}
	for i := range d.Blueprints {
		b := &d.Blueprints[i]
		fieldGen := map[string]*gen.Gen{}
		for _, c := range b.Colls {
			for _, f := range c.Fields {
				g, err := gen.Parse(f.Gen)
				if err != nil {
					return nil, fmt.Errorf("%s.%s.%s: %w", b.ID, c.Name, f.Name, err)
				}
				fieldGen[c.Name+"."+f.Name] = g
			}
		}
		apis := map[string]*API{}
		for j := range b.APIs {
			a, err := compileAPI(&b.APIs[j], fieldGen)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", b.ID, b.APIs[j].ID, err)
			}
			apis[a.ID] = a
		}
		bpAPIs[b.ID] = apis
	}
	for i := range d.Apps {
		da := &d.Apps[i]
		ctx, fields, err := seed.NewAppCtx(d, da, scale, anchor)
		if err != nil {
			return nil, err
		}
		b := d.Blueprint(da.BP)
		a := &App{Def: da, ID: da.ID, DB: da.DB, Name: da.Name, BP: da.BP, Group: b.Group, Ctx: ctx, Fields: fields,
			Counts: ctx.Counts, ByID: map[string]*API{}, Colls: da.Colls}
		for _, id := range da.APIs {
			api := bpAPIs[da.BP][id]
			if api == nil {
				return nil, fmt.Errorf("%s: unknown api %s", da.ID, id)
			}
			a.APIs = append(a.APIs, api)
			a.ByID[id] = api
		}
		m.Apps = append(m.Apps, a)
		m.ByID[a.ID] = a
	}
	return m, nil
}

var reParam = regexp.MustCompile(`^(\w+)\((.*)\)$`)

func compileAPI(da *defs.API, fieldGen map[string]*gen.Gen) (*API, error) {
	a := &API{ID: da.ID, Method: da.Method, Path: da.Path, Op: da.Op, Coll: da.Coll, Cost: da.Cost, Plan: da.Plan, Lvl: da.Lvl}
	switch da.Op {
	case "find", "findOne", "countDocuments", "distinct", "aggregate":
		a.Read = true
	}
	a.Raw = da.Spec
	var compact bytes.Buffer
	if err := json.Compact(&compact, da.Spec); err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(da.Op + "|" + da.Coll + "|" + compact.String()))
	a.Shape = hex.EncodeToString(sum[:5])
	sp, err := ParseOrdered(da.Spec)
	if err != nil {
		return nil, err
	}
	spec, _ := sp.(bson.D)
	a.Spec = spec
	a.F, _ = Get(spec, "f").(bson.D)
	a.U, _ = Get(spec, "u").(bson.D)
	a.S, _ = Get(spec, "s").(bson.D)
	a.D, _ = Get(spec, "d").(bson.D)
	a.Pipe, _ = Get(spec, "pipe").(bson.A)
	a.Ops, _ = Get(spec, "ops").(bson.A)
	a.Steps, _ = Get(spec, "steps").(bson.A)
	a.Field, _ = Get(spec, "field").(string)
	a.Limit = asInt(Get(spec, "l"))
	a.N = asInt(Get(spec, "n"))
	a.Upsert, _ = Get(spec, "upsert").(bool)
	for _, dp := range da.Params {
		p := &Param{Name: dp.Name, Where: dp.Where, Optional: dp.Optional, Token: dp.Gen}
		m := reParam.FindStringSubmatch(dp.Gen)
		if m == nil {
			return nil, fmt.Errorf("param %s: bad generator %q", dp.Name, dp.Gen)
		}
		p.fn = m[1]
		args := strings.Split(m[2], ",")
		field := func() error {
			cf := strings.SplitN(args[0], ".", 2)
			if len(cf) != 2 {
				return fmt.Errorf("param %s: expected coll.field in %q", dp.Name, dp.Gen)
			}
			p.coll, p.field = cf[0], cf[1]
			p.fg = fieldGen[args[0]]
			if p.fg == nil {
				return fmt.Errorf("param %s: unknown field %s", dp.Name, args[0])
			}
			return nil
		}
		num := func(i int) float64 { f, _ := strconv.ParseFloat(strings.TrimSpace(args[i]), 64); return f }
		switch p.fn {
		case "pick":
			p.pickColl = args[0]
			p.Kind = Kind{T: 'o'}
		case "field", "existing":
			if err := field(); err != nil {
				return nil, err
			}
			p.Kind = KindOfGen(p.fg)
		case "elem":
			if err := field(); err != nil {
				return nil, err
			}
			k := KindOfGen(p.fg)
			if k.T != 'a' {
				return nil, fmt.Errorf("param %s: elem of non-array %s", dp.Name, args[0])
			}
			p.Kind = *k.Elem
		case "prefix", "substr":
			if err := field(); err != nil {
				return nil, err
			}
			p.Kind = Kind{T: 's'}
		case "daysago", "future":
			p.a = num(0)
			p.Kind = Kind{T: 'd'}
		case "int":
			p.a, p.b = num(0), num(1)
			p.Kind = Kind{T: 'i'}
		case "dec", "money":
			p.a, p.b = num(0), num(1)
			p.Kind = Kind{T: 'f'}
		default:
			return nil, fmt.Errorf("param %s: unknown generator %q", dp.Name, dp.Gen)
		}
		a.Params = append(a.Params, p)
	}
	if a.Op == "deleteOne" && len(a.F) == 1 && a.F[0].Key == "_id" {
		if s, ok := a.F[0].Value.(string); ok {
			name := strings.TrimSuffix(strings.TrimPrefix(s, "@"), "?")
			for _, p := range a.Params {
				if p.Name == name && p.fn == "pick" {
					a.DeleteFromPool = true
				}
			}
		}
	}
	return a, nil
}

func round2(x float64) float64 { return math.Floor(x*100+0.5) / 100 }

// Generate produces one parameter value with the run-time random source r.
func (p *Param) Generate(a *App, r *gen.SplitMix64) any {
	c := a.Ctx
	switch p.fn {
	case "pick":
		return gen.ObjectIDFor(a.ID, p.pickColl, c.Zipf(r, a.Counts[p.pickColl]))
	case "field":
		return p.fg.Value(r, c, p.coll, p.field, r.Intn(1000000))
	case "existing", "elem", "prefix", "substr":
		n := a.Counts[p.coll]
		if n < 1 {
			n = 1
		}
		row := r.Intn(n)
		v := p.fg.Value(gen.NewSplitMix64(gen.Seed(a.ID, p.coll, p.field, strconv.Itoa(row))), c, p.coll, p.field, row)
		switch p.fn {
		case "existing":
			return v
		case "elem":
			arr, _ := v.(bson.A)
			if len(arr) == 0 {
				return "x"
			}
			return arr[r.Intn(len(arr))]
		}
		s := fmt.Sprint(v)
		if p.fn == "prefix" {
			k := r.Range(2, 4)
			if k > len(s) {
				k = len(s)
			}
			return regexp.QuoteMeta(s[:k])
		}
		k := r.Range(3, 6)
		if k > len(s) {
			k = len(s)
		}
		i := r.Intn(max(1, len(s)-k+1))
		return regexp.QuoteMeta(s[i : i+k])
	case "daysago":
		return primitive.DateTime(c.Anchor.UnixMilli() - int64(p.a*86400000))
	case "future":
		return primitive.DateTime(c.Anchor.UnixMilli() + int64(p.a*86400000))
	case "int":
		return int32(r.Range(int(p.a), int(p.b)))
	case "dec", "money":
		return round2(p.a + r.Float()*(p.b-p.a))
	}
	panic("model: unhandled parameter " + p.fn)
}

// Request is what the load generator sends for one API call.
type Request struct {
	Method, Path string
	Query        url.Values
	Body         []byte
}

// BuildRequest generates the parameters of one call and encodes them. Optional parameters are included about half the time.
func (a *App) BuildRequest(api *API, r *gen.SplitMix64) Request {
	path := "/apps/" + a.ID + api.Path
	q := url.Values{}
	body := map[string]any{}
	for _, p := range api.Params {
		if p.Optional && r.Float() < 0.5 {
			continue
		}
		v := p.Generate(a, r)
		switch p.Where {
		case "path":
			path = strings.ReplaceAll(path, "{"+p.Name+"}", url.PathEscape(p.Kind.ToText(v)))
		case "query":
			q.Set(p.Name, p.Kind.ToText(v))
		default:
			body[p.Name] = p.Kind.ToJSON(v)
		}
	}
	req := Request{Method: api.Method, Path: path, Query: q}
	if len(body) > 0 {
		req.Body, _ = json.Marshal(body)
	}
	return req
}

// ParseRequest is the app runtime's side: it rebuilds the typed parameter values.
func (api *API) ParseRequest(pathValue func(string) string, q url.Values, body map[string]any) (map[string]any, error) {
	vals := map[string]any{}
	for _, p := range api.Params {
		var v any
		var err error
		have := false
		switch p.Where {
		case "path":
			if s := pathValue(p.Name); s != "" {
				v, err = p.Kind.FromText(s)
				have = true
			}
		case "query":
			if q.Has(p.Name) {
				v, err = p.Kind.FromText(q.Get(p.Name))
				have = true
			}
		default:
			if x, ok := body[p.Name]; ok {
				v, err = p.Kind.FromJSON(x)
				have = true
			}
		}
		if err != nil {
			return nil, fmt.Errorf("parameter %s: %w", p.Name, err)
		}
		if !have {
			if p.Optional {
				continue
			}
			return nil, fmt.Errorf("missing parameter %s", p.Name)
		}
		vals[p.Name] = v
	}
	return vals, nil
}

// NewDoc generates a document for an insert. Row numbers beyond the seeded range are used, and the _id is fresh.
func (a *App) NewDoc(coll string, r *gen.SplitMix64) bson.D {
	row := a.Counts[coll] + 1000000 + r.Intn(1<<30)
	d := gen.MakeDoc(a.Ctx, coll, a.Fields[coll], row)
	d[0].Value = primitive.NewObjectID()
	return d
}
