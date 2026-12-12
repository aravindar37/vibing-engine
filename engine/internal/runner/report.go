package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"simengine/internal/config"
	"simengine/internal/metrics"
)

type Row struct {
	Req         uint64            `json:"req"`
	Err         uint64            `json:"err"`
	Skipped     uint64            `json:"skipped"`
	Dropped     uint64            `json:"dropped"`
	Slow        uint64            `json:"slow"`
	RPS         float64           `json:"rps"`
	ErrRate     float64           `json:"errRate"`
	Mean        float64           `json:"mean"`
	P50         float64           `json:"p50"`
	P95         float64           `json:"p95"`
	P99         float64           `json:"p99"`
	Max         float64           `json:"max"`
	DBP50       float64           `json:"dbP50"`
	DBP95       float64           `json:"dbP95"`
	DBP99       float64           `json:"dbP99"`
	LagP99      float64           `json:"lagP99"`
	Docs        uint64            `json:"docs"`
	Bytes       uint64            `json:"bytes"`
	PoolWaitP99 float64           `json:"poolWaitP99,omitempty"`
	Classes     map[string]uint64 `json:"classes,omitempty"`
}

func rowOf(set *metrics.Set, secs float64) Row {
	s := set.Summary()
	if secs <= 0 {
		secs = 1
	}
	return Row{Req: s.Req, Err: s.Err, Skipped: s.Skipped, Dropped: s.Dropped, Slow: s.Slow, RPS: float64(s.Req) / secs, ErrRate: ratio(s.Err, s.Req),
		Mean: s.ClientMean, P50: s.ClientP50, P95: s.ClientP95, P99: s.ClientP99, Max: s.ClientMax, DBP50: s.DBP50, DBP95: s.DBP95, DBP99: s.DBP99,
		LagP99: s.LagP99, Docs: s.Docs, Bytes: s.Bytes}
}

type AppRow struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Group      string `json:"group"`
	Complexity string `json:"complexity"`
	Index      string `json:"index"`
	Size       string `json:"size"`
	Cluster    string `json:"cluster"`
	Row
}

type APIRow struct {
	App       string  `json:"app"`
	API       string  `json:"api"`
	Op        string  `json:"op"`
	Coll      string  `json:"coll"`
	Cost      string  `json:"cost"`
	Shape     string  `json:"shape"`
	Plan      string  `json:"plan"`
	Index     string  `json:"index"`
	TargetTPS float64 `json:"targetTps"`
	Row
}

type ShapeRow struct {
	Shape string `json:"shape"`
	Op    string `json:"op"`
	Coll  string `json:"coll"`
	APIs  int    `json:"apis"`
	Row
}

type RollRow struct {
	Key  string `json:"key"`
	Apps int    `json:"apps"`
	Row
}

type Summary struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	State        string               `json:"state"`
	Reason       string               `json:"reason"`
	Started      time.Time            `json:"started"`
	Ended        time.Time            `json:"ended"`
	MeasuredSec  float64              `json:"measuredSeconds"`
	Scenario     *config.Scenario     `json:"scenario"`
	ActiveApps   int                  `json:"activeApps"`
	TargetTPS    float64              `json:"targetTps"`
	Stub         bool                 `json:"stub"`
	OpenErrors   map[string]string    `json:"openErrors,omitempty"`
	LogDropped   uint64               `json:"logLinesDropped"`
	Global       Row                  `json:"global"`
	Clusters     map[string]Row       `json:"clusters"`
	Apps         []AppRow             `json:"apps"`
	APIs         []APIRow             `json:"apis"`
	Shapes       []ShapeRow           `json:"shapes"`
	Rollups      map[string][]RollRow `json:"rollups"`
	History      []Point              `json:"history"`
	Atlas        map[string]any       `json:"atlas,omitempty"`
	Explain      any                  `json:"explain,omitempty"`
	ExplainError string               `json:"explainError,omitempty"`
}

