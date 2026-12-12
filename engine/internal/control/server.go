package control

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"simengine/internal/config"
	"simengine/internal/explain"
	"simengine/internal/host"
	"simengine/internal/model"
	"simengine/internal/runner"
	"simengine/internal/seed"
)

//go:embed ui/index.html
var uiFS embed.FS

type Server struct {
	Cfg          *config.Config
	M            *model.Model
	Store        *Store
	Host         *host.Host // nil for --role=loadgen
	Runner       *runner.Runner
	Reg          *runner.Registry
	Explain      *explain.Explainer
	FileClusters []config.Cluster
	FileRules    []config.Rule
}

func (s *Server) Register(mux *http.ServeMux) {
	h := func(pattern string, f http.HandlerFunc) { mux.HandleFunc(pattern, s.auth(f)) }
	mux.HandleFunc("GET /{$}", s.ui)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.HandleFunc("GET /metrics", s.metrics)

	h("GET /api/overview", s.overview)
	h("GET /api/apps", s.listApps)
	h("GET /api/apps/{id}", s.getApp)
	h("PUT /api/apps/{id}", s.putApp)
	h("POST /api/apps/{id}/test", s.testApp)
	h("PUT /api/apis/{app}/{api}", s.putAPI)
	h("POST /api/bulk", s.bulk)

	h("GET /api/scenario", s.getScenario)
	h("PUT /api/scenario", s.putScenario)
	h("POST /api/scenario/reset", s.resetScenario)
	h("GET /api/scenario/yaml", s.exportScenario)
	h("GET /api/scenarios", s.listScenarios)
	h("POST /api/scenarios", s.saveScenario)
	h("POST /api/scenarios/import", s.importScenario)
	h("POST /api/scenarios/{name}/load", s.loadScenario)
	h("GET /api/scenarios/{name}/yaml", s.exportScenario)
	h("DELETE /api/scenarios/{name}", s.deleteScenario)

	h("GET /api/clusters", s.getClusters)
	h("PUT /api/clusters", s.putClusters)

	h("GET /api/run", s.runStatus)
	h("POST /api/run/start", s.runStart)
	h("POST /api/run/stop", s.runStop)
	h("GET /api/runs", func(w http.ResponseWriter, r *http.Request) { jsonOut(w, s.Runner.ListRuns()) })
	h("GET /api/runs/{id}", s.getRun)
	h("GET /api/runs/{id}/files/{name}", s.runFile)
	h("POST /api/runs/{id}/explain", s.runExplain)
	h("POST /api/explain", s.adhocExplain)
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if t := s.Cfg.Token; t != "" {
			if r.Header.Get("Authorization") != "Bearer "+t && r.URL.Query().Get("token") != t {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, f string, a ...any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf(f, a...)})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v)
}

func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	b, _ := uiFS.ReadFile("ui/index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

// changed applies an edit of the working scenario to the run in progress.
func (s *Server) changed() { go s.Runner.Reconcile() }

// ---- overview

type clusterBudget struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Tier    string `json:"tier"`
	Apps    int    `json:"apps"`
	Planned int    `json:"plannedConns"`
	Limit   int    `json:"limit"`
	Open    int64  `json:"openConns"`
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	sc := s.Store.Scenario()
	plan := runner.BuildPlan(s.M, sc)
	maxMult := sc.Multiplier
	if sc.Profile == "step" {
		maxMult = 0
		for _, st := range sc.Steps {
			if st.Multiplier > maxMult {
				maxMult = st.Multiplier
			}
		}
	}
	var warns []string
	if plan.AggTPS*maxMult > s.Cfg.WarnTPS {
		warns = append(warns, fmt.Sprintf("expected %.0f requests/s at multiplier %g is above the warning threshold %.0f", plan.AggTPS*maxMult, maxMult, s.Cfg.WarnTPS))
	}
	bud := s.Runner.Budget(plan)
	var cls []clusterBudget
	for _, c := range s.Cfg.ClusterList() {
		b := bud[c.ID]
		n := 0
		for _, id := range plan.ActiveApps {
			if s.Cfg.ClusterOf(id) == c.ID {
				n++
			}
		}
		cb := clusterBudget{ID: c.ID, Name: c.Name, Tier: c.Tier, Apps: n, Planned: b[0], Limit: s.Cfg.ClusterLimit(c.ID)}
		if s.Host != nil {
			cb.Open = s.Host.TotalConns(c.ID)
		}
		if cb.Planned > cb.Limit {
			warns = append(warns, fmt.Sprintf("cluster %s: planned connections %d exceed the limit %d", c.ID, cb.Planned, cb.Limit))
		}
		cls = append(cls, cb)
	}
	run := "idle"
	runID := ""
	if c := s.Runner.Current(); c != nil {
		run, runID = c.State(), c.ID
	}
	jsonOut(w, map[string]any{"apps": len(s.M.Apps), "onApps": plan.OnApps, "activeApps": len(plan.ActiveApps), "targetTps": plan.AggTPS, "multiplier": sc.Multiplier,
		"maxMultiplier": maxMult, "expectedTps": plan.AggTPS * maxMult, "clusters": cls, "warnings": warns, "run": run, "runId": runID, "stub": s.Cfg.Stub,
		"role": s.Cfg.Role, "poolMax": s.Cfg.Pool.Max, "scenario": sc.Name, "defaultOn": countDefaultOn(s.M), "endpoints": countAPIs(s.M)})
}

