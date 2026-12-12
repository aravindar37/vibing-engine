// Package explain runs explain("executionStats") once for every read API of the selected apps and records
// the plan, documents examined and returned. It gives a per-app "missing index" score independent of Atlas.
package explain

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"

	"simengine/internal/gen"
	"simengine/internal/host"
	"simengine/internal/model"
)

type Explainer struct {
	Host *host.Host
	M    *model.Model
}

type Row struct {
	App          string  `json:"app"`
	API          string  `json:"api"`
	Op           string  `json:"op"`
	Coll         string  `json:"coll"`
	Expected     string  `json:"expected"` // plan code from the definitions
	Plan         string  `json:"plan"`     // winning plan stages, e.g. IXSCAN(user_id_1)
	CollScan     bool    `json:"collScan"`
	DocsExamined int64   `json:"docsExamined"`
	KeysExamined int64   `json:"keysExamined"`
	Returned     int64   `json:"returned"`
	Ms           int64   `json:"ms"`
	ScanRatio    float64 `json:"scanRatio"`
	Missing      bool    `json:"missingIndex"` // a collection scan where an index plan was expected
	Error        string  `json:"error,omitempty"`
}

type AppReport struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Index      string  `json:"index"`
	Size       string  `json:"size"`
	Reads      int     `json:"reads"`
	CollScans  int     `json:"collScans"`
	Missing    int     `json:"missing"`
	Score      float64 `json:"score"` // share of read APIs that scan the collection where an index plan is expected
	WorstRatio float64 `json:"worstScanRatio"`
	Errors     int     `json:"errors"`
	Rows       []Row   `json:"rows"`
}

type Report struct {
	Run       string      `json:"run"`
	At        time.Time   `json:"at"`
	Apps      []AppReport `json:"apps"`
	Indexed   Totals      `json:"indexed"`
	Unindexed Totals      `json:"unindexed"`
}

type Totals struct {
	Apps      int `json:"apps"`
	Reads     int `json:"reads"`
	CollScans int `json:"collScans"`
	Missing   int `json:"missing"`
	Errors    int `json:"errors"`
}

func (e *Explainer) Run(ctx context.Context, ids []string, run string) (any, error) {
	rep := &Report{Run: run, At: time.Now().UTC()}
	var mu sync.Mutex
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, id := range ids {
		a := e.M.ByID[id]
		if a == nil {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(a *model.App) {
			defer wg.Done()
			defer func() { <-sem }()
			ar := e.app(ctx, a)
			mu.Lock()
			rep.Apps = append(rep.Apps, ar)
			mu.Unlock()
		}(a)
	}
	wg.Wait()
	sort.Slice(rep.Apps, func(i, j int) bool { return rep.Apps[i].ID < rep.Apps[j].ID })
	for _, a := range rep.Apps {
		t := &rep.Unindexed
		if a.Index == "indexed" {
			t = &rep.Indexed
		}
		t.Apps++
		t.Reads += a.Reads
		t.CollScans += a.CollScans
		t.Missing += a.Missing
		t.Errors += a.Errors
	}
	return rep, ctx.Err()
}

func (e *Explainer) app(ctx context.Context, a *model.App) AppReport {
	ar := AppReport{ID: a.ID, Name: a.Name, Index: a.Def.Index, Size: a.Def.Size}
	cl, db, err := e.Host.Connect(ctx, a.ID)
	if err != nil {
		ar.Errors = 1
		ar.Rows = []Row{{App: a.ID, Error: err.Error()}}
		return ar
	}
	defer cl.Disconnect(context.Background())
	r := gen.NewSplitMix64(gen.Seed("explain", a.ID))
	for _, api := range a.APIs {
		if !api.Read {
			continue
		}
		vals := map[string]any{}
		for _, p := range api.Params {
			vals[p.Name] = p.Generate(a, r)
		}
		cmd := explainCmd(api, vals)
		row := Row{App: a.ID, API: api.ID, Op: api.Op, Coll: api.Coll, Expected: api.Plan}
		var out bson.M
		tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := db.RunCommand(tctx, cmd).Decode(&out)
		cancel()
		ar.Reads++
		if err != nil {
			row.Error = err.Error()
			ar.Errors++
			ar.Rows = append(ar.Rows, row)
			continue
		}
		fill(&row, out)
		if row.CollScan {
			ar.CollScans++
		}
		if row.Missing {
			ar.Missing++
		}
		if row.ScanRatio > ar.WorstRatio {
			ar.WorstRatio = row.ScanRatio
		}
		if row.CollScan || row.ScanRatio > 10 {
			ar.Rows = append(ar.Rows, row)
		}
	}
	if ar.Reads > 0 {
		ar.Score = float64(ar.Missing) / float64(ar.Reads)
	}
	return ar
}

func explainCmd(api *model.API, vals map[string]any) bson.D {
	flt, _ := model.Subst(api.F, vals).(bson.D)
	if flt == nil {
		flt = bson.D{}
	}
	var inner bson.D
	switch api.Op {
	case "find", "findOne":
		inner = bson.D{{Key: "find", Value: api.Coll}, {Key: "filter", Value: flt}}
		if len(api.S) > 0 {
			inner = append(inner, bson.E{Key: "sort", Value: api.S})
		}
		l := api.Limit
		if api.Op == "findOne" {
			l = 1
		}
		inner = append(inner, bson.E{Key: "limit", Value: int64(l)})
	case "countDocuments":
		inner = bson.D{{Key: "aggregate", Value: api.Coll}, {Key: "cursor", Value: bson.D{}},
			{Key: "pipeline", Value: bson.A{bson.D{{Key: "$match", Value: flt}}, bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: 1}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}}}}}
	case "distinct":
		inner = bson.D{{Key: "distinct", Value: api.Coll}, {Key: "key", Value: api.Field}, {Key: "query", Value: flt}}
	default: // aggregate
		pipe, _ := model.Subst(api.Pipe, vals).(bson.A)
		inner = bson.D{{Key: "aggregate", Value: api.Coll}, {Key: "pipeline", Value: pipe}, {Key: "cursor", Value: bson.D{}}}
	}
	return bson.D{{Key: "explain", Value: inner}, {Key: "verbosity", Value: "executionStats"}, {Key: "maxTimeMS", Value: 20000}}
}