func (r *Run) buildSummary(final string, atlas map[string]any) *Summary {
	rn := r.rn
	mf := r.measureFrom.Load()
	start := r.Started
	if mf > 0 {
		start = time.Unix(0, mf)
	}
	end := r.Ended
	if mt := r.measureTo.Load(); mt > 0 {
		end = time.Unix(0, mt) // the shutdown tail (draining, closing pools) is not load time
	}
	secs := end.Sub(start).Seconds()
	plan := BuildPlan(rn.M, r.Scenario)
	s := &Summary{ID: r.ID, Name: r.Name, State: final, Reason: r.Reason(), Started: r.Started, Ended: r.Ended, MeasuredSec: secs, Scenario: r.Scenario,
		ActiveApps: len(plan.ActiveApps), TargetTPS: plan.AggTPS, Stub: rn.Cfg.Stub, OpenErrors: r.failedCopy(), LogDropped: r.logDropped.Load(),
		Clusters: map[string]Row{}, Rollups: map[string][]RollRow{}, Atlas: atlas}
	s.Global = rowOf(rn.Reg.Global.Cum(), secs)
	s.Global.Classes = rn.Reg.Global.Classes()
	for id, st := range rn.Reg.Clusters {
		row := rowOf(st.Cum(), secs)
		row.Classes = st.Classes()
		if row.Req > 0 {
			s.Clusters[id] = row
		}
	}
	target := map[string]float64{}
	for _, rt := range plan.Rates {
		target[rt.Key] = rt.TPS
	}
	type agg struct {
		set      metrics.Set
		apps     map[string]bool
		apis     int
		op, coll string
	}
	dims := []string{"category", "group", "complexity", "index", "size", "op", "cost", "cluster"}
	rolls := map[string]map[string]*agg{}
	for _, d := range dims {
		rolls[d] = map[string]*agg{}
	}
	shapes := map[string]*agg{}
	add := func(m map[string]*agg, key, app string, set *metrics.Set) {
		a := m[key]
		if a == nil {
			a = &agg{apps: map[string]bool{}}
			m[key] = a
		}
		a.set.Merge(set)
		a.apps[app] = true
		a.apis++
	}
	for _, a := range rn.M.Apps {
		st := rn.Reg.Apps[a.ID]
		row := rowOf(st.Cum(), secs)
		if row.Req == 0 && row.Dropped == 0 {
			continue
		}
		row.Classes = st.Classes()
		row.PoolWaitP99 = st.PoolWait().Quantiles(0.99)[0] / 1000
		s.Apps = append(s.Apps, AppRow{ID: a.ID, Name: a.Name, Category: a.BP, Group: a.Group, Complexity: a.Def.Complexity, Index: a.Def.Index,
			Size: a.Def.Size, Cluster: rn.ClusterOf(a.ID), Row: row})
		for _, api := range a.APIs {
			k := APIKey(a.ID, api.ID)
			ast := rn.Reg.APIs[k]
			set := ast.Cum()
			if set.Req.Load() == 0 && set.Dropped.Load() == 0 {
				continue
			}
			ar := rowOf(set, secs)
			ar.Classes = ast.Classes()
			s.APIs = append(s.APIs, APIRow{App: a.ID, API: api.ID, Op: api.Op, Coll: api.Coll, Cost: api.Cost, Shape: api.Shape, Plan: api.Plan, Index: a.Def.Index,
				TargetTPS: target[k], Row: ar})
			vals := map[string]string{"category": a.BP, "group": a.Group, "complexity": a.Def.Complexity, "index": a.Def.Index, "size": a.Def.Size,
				"op": api.Op, "cost": api.Cost, "cluster": rn.ClusterOf(a.ID)}
			for _, d := range dims {
				add(rolls[d], vals[d], a.ID, set)
			}
			add(shapes, api.Shape, a.ID, set)
			shapes[api.Shape].op, shapes[api.Shape].coll = api.Op, api.Coll
		}
	}
	for _, d := range dims {
		for k, a := range rolls[d] {
			s.Rollups[d] = append(s.Rollups[d], RollRow{Key: k, Apps: len(a.apps), Row: rowOf(&a.set, secs)})
		}
		sort.Slice(s.Rollups[d], func(i, j int) bool { return s.Rollups[d][i].Key < s.Rollups[d][j].Key })
	}
	for k, a := range shapes {
		row := rowOf(&a.set, secs)
		if row.Req >= 20 {
			s.Shapes = append(s.Shapes, ShapeRow{Shape: k, Op: a.op, Coll: a.coll, APIs: a.apis, Row: row})
		}
	}
	sort.Slice(s.Shapes, func(i, j int) bool { return s.Shapes[i].P99 > s.Shapes[j].P99 })
	if len(s.Shapes) > 50 {
		s.Shapes = s.Shapes[:50]
	}
	sort.Slice(s.Apps, func(i, j int) bool { return s.Apps[i].ID < s.Apps[j].ID })
	sort.Slice(s.APIs, func(i, j int) bool {
		if s.APIs[i].App != s.APIs[j].App {
			return s.APIs[i].App < s.APIs[j].App
		}
		return s.APIs[i].API < s.APIs[j].API
	})
	r.hmu.Lock()
	s.History = append([]Point(nil), r.history...)
	r.hmu.Unlock()
	return s
}