func countDefaultOn(m *model.Model) int {
	n := 0
	for _, a := range m.Apps {
		if a.Def.On {
			n++
		}
	}
	return n
}

func countAPIs(m *model.Model) int {
	n := 0
	for _, a := range m.Apps {
		n += len(a.APIs)
	}
	return n
}

// ---- apps

type appRow struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Category   string  `json:"category"`
	Group      string  `json:"group"`
	Complexity string  `json:"complexity"`
	Index      string  `json:"index"`
	Batch      int     `json:"batch"`
	Size       string  `json:"size"`
	Cluster    string  `json:"cluster"`
	Colls      int     `json:"colls"`
	APIs       int     `json:"apis"`
	Docs       int     `json:"docs"`
	On         bool    `json:"on"`
	DefaultOn  bool    `json:"defaultOn"`
	Overridden bool    `json:"overridden"`
	TPS        float64 `json:"tps"`
	Active     bool    `json:"active"`
	Pool       string  `json:"pool"`
	Conns      int64   `json:"conns"`
	Warn       string  `json:"warn,omitempty"`
	Err        string  `json:"err,omitempty"`
	HasURI     bool    `json:"hasUriOverride"`
}

func (s *Server) appRow(a *model.App, sc *config.Scenario) appRow {
	on := runner.AppOn(sc, a)
	row := appRow{ID: a.ID, Name: a.Name, Category: a.BP, Group: a.Group, Complexity: a.Def.Complexity, Index: a.Def.Index, Batch: a.Def.Batch, Size: a.Def.Size,
		Cluster: s.Cfg.ClusterOf(a.ID), Colls: len(a.Colls), APIs: len(a.APIs), On: on, DefaultOn: a.Def.On, HasURI: s.Store.AppURI(a.ID) != ""}
	if ov, ok := sc.Apps[a.ID]; ok && ov.Enabled != nil {
		row.Overridden = true
	}
	for _, n := range a.Counts {
		row.Docs += n
	}
	for _, api := range a.APIs {
		if tps, en, _ := runner.APIEffective(sc, a.ID, api.ID); en {
			row.TPS += tps
		}
	}
	row.Active = on && row.TPS > 0
	row.Pool = "-"
	if s.Host != nil {
		in := s.Host.Info(a.ID)
		row.Pool, row.Conns, row.Warn, row.Err = in.State, in.ConnsOpen, in.Warn, in.LastErr
	}
	return row
}

func (s *Server) listApps(w http.ResponseWriter, r *http.Request) {
	sc := s.Store.Scenario()
	rows := make([]appRow, 0, len(s.M.Apps))
	for _, a := range s.M.Apps {
		rows = append(rows, s.appRow(a, sc))
	}
	jsonOut(w, rows)
}

