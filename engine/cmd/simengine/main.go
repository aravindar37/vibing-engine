// simengine is the Atlas load simulation engine: app runtime, load generator, control plane and web UI in one binary.
//
//	simengine serve -c config.yaml                  run the engine (role from the config: all | api | loadgen)
//	simengine run -c config.yaml -s scenario.yaml   headless: run one scenario, print the result, exit
//	simengine check -c config.yaml                  load the definitions and print what would run
//	simengine smoke -c config.yaml --apps all       call every endpoint once or twice and report failures
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"simengine/internal/atlas"
	"simengine/internal/config"
	"simengine/internal/control"
	"simengine/internal/defs"
	"simengine/internal/explain"
	"simengine/internal/host"
	"simengine/internal/metrics"
	"simengine/internal/model"
	"simengine/internal/runner"
)

func usage() {
	fmt.Fprint(os.Stderr, `simengine serve|run|check -c config.yaml [flags]

  serve   run the engine and the web UI (the role comes from the config: all, api or loadgen)
  run     headless run of one scenario file (-s scenario.yaml), prints the summary and exits
  check   load the definitions and the configuration, print what would run, exit

flags: -c config file (default config.yaml)  -s scenario file (run)  --stub  --listen addr  --role all|api|loadgen  --explain (run)
`)
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("c", "config.yaml", "config file")
	scPath := fs.String("s", "", "scenario file (run)")
	stub := fs.Bool("stub", false, "answer without touching MongoDB (calibration)")
	listen := fs.String("listen", "", "override listen address")
	role := fs.String("role", "", "override role")
	smApps := fs.String("apps", "all", "smoke: apps to call")
	smWrites := fs.String("writes", "", "smoke: apps for which write endpoints are called too")
	smN := fs.Int("n", 2, "smoke: calls per endpoint")
	doExplain := fs.Bool("explain", false, "run explain checks after the run (run)")
	fs.Parse(os.Args[2:])
	if cmd != "serve" && cmd != "run" && cmd != "check" && cmd != "smoke" {
		usage()
		os.Exit(2)
	}

	cfg, err := config.Load(*cfgPath)
	fatal(err)
	if *stub {
		cfg.Stub = true
	}
	if *listen != "" {
		cfg.Listen = *listen
		cfg.APIURL = ""
		cfg.Role = orDefault(*role, cfg.Role)
		cfgDefaultsAfterListen(cfg)
	}
	if *role != "" {
		cfg.Role = *role
	}
	if cfg.Role != "all" && cfg.Role != "api" && cfg.Role != "loadgen" {
		fatal(fmt.Errorf("role must be all, api or loadgen"))
	}
	d, err := defs.Load(cfg.Defs)
	fatal(err)
	anchorStr := cfg.Anchor
	if anchorStr == "" {
		anchorStr = d.AnchorDefault
	}
	anchor, err := time.Parse(time.RFC3339, anchorStr)
	fatal(err)
	m, err := model.Build(d, cfg.Scale, anchor)
	fatal(err)

	store, err := control.OpenStore(cfg.DataDir)
	fatal(err)
	fileClusters, fileRules := cfg.ClusterList(), cfg.RuleList()
	if len(fileClusters) == 0 {
		fileClusters, fileRules = cfg.Clusters, cfg.Rules
	}
	fatal(store.ApplyTopology(cfg, d, fileClusters, fileRules))

	if cmd == "check" {
		check(cfg, m, store)
		return
	}

	reg := runner.NewRegistry(m, cfg.ClusterOf)
	var h *host.Host
	var hosting runner.Hosting
	if cfg.Role == "loadgen" {
		hosting = runner.NewRemoteHost(cfg.APIURL, cfg.Token)
	} else {
		h, err = host.New(cfg, m)
		fatal(err)
		h.StatsFor = func(id string) *metrics.Stats { return reg.Apps[id] }
		h.URIOverride = store.AppURI
		h.Scenario = store.Scenario
		hosting = h
	}
	rn := runner.New(cfg, m, hosting, reg, cfg.ClusterOf, store.Scenario)
	rn.Log = log.Printf
	rn.Collector = atlas.New(cfg)
	var ex *explain.Explainer
	if h != nil {
		ex = &explain.Explainer{Host: h, M: m}
		rn.Explain = ex
	}
	srv := &control.Server{Cfg: cfg, M: m, Store: store, Host: h, Runner: rn, Reg: reg, Explain: ex, FileClusters: fileClusters, FileRules: fileRules}
	mux := http.NewServeMux()
	srv.Register(mux)
	if h != nil {
		h.Register(mux)
		h.RegisterInternal(mux, cfg.Token)
	}
	hs := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Printf("simengine role=%s listening on http://%s  apps=%d endpoints=%d stub=%v data=%s", cfg.Role, cfg.Listen, len(m.Apps), countAPIs(m), cfg.Stub, cfg.DataDir)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	if cmd == "smoke" {
		time.Sleep(300 * time.Millisecond)
		if h == nil {
			fatal(fmt.Errorf("smoke needs role all or api"))
		}
		if !smoke(h, m, cfg.APIURL, *smApps, *smWrites, *smN) {
			os.Exit(1)
		}
		return
	}
	if cmd == "run" {
		sc := store.Scenario()
		if *scPath != "" {
			raw, err := os.ReadFile(*scPath)
			fatal(err)
			sc, err = config.ParseScenario(raw)
			fatal(err)
			fatal(store.Update(func(w *config.Scenario) { *w = *sc }))
		}
		time.Sleep(300 * time.Millisecond)
		run, err := rn.Start(runner.StartOpts{Scenario: sc, Explain: *doExplain})
		fatal(err)
		log.Printf("run %s started (%s total)", run.ID, sc.TotalDuration())
		go func() { <-sig; log.Printf("interrupt: stopping run"); _ = rn.Stop() }()
		tick := time.NewTicker(10 * time.Second)
		finished := make(chan struct{})
		go func() { run.Wait(); close(finished) }()
	loop:
		for {
			select {
			case <-tick.C:
				st := run.Status()
				rec := st["recent"].(map[string]any)
				log.Printf("%s %s mult=%.2f rps=%.0f p50=%.1fms p99=%.1fms err=%.2f%% inflight=%d conns=%d", run.State(), run.Phase(), st["mult"], rec["rps"], rec["p50"], rec["p99"], 100*rec["errRate"].(float64), run.Inflight(), st["conns"])
			case <-finished:
				break loop
			}
		}
		sum, err := rn.LoadSummary(run.ID)
		fatal(err)
		g := sum.Global
		fmt.Printf("\nrun %s: %s %s\n  requests %d  errors %d (%.2f%%)  dropped %d  skipped %d  rps %.1f (target %.0f)\n  latency ms: p50 %.1f  p95 %.1f  p99 %.1f  max %.1f   db p50 %.1f p99 %.1f   lag p99 %.1f\n  files: %s/runs/%s/\n",
			sum.ID, sum.State, sum.Reason, g.Req, g.Err, 100*g.ErrRate, g.Dropped, g.Skipped, g.RPS, sum.TargetTPS*sc.Multiplier, g.P50, g.P95, g.P99, g.Max, g.DBP50, g.DBP99, g.LagP99, cfg.DataDir, sum.ID)
		for k, v := range g.Classes {
			fmt.Printf("  error class %s: %d\n", k, v)
		}
		if sum.State != "done" {
			os.Exit(1)
		}
		return
	}

	select {
	case <-sig:
		log.Printf("shutting down")
		_ = rn.Stop()
		time.Sleep(2 * time.Second)
	case err := <-errc:
		fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = hs.Shutdown(ctx)
}

func orDefault(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func cfgDefaultsAfterListen(cfg *config.Config) {
	host := cfg.Listen
	if len(host) > 0 && host[0] == ':' {
		host = "127.0.0.1" + host
	}
	cfg.APIURL = "http://" + host
}

func countAPIs(m *model.Model) int {
	n := 0
	for _, a := range m.Apps {
		n += len(a.APIs)
	}
	return n
}

func check(cfg *config.Config, m *model.Model, store *control.Store) {
	sc := store.Scenario()
	plan := runner.BuildPlan(m, sc)
	fmt.Printf("definitions: %d apps, %d endpoints, anchor %s, data scale %g\n", len(m.Apps), countAPIs(m), m.Anchor.Format(time.RFC3339), m.Scale)
	fmt.Printf("role %s, listen %s, api url %s, stub %v\n", cfg.Role, cfg.Listen, cfg.APIURL, cfg.Stub)
	for _, c := range cfg.ClusterList() {
		n := 0
		for _, a := range m.Apps {
			if cfg.ClusterOf(a.ID) == c.ID {
				n++
			}
		}
		fmt.Printf("cluster %s (%s, %s): %d apps, connection limit %d, uri set: %v\n", c.ID, c.Name, c.Tier, n, cfg.ClusterLimit(c.ID), c.URI != "")
	}
	fmt.Printf("scenario %q: %d apps ON (%d active), %d APIs with traffic, %.0f requests/s at multiplier 1\n", sc.Name, plan.OnApps, len(plan.ActiveApps), len(plan.Rates), plan.AggTPS)
	for cl, b := range runner.New(cfg, m, nil, nil, cfg.ClusterOf, store.Scenario).Budget(plan) {
		fmt.Printf("planned connections on %s: %d of %d\n", cl, b[0], b[1])
	}
	nURL, nOps := 0, 0
	for _, id := range plan.ActiveApps {
		switch sc.Apps[id].SecondaryReads {
		case "url":
			nURL++
		case "ops":
			nOps++
		}
	}
	if nURL+nOps > 0 {
		mode, err := cfg.ReadMode(sc)
		if err == nil {
			err = runner.ValidateSecondary(cfg, m, sc)
		}
		if err != nil {
			fmt.Printf("secondary reads: INVALID: %v\n", err)
		} else {
			fmt.Printf("secondary reads (%s): %d apps in the connection string, %d apps per operation, of %d active apps; classification OK\n", mode, nURL, nOps, len(plan.ActiveApps))
		}
	}
}
