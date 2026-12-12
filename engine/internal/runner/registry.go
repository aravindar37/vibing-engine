// Package runner is the load generator and run lifecycle: open-loop rate loops per API, profiles, guards,
// windows, request log and run reports.
package runner

import (
	"fmt"
	"sort"
	"sync"

	"simengine/internal/config"
	"simengine/internal/metrics"
	"simengine/internal/model"
)

// Registry holds the statistics entities of the engine: global, per cluster, per app and per API.
type Registry struct {
	Global   *metrics.Stats
	Clusters map[string]*metrics.Stats
	Apps     map[string]*metrics.Stats
	APIs     map[string]*metrics.Stats // key "app.api"
	targets  map[string]*metrics.Target
	mu       sync.Mutex
}

func APIKey(app, api string) string { return app + "." + api }

func NewRegistry(m *model.Model, clusterOf func(string) string) *Registry {
	r := &Registry{Global: metrics.NewStats(), Clusters: map[string]*metrics.Stats{}, Apps: map[string]*metrics.Stats{},
		APIs: map[string]*metrics.Stats{}, targets: map[string]*metrics.Target{}}
	for _, a := range m.Apps {
		cl := clusterOf(a.ID)
		if r.Clusters[cl] == nil {
			r.Clusters[cl] = metrics.NewStats()
		}
		r.Apps[a.ID] = metrics.NewStats()
		for _, api := range a.APIs {
			st := metrics.NewStats()
			k := APIKey(a.ID, api.ID)
			r.APIs[k] = st
			r.targets[k] = &metrics.Target{API: st, App: r.Apps[a.ID], Cluster: r.Clusters[cl], Global: r.Global}
		}
	}
	return r
}

func (r *Registry) Target(app, api string) *metrics.Target { return r.targets[APIKey(app, api)] }

func (r *Registry) all() []*metrics.Stats {
	out := []*metrics.Stats{r.Global}
	for _, s := range r.Clusters {
		out = append(out, s)
	}
	for _, s := range r.Apps {
		out = append(out, s)
	}
	for _, s := range r.APIs {
		out = append(out, s)
	}
	return out
}

// ResetAll clears every cumulative and window statistic.
func (r *Registry) ResetAll() {
	for _, s := range r.all() {
		s.Reset()
	}
}

// ---- plan: the scenario applied to the definitions

type APIRate struct {
	App     *model.App
	API     *model.API
	Key     string
	TPS     float64
	Arrival string
}

type Plan struct {
	Rates      []APIRate
	ActiveApps []string // apps whose switch is ON with at least one API above 0 tps
	OnApps     int      // switch ON (active or not)
	AggTPS     float64  // sum of TPS (multiplier 1)
}

// AppOn is the effective switch of an app: the scenario override, else the definitions' default.
func AppOn(sc *config.Scenario, a *model.App) bool {
	if ov, ok := sc.Apps[a.ID]; ok && ov.Enabled != nil {
		return *ov.Enabled
	}
	return a.Def.On
}

// APIEffective returns tps, enabled and arrival of one API (defaults: 1 tps, enabled).
func APIEffective(sc *config.Scenario, appID, apiID string) (tps float64, enabled bool, arrival string) {
	tps, enabled, arrival = 1, true, sc.Arrival
	if ov, ok := sc.APIs[APIKey(appID, apiID)]; ok {
		if ov.TPS != nil {
			tps = *ov.TPS
		}
		if ov.Enabled != nil {
			enabled = *ov.Enabled
		}
		if ov.Arrival != "" {
			arrival = ov.Arrival
		}
	}
	if arrival == "" {
		arrival = "constant"
	}
	return
}

func BuildPlan(m *model.Model, sc *config.Scenario) *Plan {
	p := &Plan{}
	for _, a := range m.Apps {
		if !AppOn(sc, a) {
			continue
		}
		p.OnApps++
		n := 0
		for _, api := range a.APIs {
			tps, en, arr := APIEffective(sc, a.ID, api.ID)
			if !en || tps <= 0 {
				continue
			}
			p.Rates = append(p.Rates, APIRate{App: a, API: api, Key: APIKey(a.ID, api.ID), TPS: tps, Arrival: arr})
			p.AggTPS += tps
			n++
		}
		if n > 0 {
			p.ActiveApps = append(p.ActiveApps, a.ID)
		}
	}
	sort.Strings(p.ActiveApps)
	return p
}

// Rebind re-maps apps to cluster statistics after the topology changed (only while no run is in progress).
func (r *Registry) Rebind(m *model.Model, clusterOf func(string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Clusters = map[string]*metrics.Stats{}
	for _, a := range m.Apps {
		cl := clusterOf(a.ID)
		if r.Clusters[cl] == nil {
			r.Clusters[cl] = metrics.NewStats()
		}
		for _, api := range a.APIs {
			k := APIKey(a.ID, api.ID)
			r.targets[k] = &metrics.Target{API: r.APIs[k], App: r.Apps[a.ID], Cluster: r.Clusters[cl], Global: r.Global}
		}
	}
}

// ResetCumulative clears cumulative statistics only (windows keep counting).
func (r *Registry) ResetCumulative() {
	for _, s := range r.all() {
		s.ResetCum()
	}
}

// ValidateSecondary checks that every app that reads from a secondary in the scenario is classified as able to.
func ValidateSecondary(cfg *config.Config, m *model.Model, sc *config.Scenario) error {
	used := false
	for _, ov := range sc.Apps {
		if ov.SecondaryReads != "" {
			used = true
		}
	}
	if !used {
		return nil
	}
	cl, err := cfg.Secondary()
	if err != nil {
		return err
	}
	if cl == nil {
		return fmt.Errorf("the scenario uses secondary_reads but the configuration has no secondary_reads classification file")
	}
	if _, err := cfg.ReadMode(sc); err != nil {
		return err
	}
	ids := make([]string, 0, len(sc.Apps))
	for id := range sc.Apps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		scope := sc.Apps[id].SecondaryReads
		if scope == "" {
			continue
		}
		a := m.ByID[id]
		if a == nil {
			return fmt.Errorf("secondary_reads: unknown app %s", id)
		}
		ids := make([]string, len(a.APIs))
		for i, api := range a.APIs {
			ids[i] = api.ID
		}
		if err := cl.Check(id, a.BP, ids, scope); err != nil {
			return err
		}
	}
	return nil
}
