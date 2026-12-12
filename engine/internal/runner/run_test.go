package runner

import (
	"net"
	"net/http"
	"testing"
	"time"

	"simengine/internal/config"
	"simengine/internal/defs"
	"simengine/internal/host"
	"simengine/internal/metrics"
	"simengine/internal/model"
)

func testModel(t *testing.T) (*config.Config, *model.Model) {
	t.Helper()
	d, err := defs.Load("../../../app-definitions.json")
	if err != nil {
		t.Fatal(err)
	}
	anchor, _ := time.Parse(time.RFC3339, d.AnchorDefault)
	m, err := model.Build(d, 1, anchor)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Stub: true, DataDir: t.TempDir()}
	cfg.Clusters = []config.Cluster{{ID: "c1", Tier: "M10"}}
	cfg.Rules = nil
	cfgDefaults(cfg)
	assign := map[string]string{}
	for _, a := range d.Apps {
		assign[a.ID] = "c1"
	}
	cfg.SetTopology(cfg.Clusters, nil, assign)
	return cfg, m
}

func cfgDefaults(c *config.Config) {
	c.Pool.Max, c.Pool.Min, c.Pool.MaxTimeMS, c.Pool.OpenPerSec, c.Pool.ResultLimit = 5, 1, 5000, 1000, 100
	c.Pool.CloseGrace = config.Dur(time.Second)
	c.SlowMS, c.Sample, c.MaxInflight, c.WarnTPS = 100, 0.5, 2000, 2000
}

func TestPlanDefaults(t *testing.T) {
	_, m := testModel(t)
	sc := config.DefaultScenario()
	p := BuildPlan(m, sc)
	if len(p.ActiveApps) != 100 || len(p.Rates) != 789 || p.AggTPS != 789 {
		t.Fatalf("default plan: %d apps, %d APIs, %.0f tps", len(p.ActiveApps), len(p.Rates), p.AggTPS)
	}
	// switching one app off and setting an API to 0 tps
	off := false
	zero := 0.0
	app := p.ActiveApps[0]
	sc.Apps[app] = config.AppOv{Enabled: &off}
	p2 := BuildPlan(m, sc)
	if len(p2.ActiveApps) != 99 {
		t.Fatalf("app off: %d active", len(p2.ActiveApps))
	}
	// all APIs of an app at 0 tps: the app is ON but not active
	a := m.ByID[p2.ActiveApps[0]]
	for _, api := range a.APIs {
		sc.APIs[APIKey(a.ID, api.ID)] = config.APIOv{TPS: &zero}
	}
	p3 := BuildPlan(m, sc)
	if len(p3.ActiveApps) != 98 || p3.OnApps != 99 {
		t.Fatalf("zero tps: active %d on %d", len(p3.ActiveApps), p3.OnApps)
	}
	// an XL app can be switched on
	on := true
	sc.Apps["app-0269"] = config.AppOv{Enabled: &on}
	if p4 := BuildPlan(m, sc); len(p4.ActiveApps) != 99 {
		t.Fatalf("xl on: %d", len(p4.ActiveApps))
	}
}

func TestProfiles(t *testing.T) {
	sc := &config.Scenario{Profile: "ramp", Multiplier: 4, Warmup: config.Dur(10 * time.Second), Ramp: config.Dur(40 * time.Second), Duration: config.Dur(60 * time.Second)}
	if m, ph := sc.MultiplierAt(5 * time.Second); m != 0 || ph != "warmup" {
		t.Fatal(m, ph)
	}
	if m, _ := sc.MultiplierAt(30 * time.Second); m < 1.9 || m > 2.1 {
		t.Fatal(m)
	}
	if m, ph := sc.MultiplierAt(60 * time.Second); m != 4 || ph != "hold" {
		t.Fatal(m, ph)
	}
	st := &config.Scenario{Profile: "step", Warmup: config.Dur(5 * time.Second), Steps: []config.Step{{Multiplier: 0.5, Hold: config.Dur(10 * time.Second)}, {Multiplier: 2, Hold: config.Dur(10 * time.Second)}}}
	if m, _ := st.MultiplierAt(8 * time.Second); m != 0.5 {
		t.Fatal(m)
	}
	if m, _ := st.MultiplierAt(18 * time.Second); m != 2 {
		t.Fatal(m)
	}
	if st.TotalDuration() != 25*time.Second {
		t.Fatal(st.TotalDuration())
	}
}

// An end-to-end run with the app runtime in stub mode: real HTTP, real routes, no MongoDB.
func TestStubRunEndToEnd(t *testing.T) {
	cfg, m := testModel(t)
	h, err := host.New(cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(ln, mux)
	defer ln.Close()
	cfg.APIURL = "http://" + ln.Addr().String()

	reg := NewRegistry(m, cfg.ClusterOf)
	h.StatsFor = func(id string) *metrics.Stats { return reg.Apps[id] }
	sc := config.DefaultScenario()
	sc.Warmup, sc.Duration, sc.Multiplier = config.Dur(time.Second), config.Dur(4*time.Second), 2
	rn := New(cfg, m, h, reg, cfg.ClusterOf, func() *config.Scenario { return sc.Clone() })
	run, err := rn.Start(StartOpts{Scenario: sc})
	if err != nil {
		t.Fatal(err)
	}
	run.Wait()
	s, err := rn.LoadSummary(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := 789.0 * 2
	if s.State != "done" || s.Global.Err != 0 || s.Global.Dropped != 0 {
		t.Fatalf("state %s err %d dropped %d (%s)", s.State, s.Global.Err, s.Global.Dropped, s.Reason)
	}
	if s.Global.RPS < want*0.8 || s.Global.RPS > want*1.2 {
		t.Fatalf("achieved %.0f req/s, target %.0f", s.Global.RPS, want)
	}
	if len(s.Apps) != 100 || len(s.Rollups["index"]) != 2 {
		t.Fatalf("report: %d apps, %d index rows", len(s.Apps), len(s.Rollups["index"]))
	}
}