func (r *Run) failedCopy() map[string]string {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	if len(r.failed) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range r.failed {
		out[k] = v
	}
	return out
}

func writeJSON(path string, v any) {
	b, err := json.MarshalIndent(v, "", " ")
	if err == nil {
		_ = os.WriteFile(path, b, 0o644)
	}
}

// ---- live status for the Run screen

type top struct {
	Key   string  `json:"key"`
	Name  string  `json:"name,omitempty"`
	Req   uint64  `json:"req"`
	P99   float64 `json:"p99"`
	P50   float64 `json:"p50"`
	Err   uint64  `json:"err"`
	DBP99 float64 `json:"dbP99"`
}

func (r *Run) topLists() map[string]any {
	r.hmu.Lock()
	if time.Since(r.topAt) < 2*time.Second && r.topCache != nil {
		c := r.topCache
		r.hmu.Unlock()
		return c
	}
	r.hmu.Unlock()
	rn := r.rn
	var apis, apps []top
	for k, st := range rn.Reg.APIs {
		s := st.Cum().Summary()
		if s.Req >= 5 {
			apis = append(apis, top{Key: k, Req: s.Req, P99: s.ClientP99, P50: s.ClientP50, Err: s.Err, DBP99: s.DBP99})
		}
	}
	for id, st := range rn.Reg.Apps {
		s := st.Cum().Summary()
		if s.Req >= 5 {
			apps = append(apps, top{Key: id, Name: rn.M.ByID[id].Name, Req: s.Req, P99: s.ClientP99, P50: s.ClientP50, Err: s.Err, DBP99: s.DBP99})
		}
	}
	cut := func(t []top) []top {
		sort.Slice(t, func(i, j int) bool { return t[i].P99 > t[j].P99 })
		if len(t) > 15 {
			t = t[:15]
		}
		return t
	}
	out := map[string]any{"apis": cut(apis), "apps": cut(apps)}
	r.hmu.Lock()
	r.topCache, r.topAt = out, time.Now()
	r.hmu.Unlock()
	return out
}