func (s *Server) getApp(w http.ResponseWriter, r *http.Request) {
	a := s.M.ByID[r.PathValue("id")]
	if a == nil {
		fail(w, 404, "unknown app")
		return
	}
	sc := s.Store.Scenario()
	type apiRow struct {
		ID, Method, Path, Op, Coll, Cost, Plan, Shape string
		Params                                        []map[string]any
		TPS                                           float64
		Enabled                                       bool
		Arrival                                       string
		Overridden                                    bool
		Spec                                          string
	}
	var apis []apiRow
	for _, api := range a.APIs {
		tps, en, arr := runner.APIEffective(sc, a.ID, api.ID)
		_, ov := sc.APIs[runner.APIKey(a.ID, api.ID)]
		ps := []map[string]any{}
		for _, p := range api.Params {
			ps = append(ps, map[string]any{"name": p.Name, "where": p.Where, "gen": p.Token, "optional": p.Optional})
		}
		raw, _ := json.Marshal(specJSON(a, api))
		apis = append(apis, apiRow{ID: api.ID, Method: api.Method, Path: "/apps/" + a.ID + api.Path, Op: api.Op, Coll: api.Coll, Cost: api.Cost, Plan: api.Plan,
			Shape: api.Shape, Params: ps, TPS: tps, Enabled: en, Arrival: arr, Overridden: ov, Spec: string(raw)})
	}
	colls := []map[string]any{}
	def := s.M.Defs
	for _, c := range def.AppColls(a.Def) {
		colls = append(colls, map[string]any{"name": c.Name, "docs": a.Counts[c.Name], "indexes": indexesOf(a, c.Idx)})
	}
	conn := map[string]any{"cluster": s.Cfg.ClusterOf(a.ID), "override": s.Store.AppURI(a.ID) != ""}
	if s.Host != nil {
		if uri, src, err := s.Host.ResolveURI(a.ID); err == nil {
			conn["uri"], conn["source"] = host.Mask(uri), src
		} else {
			conn["error"] = err.Error()
		}
		conn["info"] = s.Host.Info(a.ID)
	}
	jsonOut(w, map[string]any{"app": s.appRow(a, sc), "vocab": a.Def.Vocab, "db": a.DB, "collections": colls, "apis": apis, "connection": conn})
}

func indexesOf(a *model.App, idx []string) []string {
	if a.Def.Index != "indexed" {
		return nil
	}
	return idx
}

// specJSON renders an API's query for display.
func specJSON(a *model.App, api *model.API) any { return json.RawMessage(api.Raw) }

func (s *Server) putApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.M.ByID[id] == nil {
		fail(w, 404, "unknown app")
		return
	}
	var raw map[string]json.RawMessage
	if err := readJSON(r, &raw); err != nil {
		fail(w, 400, "bad JSON: %v", err)
		return
	}
	if v, ok := raw["uri"]; ok {
		var u string
		_ = json.Unmarshal(v, &u)
		if err := s.Store.SetAppURI(id, u); err != nil {
			fail(w, 500, "%v", err)
			return
		}
	}
	if v, ok := raw["enabled"]; ok {
		var b *bool
		_ = json.Unmarshal(v, &b)
		_ = s.Store.Update(func(sc *config.Scenario) {
			if b == nil {
				delete(sc.Apps, id)
			} else {
				sc.Apps[id] = config.AppOv{Enabled: b}
			}
		})
		s.changed()
	}
	jsonOut(w, s.appRow(s.M.ByID[id], s.Store.Scenario()))
}