// find returns the first value stored under key anywhere in the tree.
func find(v any, key string) any {
	switch x := v.(type) {
	case bson.M:
		if r, ok := x[key]; ok {
			return r
		}
		for _, c := range x {
			if r := find(c, key); r != nil {
				return r
			}
		}
	case bson.A:
		for _, c := range x {
			if r := find(c, key); r != nil {
				return r
			}
		}
	case bson.D:
		return find(x.Map(), key)
	}
	return nil
}

func num(v any) int64 {
	switch x := v.(type) {
	case int32:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}

// stages lists the stage names of the winning plan, innermost last, with index names.
func stages(plan any, out *[]string) {
	switch x := plan.(type) {
	case bson.M:
		if s, ok := x["stage"].(string); ok {
			if ix, ok := x["indexName"].(string); ok {
				s += "(" + ix + ")"
			}
			*out = append(*out, s)
		}
		for _, k := range []string{"inputStage", "queryPlan", "winningPlan"} {
			if c, ok := x[k]; ok {
				stages(c, out)
			}
		}
		if c, ok := x["inputStages"]; ok {
			stages(c, out)
		}
	case bson.A:
		for _, c := range x {
			stages(c, out)
		}
	case bson.D:
		stages(x.Map(), out)
	}
}

func fill(row *Row, out bson.M) {
	if qp, ok := find(out, "queryPlanner").(bson.M); ok {
		var st []string
		stages(qp["winningPlan"], &st)
		row.Plan = strings.Join(st, ">")
		row.CollScan = strings.Contains(row.Plan, "COLLSCAN")
	}
	if es, ok := find(out, "executionStats").(bson.M); ok {
		row.DocsExamined, row.KeysExamined = num(es["totalDocsExamined"]), num(es["totalKeysExamined"])
		row.Returned, row.Ms = num(es["nReturned"]), num(es["executionTimeMillis"])
	}
	row.ScanRatio = float64(row.DocsExamined) / float64(max(1, row.Returned))
	if row.DocsExamined == 0 {
		row.ScanRatio = 0
	}
	row.Missing = row.CollScan && strings.HasPrefix(row.Expected, "ix:")
	if row.Plan == "" {
		row.Plan = fmt.Sprint("n/a")
	}
}