func (r *Run) Status() map[string]any {
	rn := r.rn
	sc := r.Scenario
	live := sc
	if r.State() == "running" {
		live = rn.Scenario() // edits made during the run
	}
	plan := BuildPlan(rn.M, live)
	end := time.Now()
	if !r.Ended.IsZero() {
		end = r.Ended
	}
	rec := r.recent()
	r.lmu.Lock()
	opening, closing := len(r.opening), len(r.closing)
	nloops := len(r.loops)
	failed := map[string]string{}
	for k, v := range r.failed {
		failed[k] = v
	}
	r.lmu.Unlock()
	r.hmu.Lock()
	hist := r.history
	if len(hist) > 600 {
		hist = hist[len(hist)-600:]
	}
	hist = append([]Point(nil), hist...)
	r.hmu.Unlock()
	cl := map[string]any{}
	for id, st := range rn.Reg.Clusters {
		s := st.Cum().Summary()
		if s.Req > 0 {
			cl[id] = map[string]any{"req": s.Req, "err": s.Err, "p50": s.ClientP50, "p99": s.ClientP99, "conns": rn.Host.TotalConns(id), "limit": rn.Cfg.ClusterLimit(id)}
		}
	}
	st := map[string]any{
		"id": r.ID, "name": r.Name, "state": r.State(), "phase": r.Phase(), "reason": r.Reason(), "mult": r.mult(),
		"started": r.Started, "elapsed": end.Sub(r.Started).Seconds(), "planned": sc.TotalDuration().Seconds(), "profile": sc.Profile,
		"targetTps": plan.AggTPS, "activeApps": len(plan.ActiveApps), "loops": nloops, "opening": opening, "closing": closing, "failed": failed,
		"holding": r.holding.Load(), "inflight": r.inflight.Load(), "conns": rn.Host.TotalConns(""), "logDropped": r.logDropped.Load(),
		"recent": map[string]any{"rps": float64(rec.Req) / 5, "p50": rec.ClientP50, "p95": rec.ClientP95, "p99": rec.ClientP99, "errRate": ratio(rec.Err, rec.Req),
			"dropped": rec.Dropped, "lagP99": rec.LagP99, "dbP50": rec.DBP50, "dbP99": rec.DBP99},
		"total": rowOf(rn.Reg.Global.Cum(), end.Sub(r.Started).Seconds()), "clusters": cl, "history": hist, "top": r.topLists(),
		"stub": rn.Cfg.Stub,
	}
	if rn.Collector != nil {
		st["atlas"] = rn.Collector.Latest()
	}
	return st
}

// ---- stored runs

type RunInfo struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	State   string    `json:"state"`
	Started time.Time `json:"started"`
	Seconds float64   `json:"seconds"`
	Apps    int       `json:"activeApps"`
	TPS     float64   `json:"targetTps"`
	RPS     float64   `json:"rps"`
	P99     float64   `json:"p99"`
	ErrRate float64   `json:"errRate"`
	Stub    bool      `json:"stub"`
	Reason  string    `json:"reason"`
}

func (rn *Runner) ListRuns() []RunInfo {
	var out []RunInfo
	ents, _ := os.ReadDir(filepath.Join(rn.DataDir, "runs"))
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		s, err := rn.LoadSummary(e.Name())
		if err != nil {
			continue
		}
		out = append(out, RunInfo{ID: s.ID, Name: s.Name, State: s.State, Started: s.Started, Seconds: s.MeasuredSec, Apps: s.ActiveApps, TPS: s.TargetTPS,
			RPS: s.Global.RPS, P99: s.Global.P99, ErrRate: s.Global.ErrRate, Stub: s.Stub, Reason: s.Reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out
}

func (rn *Runner) LoadSummary(id string) (*Summary, error) {
	if strings.ContainsAny(id, "/\\.") {
		return nil, fmt.Errorf("bad run id")
	}
	b, err := os.ReadFile(filepath.Join(rn.DataDir, "runs", id, "summary.json"))
	if err != nil {
		return nil, err
	}
	var s Summary
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// SaveExplain stores an explain report in an existing run summary.
func (rn *Runner) SaveExplain(id string, rep any) error {
	s, err := rn.LoadSummary(id)
	if err != nil {
		return err
	}
	s.Explain = rep
	s.ExplainError = ""
	writeJSON(filepath.Join(rn.DataDir, "runs", id, "summary.json"), s)
	return nil
}