func (s *Server) testApp(w http.ResponseWriter, r *http.Request) {
	if s.Host == nil {
		fail(w, 400, "this process has no app runtime (role loadgen)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	res, err := s.Host.Test(ctx, r.PathValue("id"))
	if err != nil {
		jsonOut(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	res["ok"] = true
	jsonOut(w, res)
}

func (s *Server) putAPI(w http.ResponseWriter, r *http.Request) {
	app, api := r.PathValue("app"), r.PathValue("api")
	a := s.M.ByID[app]
	if a == nil || a.ByID[api] == nil {
		fail(w, 404, "unknown api")
		return
	}
	var raw map[string]json.RawMessage
	if err := readJSON(r, &raw); err != nil {
		fail(w, 400, "bad JSON: %v", err)
		return
	}
	key := runner.APIKey(app, api)
	err := s.Store.Update(func(sc *config.Scenario) {
		ov := sc.APIs[key]
		if v, ok := raw["tps"]; ok {
			var f *float64
			_ = json.Unmarshal(v, &f)
			if f != nil && *f < 0 {
				z := 0.0
				f = &z
			}
			ov.TPS = f
		}
		if v, ok := raw["enabled"]; ok {
			var b *bool
			_ = json.Unmarshal(v, &b)
			ov.Enabled = b
		}
		if v, ok := raw["arrival"]; ok {
			_ = json.Unmarshal(v, &ov.Arrival)
		}
		if ov.TPS == nil && ov.Enabled == nil && ov.Arrival == "" {
			delete(sc.APIs, key)
		} else {
			sc.APIs[key] = ov
		}
	})
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	s.changed()
	jsonOut(w, s.appRow(a, s.Store.Scenario()))
}

// ---- bulk edit

type filter struct {
	IDs        []string `json:"ids"`
	Q          string   `json:"q"`
	Group      string   `json:"group"`
	Category   string   `json:"category"`
	Complexity string   `json:"complexity"`
	Index      string   `json:"index"`
	Batch      int      `json:"batch"` // 0 = both
	Size       string   `json:"size"`
	Cluster    string   `json:"cluster"`
	On         string   `json:"on"`       // "", "on", "off"
	Op         string   `json:"op"`       // for API scope
	Selector   string   `json:"selector"` // seeder syntax, e.g. "default,-app-0007"
}

type bulkReq struct {
	Filter filter   `json:"filter"`
	Action string   `json:"action"` // enable | disable | default | set_tps | multiply_tps | api_enable | api_disable | first_n
	TPS    *float64 `json:"tps"`
	Factor float64  `json:"factor"`
	N      int      `json:"n"`
}

func (s *Server) selectApps(f filter, sc *config.Scenario) ([]*model.App, error) {
	var base map[string]bool
	if f.Selector != "" {
		sel, err := seed.Select(s.M.Defs, f.Selector)
		if err != nil {
			return nil, err
		}
		base = map[string]bool{}
		for _, a := range sel {
			base[a.ID] = true
		}
	}
	if len(f.IDs) > 0 {
		if base == nil {
			base = map[string]bool{}
		}
		for _, id := range f.IDs {
			base[id] = true
		}
	}
	q := strings.ToLower(f.Q)
	var out []*model.App
	for _, a := range s.M.Apps {
		if base != nil && !base[a.ID] {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(a.ID+" "+a.Name+" "+a.BP), q) {
			continue
		}
		if (f.Group != "" && a.Group != f.Group) || (f.Category != "" && a.BP != f.Category) || (f.Complexity != "" && a.Def.Complexity != f.Complexity) ||
			(f.Index != "" && a.Def.Index != f.Index) || (f.Batch != 0 && a.Def.Batch != f.Batch) || (f.Size != "" && a.Def.Size != f.Size) || (f.Cluster != "" && s.Cfg.ClusterOf(a.ID) != f.Cluster) {
			continue
		}
		on := runner.AppOn(sc, a)
		if (f.On == "on" && !on) || (f.On == "off" && on) {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Server) bulk(w http.ResponseWriter, r *http.Request) {
	var req bulkReq
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, "bad JSON: %v", err)
		return
	}
	sc0 := s.Store.Scenario()
	apps, err := s.selectApps(req.Filter, sc0)
	if err != nil {
		fail(w, 400, "%v", err)
		return
	}
	if req.Action == "first_n" {
		sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	}
	n := 0
	err = s.Store.Update(func(sc *config.Scenario) {
		t, f := true, false
		for i, a := range apps {
			switch req.Action {
			case "enable":
				sc.Apps[a.ID] = config.AppOv{Enabled: &t}
			case "disable":
				sc.Apps[a.ID] = config.AppOv{Enabled: &f}
			case "default":
				delete(sc.Apps, a.ID)
			case "first_n": // switch on the first N of the selection, off the rest
				if i < req.N {
					sc.Apps[a.ID] = config.AppOv{Enabled: &t}
				} else {
					sc.Apps[a.ID] = config.AppOv{Enabled: &f}
				}
			case "set_tps", "multiply_tps", "api_enable", "api_disable":
				for _, api := range a.APIs {
					if req.Filter.Op != "" && api.Op != req.Filter.Op {
						continue
					}
					key := runner.APIKey(a.ID, api.ID)
					ov := sc.APIs[key]
					switch req.Action {
					case "set_tps":
						if req.TPS != nil {
							v := *req.TPS
							ov.TPS = &v
						}
					case "multiply_tps":
						cur, _, _ := runner.APIEffective(sc, a.ID, api.ID)
						v := cur * req.Factor
						ov.TPS = &v
					case "api_enable":
						ov.Enabled = &t
					case "api_disable":
						ov.Enabled = &f
					}
					sc.APIs[key] = ov
				}
			}
			n++
		}
	})
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	s.changed()
	jsonOut(w, map[string]any{"changed": n})
}

// ---- scenario

func (s *Server) getScenario(w http.ResponseWriter, r *http.Request) {
	sc := s.Store.Scenario()
	jsonOut(w, map[string]any{"name": sc.Name, "duration": sc.Duration, "warmup": sc.Warmup, "profile": sc.Profile, "multiplier": sc.Multiplier,
		"ramp": sc.Ramp, "steps": sc.Steps, "arrival": sc.Arrival, "appOverrides": len(sc.Apps), "apiOverrides": len(sc.APIs)})
}

func (s *Server) putScenario(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name       *string        `json:"name"`
		Duration   *config.Dur    `json:"duration"`
		Warmup     *config.Dur    `json:"warmup"`
		Profile    *string        `json:"profile"`
		Multiplier *float64       `json:"multiplier"`
		Ramp       *config.Dur    `json:"ramp"`
		Steps      *[]config.Step `json:"steps"`
		Arrival    *string        `json:"arrival"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "bad JSON: %v", err)
		return
	}
	if in.Profile != nil && *in.Profile != "steady" && *in.Profile != "ramp" && *in.Profile != "step" {
		fail(w, 400, "profile must be steady, ramp or step")
		return
	}
	if in.Multiplier != nil && *in.Multiplier < 0 {
		fail(w, 400, "multiplier must not be negative")
		return
	}
	err := s.Store.Update(func(sc *config.Scenario) {
		if in.Name != nil {
			sc.Name = *in.Name
		}
		if in.Duration != nil {
			sc.Duration = *in.Duration
		}
		if in.Warmup != nil {
			sc.Warmup = *in.Warmup
		}
		if in.Profile != nil {
			sc.Profile = *in.Profile
		}
		if in.Multiplier != nil {
			sc.Multiplier = *in.Multiplier
		}
		if in.Ramp != nil {
			sc.Ramp = *in.Ramp
		}
		if in.Steps != nil {
			sc.Steps = *in.Steps
		}
		if in.Arrival != nil {
			sc.Arrival = *in.Arrival
		}
	})
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	s.changed()
	s.getScenario(w, r)
}

func (s *Server) resetScenario(w http.ResponseWriter, r *http.Request) {
	_ = s.Store.Update(func(sc *config.Scenario) {
		sc.Apps = map[string]config.AppOv{}
		sc.APIs = map[string]config.APIOv{}
	})
	s.changed()
	jsonOut(w, map[string]any{"ok": true})
}

func (s *Server) exportScenario(w http.ResponseWriter, r *http.Request) {
	sc := s.Store.Scenario()
	if name := r.PathValue("name"); name != "" {
		s.Store.mu.Lock()
		v := s.Store.Saved[name]
		s.Store.mu.Unlock()
		if v == nil {
			fail(w, 404, "no scenario %q", name)
			return
		}
		sc = v.Clone()
	}
	b, _ := yaml.Marshal(sc)
	w.Header().Set("Content-Type", "text/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="`+sc.Name+`.yaml"`)
	w.Write(b)
}

func (s *Server) listScenarios(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	defer s.Store.mu.Unlock()
	out := []map[string]any{}
	for _, n := range s.Store.savedNamesLocked() {
		v := s.Store.Saved[n]
		out = append(out, map[string]any{"name": n, "profile": v.Profile, "multiplier": v.Multiplier, "duration": v.Duration, "appOverrides": len(v.Apps), "apiOverrides": len(v.APIs)})
	}
	jsonOut(w, out)
}

func (s *Server) saveScenario(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		fail(w, 400, "give a name")
		return
	}
	s.Store.mu.Lock()
	c := s.Store.Working.Clone()
	c.Name = in.Name
	s.Store.Saved[in.Name] = c
	s.Store.Working.Name = in.Name
	err := s.Store.saveLocked()
	s.Store.mu.Unlock()
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	jsonOut(w, map[string]any{"ok": true})
}

func (s *Server) importScenario(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	sc, err := config.ParseScenario(b)
	if err != nil {
		fail(w, 400, "scenario: %v", err)
		return
	}
	for id := range sc.Apps {
		if s.M.ByID[id] == nil {
			fail(w, 400, "scenario: unknown app %q", id)
			return
		}
	}
	for k := range sc.APIs {
		app, api, _ := strings.Cut(k, ".")
		if a := s.M.ByID[app]; a == nil || a.ByID[api] == nil {
			fail(w, 400, "scenario: unknown api %q", k)
			return
		}
	}
	if n := r.URL.Query().Get("name"); n != "" {
		sc.Name = n
	}
	s.Store.mu.Lock()
	s.Store.Saved[sc.Name] = sc
	if r.URL.Query().Get("load") == "1" {
		s.Store.Working = sc.Clone()
	}
	err = s.Store.saveLocked()
	s.Store.mu.Unlock()
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	s.changed()
	jsonOut(w, map[string]any{"ok": true, "name": sc.Name})
}

func (s *Server) loadScenario(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.Store.mu.Lock()
	v := s.Store.Saved[name]
	if v != nil {
		s.Store.Working = v.Clone()
	}
	var err error
	if v != nil {
		err = s.Store.saveLocked()
	}
	s.Store.mu.Unlock()
	if v == nil {
		fail(w, 404, "no scenario %q", name)
		return
	}
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	s.changed()
	jsonOut(w, map[string]any{"ok": true})
}

func (s *Server) deleteScenario(w http.ResponseWriter, r *http.Request) {
	s.Store.mu.Lock()
	delete(s.Store.Saved, r.PathValue("name"))
	err := s.Store.saveLocked()
	s.Store.mu.Unlock()
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	jsonOut(w, map[string]any{"ok": true})
}

// ---- clusters

func (s *Server) getClusters(w http.ResponseWriter, r *http.Request) {
	type cl struct {
		config.Cluster
		HasURI     bool   `json:"hasUri"`
		URIMasked  string `json:"uriMasked"`
		HasMonitor bool   `json:"hasMonitorUri"`
		Apps       int    `json:"apps"`
		Limit      int    `json:"limit"`
	}
	var out []cl
	for _, c := range s.Cfg.ClusterList() {
		n := 0
		for _, a := range s.M.Apps {
			if s.Cfg.ClusterOf(a.ID) == c.ID {
				n++
			}
		}
		out = append(out, cl{Cluster: c, HasURI: c.URI != "", URIMasked: host.Mask(c.URI), HasMonitor: c.MonitorURI != "", Apps: n, Limit: s.Cfg.ClusterLimit(c.ID)})
	}
	jsonOut(w, map[string]any{"clusters": out, "rules": s.Cfg.RuleList()})
}

func (s *Server) putClusters(w http.ResponseWriter, r *http.Request) {
	if s.Runner.Running() {
		fail(w, 409, "clusters cannot be changed while a run is in progress")
		return
	}
	var in struct {
		Clusters []struct {
			config.Cluster
			URI        string `json:"uri"`
			MonitorURI string `json:"monitorUri"`
		} `json:"clusters"`
		Rules []config.Rule `json:"rules"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, 400, "bad JSON: %v", err)
		return
	}
	if len(in.Clusters) == 0 {
		fail(w, 400, "define at least one cluster")
		return
	}
	var cl []config.Cluster
	uris, mons := map[string]string{}, map[string]string{}
	seen := map[string]bool{}
	for _, c := range in.Clusters {
		if c.ID == "" || seen[c.ID] {
			fail(w, 400, "cluster ids must be unique and not empty")
			return
		}
		seen[c.ID] = true
		cl = append(cl, c.Cluster)
		uris[c.ID], mons[c.ID] = c.URI, c.MonitorURI
	}
	if err := s.Store.SetTopology(cl, uris, mons, in.Rules); err != nil {
		fail(w, 500, "%v", err)
		return
	}
	if err := s.Store.ApplyTopology(s.Cfg, s.M.Defs, s.FileClusters, s.FileRules); err != nil {
		fail(w, 400, "%v", err)
		return
	}
	s.Reg.Rebind(s.M, s.Cfg.ClusterOf)
	s.getClusters(w, r)
}

// ---- run

func (s *Server) runStatus(w http.ResponseWriter, r *http.Request) {
	c := s.Runner.Current()
	if c == nil {
		jsonOut(w, map[string]any{"state": "idle"})
		return
	}
	jsonOut(w, c.Status())
}

func (s *Server) runStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Override bool   `json:"override"`
		Explain  bool   `json:"explain"`
	}
	_ = readJSON(r, &in)
	run, err := s.Runner.Start(runner.StartOpts{Scenario: s.Store.Scenario(), Name: in.Name, OverrideBudget: in.Override, Explain: in.Explain})
	if err != nil {
		fail(w, 409, "%v", err)
		return
	}
	jsonOut(w, map[string]any{"id": run.ID})
}

func (s *Server) runStop(w http.ResponseWriter, r *http.Request) {
	if err := s.Runner.Stop(); err != nil {
		fail(w, 409, "%v", err)
		return
	}
	jsonOut(w, map[string]any{"ok": true})
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	sum, err := s.Runner.LoadSummary(r.PathValue("id"))
	if err != nil {
		fail(w, 404, "run not found or not finished")
		return
	}
	jsonOut(w, sum)
}

func (s *Server) runFile(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.PathValue("name")
	if strings.ContainsAny(id+name, "/\\") || strings.Contains(id+name, "..") {
		fail(w, 400, "bad name")
		return
	}
	http.ServeFile(w, r, filepath.Join(s.Cfg.DataDir, "runs", id, name))
}

func (s *Server) runExplain(w http.ResponseWriter, r *http.Request) {
	if s.Explain == nil {
		fail(w, 400, "explain needs the app runtime in this process")
		return
	}
	id := r.PathValue("id")
	sum, err := s.Runner.LoadSummary(id)
	if err != nil {
		fail(w, 404, "run not found")
		return
	}
	var ids []string
	for _, a := range sum.Apps {
		ids = append(ids, a.ID)
	}
	rep, err := s.Explain.Run(r.Context(), ids, id)
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	_ = s.Runner.SaveExplain(id, rep)
	jsonOut(w, rep)
}

func (s *Server) adhocExplain(w http.ResponseWriter, r *http.Request) {
	if s.Explain == nil {
		fail(w, 400, "explain needs the app runtime in this process")
		return
	}
	var in struct {
		Selector string `json:"selector"`
	}
	_ = readJSON(r, &in)
	if in.Selector == "" {
		in.Selector = "default"
	}
	apps, err := seed.Select(s.M.Defs, in.Selector)
	if err != nil {
		fail(w, 400, "%v", err)
		return
	}
	var ids []string
	for _, a := range apps {
		ids = append(ids, a.ID)
	}
	rep, err := s.Explain.Run(r.Context(), ids, "adhoc")
	if err != nil {
		fail(w, 500, "%v", err)
		return
	}
	b, _ := json.MarshalIndent(rep, "", " ")
	_ = os.WriteFile(filepath.Join(s.Cfg.DataDir, "explain-"+time.Now().UTC().Format("20060102-150405")+".json"), b, 0o644)
	jsonOut(w, rep)
}
