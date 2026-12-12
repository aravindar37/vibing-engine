package runner

import (
	"bufio"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"simengine/internal/config"
	"simengine/internal/gen"
	"simengine/internal/metrics"
	"simengine/internal/model"
)

// Hosting is the app runtime as seen by the load generator: local (host.Host) or remote (RemoteHost).
type Hosting interface {
	ActivateMany(ctx context.Context, ids []string) map[string]string
	DeactivateMany(ids []string)
	SetRun(id string)
	ResetRunState()
	IsActive(id string) bool
	TotalConns(cluster string) int64
}

// Collector samples the cluster side while a run is going (see package atlas).
type Collector interface {
	Start(runID, dir string)
	Stop() map[string]any
	Latest() map[string]any
}

// Explainer runs explain checks after a run (see package explain).
type Explainer interface {
	Run(ctx context.Context, appIDs []string, anchorRun string) (any, error)
}

type Runner struct {
	Cfg       *config.Config
	M         *model.Model
	Host      Hosting
	Reg       *Registry
	ClusterOf func(string) string
	Scenario  func() *config.Scenario // the live working scenario (a copy)
	Collector Collector
	Explain   Explainer
	DataDir   string
	Log       func(format string, a ...any)

	client *http.Client
	mu     sync.Mutex
	cur    *Run
}

func New(cfg *config.Config, m *model.Model, h Hosting, reg *Registry, clusterOf func(string) string, sc func() *config.Scenario) *Runner {
	return &Runner{Cfg: cfg, M: m, Host: h, Reg: reg, ClusterOf: clusterOf, Scenario: sc, DataDir: cfg.DataDir,
		client: newClient(cfg.MaxInflight), Log: func(string, ...any) {}}
}

type StartOpts struct {
	Scenario       *config.Scenario
	Name           string
	OverrideBudget bool
	Explain        bool
}

type Point struct {
	T        int     `json:"t"` // seconds since start
	RPS      float64 `json:"rps"`
	P50      float64 `json:"p50"`
	P95      float64 `json:"p95"`
	P99      float64 `json:"p99"`
	ErrRate  float64 `json:"errRate"`
	Mult     float64 `json:"mult"`
	Inflight int64   `json:"inflight"`
	Dropped  uint64  `json:"dropped"`
	Conns    int64   `json:"conns"`
}

type Run struct {
	rn       *Runner
	ID, Name string
	Started  time.Time
	Ended    time.Time
	Scenario *config.Scenario
	Opts     StartOpts
	base     string

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	state       atomic.Value // string
	phase       atomic.Value // string
	reason      atomic.Value // string
	multBits    atomic.Uint64
	heldMult    atomic.Uint64
	holding     atomic.Bool
	measureTo   atomic.Int64 // unix nanos when the loops were stopped (end of the measured window)
	measureFrom atomic.Int64 // unix nanos when cumulative stats were reset (end of warm-up)
	inflight    atomic.Int64
	sem         chan struct{}
	logCh       chan []byte
	logDropped  atomic.Uint64
	dir         string

	lmu     sync.Mutex
	loops   map[string]*loop
	opening map[string]bool
	closing map[string]bool
	failed  map[string]string

	hmu        sync.Mutex
	history    []Point
	last5      []*metrics.Set
	topAt      time.Time
	topCache   map[string]any
	violations int
	okStreak   int

	summary *Summary
}

func (r *Run) mult() float64 { return math.Float64frombits(r.multBits.Load()) }

func (r *Run) State() string  { return r.state.Load().(string) }
func (r *Run) Phase() string  { return r.phase.Load().(string) }
func (r *Run) Reason() string { return r.reason.Load().(string) }

var reName = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// Current returns the run in progress (or the last finished one in this process), or nil.
func (rn *Runner) Current() *Run {
	rn.mu.Lock()
	defer rn.mu.Unlock()
	return rn.cur
}

func (rn *Runner) Running() bool {
	c := rn.Current()
	return c != nil && (c.State() == "opening" || c.State() == "running" || c.State() == "stopping")
}

// Budget returns planned connections per cluster (active apps x max pool) against the cluster limit.
func (rn *Runner) Budget(plan *Plan) map[string][2]int {
	out := map[string][2]int{}
	for _, id := range plan.ActiveApps {
		cl := rn.ClusterOf(id)
		v := out[cl]
		v[0] += int(rn.Cfg.Pool.Max)
		v[1] = rn.Cfg.ClusterLimit(cl)
		out[cl] = v
	}
	return out
}

func (rn *Runner) Start(o StartOpts) (*Run, error) {
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if rn.cur != nil && (rn.cur.State() == "opening" || rn.cur.State() == "running" || rn.cur.State() == "stopping") {
		return nil, fmt.Errorf("a run is already in progress (%s)", rn.cur.ID)
	}
	sc := o.Scenario.Clone()
	if err := ValidateSecondary(rn.Cfg, rn.M, sc); err != nil {
		return nil, err
	}
	plan := BuildPlan(rn.M, sc)
	if len(plan.ActiveApps) == 0 {
		return nil, fmt.Errorf("no active apps: switch at least one app ON and give an API tps above 0")
	}
	if sc.Profile == "step" && len(sc.Steps) == 0 {
		return nil, fmt.Errorf("profile step needs steps")
	}
	if !o.OverrideBudget {
		for cl, b := range rn.Budget(plan) {
			if b[0] > b[1] {
				return nil, fmt.Errorf("planned connections on cluster %s: %d (active apps x pool size %d) exceed the limit %d; reduce apps or override", cl, b[0], rn.Cfg.Pool.Max, b[1])
			}
		}
	}
	name := o.Name
	if name == "" {
		name = sc.Name
	}
	id := time.Now().UTC().Format("20060102-150405") + "-" + reName.ReplaceAllString(name, "_")
	r := &Run{rn: rn, ID: id, Name: name, Started: time.Now().UTC(), Scenario: sc, Opts: o, base: rn.Cfg.APIURL,
		done: make(chan struct{}), loops: map[string]*loop{}, opening: map[string]bool{}, closing: map[string]bool{}, failed: map[string]string{},
		sem: make(chan struct{}, rn.Cfg.MaxInflight), logCh: make(chan []byte, 16384)}
	r.dir = filepath.Join(rn.DataDir, "runs", id)
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return nil, err
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.state.Store("opening")
	r.phase.Store("opening pools")
	r.reason.Store("")
	rn.cur = r
	go r.main(plan)
	return r, nil
}

func (rn *Runner) Stop() error {
	c := rn.Current()
	if c == nil || !rn.Running() {
		return fmt.Errorf("no run in progress")
	}
	c.reason.CompareAndSwap("", "stopped by user")
	c.cancel()
	return nil
}

// Reconcile applies edits of the working scenario to the run in progress (rates, switches), without restart.
func (rn *Runner) Reconcile() {
	if c := rn.Current(); c != nil && c.State() == "running" {
		c.reconcile()
	}
}

type writers struct {
	global, cluster, api *csv.Writer
	files                []*os.File
}

func (r *Run) openWriters() (*writers, error) {
	w := &writers{}
	mk := func(name string, header []string) (*csv.Writer, error) {
		f, err := os.Create(filepath.Join(r.dir, name))
		if err != nil {
			return nil, err
		}
		w.files = append(w.files, f)
		cw := csv.NewWriter(f)
		cw.Write(header)
		return cw, nil
	}
	var err error
	if w.global, err = mk("global_1s.csv", []string{"ts", "t", "phase", "mult", "req", "err", "skipped", "dropped", "rps", "p50_ms", "p95_ms", "p99_ms", "db_p50_ms", "db_p99_ms", "lag_p99_ms", "inflight", "conns", "active_apps"}); err != nil {
		return nil, err
	}
	if w.cluster, err = mk("cluster_1s.csv", []string{"ts", "t", "cluster", "req", "err", "rps", "p50_ms", "p95_ms", "p99_ms"}); err != nil {
		return nil, err
	}
	if w.api, err = mk("api_5s.csv", []string{"ts", "t", "app", "api", "req", "err", "skipped", "dropped", "rps", "p50_ms", "p95_ms", "p99_ms", "db_p50_ms", "db_p99_ms", "lag_p99_ms", "docs", "bytes"}); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *writers) close() {
	for _, c := range []*csv.Writer{w.global, w.cluster, w.api} {
		c.Flush()
	}
	for _, f := range w.files {
		f.Close()
	}
}

func f2(x float64) string { return strconv.FormatFloat(x, 'f', 3, 64) }

func (r *Run) logWriter(wg *sync.WaitGroup) {
	defer wg.Done()
	f, err := os.Create(filepath.Join(r.dir, "requests.ndjson"))
	if err != nil {
		return
	}
	defer f.Close()
	bw := bufio.NewWriterSize(f, 1<<20)
	defer bw.Flush()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case b, ok := <-r.logCh:
			if !ok {
				return
			}
			bw.Write(b)
		case <-tick.C:
			bw.Flush()
		}
	}
}

func (r *Run) main(plan *Plan) {
	rn := r.rn
	defer close(r.done)
	var lwg sync.WaitGroup
	lwg.Add(1)
	go r.logWriter(&lwg)
	w, err := r.openWriters()
	if err != nil {
		r.fail(err)
		return
	}
	defer w.close()

	rn.Reg.ResetAll()
	rn.Host.ResetRunState()
	rn.Host.SetRun(r.ID)
	if rn.Collector != nil {
		rn.Collector.Start(r.ID, r.dir)
	}
	rn.Log("run %s: opening %d pools", r.ID, len(plan.ActiveApps))
	r.lmu.Lock()
	for _, id := range plan.ActiveApps {
		r.opening[id] = true
	}
	r.lmu.Unlock()
	errs := rn.Host.ActivateMany(r.ctx, plan.ActiveApps)
	r.lmu.Lock()
	for id := range r.opening {
		delete(r.opening, id)
	}
	for id, e := range errs {
		r.failed[id] = e
	}
	r.lmu.Unlock()
	if r.ctx.Err() != nil {
		r.finish(w, &lwg, "aborted")
		return
	}
	if len(errs) == len(plan.ActiveApps) {
		r.reason.Store("no pool could be opened: " + firstVal(errs))
		r.finish(w, &lwg, "failed")
		return
	}

	t0 := time.Now()
	r.state.Store("running")
	sc := r.Scenario
	total := sc.TotalDuration()
	r.setMult(sc.MultiplierAt(0))
	r.reconcile()

	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	warmDone := sc.Warmup.D() == 0
	if warmDone {
		r.measureFrom.Store(time.Now().UnixNano())
	}
	n := 0
	lastWin := time.Now()
	for {
		select {
		case <-r.ctx.Done():
			r.finish(w, &lwg, "aborted")
			return
		case <-tick.C:
		}
		el := time.Since(t0)
		m, phase := sc.MultiplierAt(el)
		live := rn.Scenario()
		if sc.Profile == "steady" && live != nil {
			m = live.Multiplier // the global multiplier can be changed live during a steady run
		}
		if r.holding.Load() {
			m = math.Float64frombits(r.heldMult.Load())
			phase += " (held by guard)"
		}
		r.setMultV(m)
		r.phase.Store(phase)
		if !warmDone && el >= sc.Warmup.D() {
			warmDone = true
			rn.Reg.ResetCumulative()
			r.measureFrom.Store(time.Now().UnixNano())
		}
		n++
		if n%5 == 0 { // 1 s
			now := time.Now()
			r.rotate(w, el, n%25 == 0, now.Sub(lastWin))
			lastWin = now
			if n%25 == 0 {
				r.guard()
			}
		}
		if el >= total {
			r.finish(w, &lwg, "done")
			return
		}
	}
}

func firstVal(m map[string]string) string {
	for _, v := range m {
		return v
	}
	return ""
}

func (r *Run) setMult(m float64, _ string) { r.multBits.Store(math.Float64bits(m)) }
func (r *Run) setMultV(m float64)          { r.multBits.Store(math.Float64bits(m)) }

func (r *Run) fail(err error) {
	r.reason.Store(err.Error())
	r.state.Store("failed")
	r.Ended = time.Now().UTC()
}

// reconcile starts, updates and stops rate loops and pools to match the working scenario.
func (r *Run) reconcile() {
	rn := r.rn
	sc := rn.Scenario()
	plan := BuildPlan(rn.M, sc)
	want := map[string]bool{}
	for _, id := range plan.ActiveApps {
		want[id] = true
	}
	r.lmu.Lock()
	defer r.lmu.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	var toOpen []string
	for id := range want {
		if rn.Host.IsActive(id) || r.opening[id] || r.closing[id] {
			continue
		}
		if _, bad := r.failed[id]; bad {
			continue
		}
		r.opening[id] = true
		toOpen = append(toOpen, id)
	}
	seen := map[string]bool{}
	for _, rt := range plan.Rates {
		if !rn.Host.IsActive(rt.App.ID) || r.closing[rt.App.ID] {
			continue
		}
		seen[rt.Key] = true
		if l, ok := r.loops[rt.Key]; ok {
			l.set(rt.TPS, rt.Arrival)
			continue
		}
		l := &loop{run: r, app: rt.App, api: rt.API, key: rt.Key, target: rn.Reg.Target(rt.App.ID, rt.API.ID), stop: make(chan struct{}),
			rnd: gen.NewSplitMix64(gen.Seed("loop", r.ID, rt.Key))}
		l.set(rt.TPS, rt.Arrival)
		r.loops[rt.Key] = l
		go l.run_()
	}
	closeApps := map[string]bool{}
	for k, l := range r.loops {
		if !seen[k] {
			close(l.stop)
			delete(r.loops, k)
			if !want[l.app.ID] {
				closeApps[l.app.ID] = true
			}
		}
	}
	var toClose []string
	for id := range closeApps {
		if !r.closing[id] {
			r.closing[id] = true
			toClose = append(toClose, id)
		}
	}
	if len(toOpen) > 0 {
		go func() {
			errs := rn.Host.ActivateMany(r.ctx, toOpen)
			r.lmu.Lock()
			for _, id := range toOpen {
				delete(r.opening, id)
			}
			for id, e := range errs {
				r.failed[id] = e
			}
			r.lmu.Unlock()
			r.reconcile()
		}()
	}
	if len(toClose) > 0 {
		go func() {
			rn.Host.DeactivateMany(toClose)
			r.lmu.Lock()
			for _, id := range toClose {
				delete(r.closing, id)
			}
			r.lmu.Unlock()
		}()
	}
}

// rotate finishes the 1 s windows (global, clusters) and, every fifth call, the 5 s windows (apps, APIs).
func (r *Run) rotate(w *writers, el time.Duration, five bool, dt time.Duration) {
	rn := r.rn
	ts := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	t := strconv.Itoa(int(el.Seconds()))
	secs := math.Max(dt.Seconds(), 0.001)
	g := rn.Reg.Global.Rotate()
	s := g.Summary()
	phase := r.Phase()
	conns := rn.Host.TotalConns("")
	active := r.activeCount()
	w.global.Write([]string{ts, t, phase, f2(r.mult()), u(s.Req), u(s.Err), u(s.Skipped), u(s.Dropped), f2(float64(s.Req) / secs),
		f2(s.ClientP50), f2(s.ClientP95), f2(s.ClientP99), f2(s.DBP50), f2(s.DBP99), f2(s.LagP99), strconv.FormatInt(r.inflight.Load(), 10), strconv.FormatInt(conns, 10), strconv.Itoa(active)})
	cl := make([]string, 0, len(rn.Reg.Clusters))
	for id := range rn.Reg.Clusters {
		cl = append(cl, id)
	}
	sort.Strings(cl)
	for _, id := range cl {
		cs := rn.Reg.Clusters[id].Rotate().Summary()
		if cs.Req == 0 {
			continue
		}
		w.cluster.Write([]string{ts, t, id, u(cs.Req), u(cs.Err), f2(float64(cs.Req) / secs), f2(cs.ClientP50), f2(cs.ClientP95), f2(cs.ClientP99)})
	}
	w.global.Flush()
	w.cluster.Flush()

	r.hmu.Lock()
	r.last5 = append(r.last5, g)
	if len(r.last5) > 5 {
		r.last5 = r.last5[1:]
	}
	r.history = append(r.history, Point{T: int(el.Seconds()), RPS: float64(s.Req) / secs, P50: s.ClientP50, P95: s.ClientP95, P99: s.ClientP99,
		ErrRate: ratio(s.Err, s.Req), Mult: r.mult(), Inflight: r.inflight.Load(), Dropped: s.Dropped, Conns: conns})
	if len(r.history) > 3600 {
		r.history = r.history[len(r.history)-3600:]
	}
	r.hmu.Unlock()

	if five {
		for k, st := range rn.Reg.APIs {
			set := st.Rotate()
			if set.Req.Load() == 0 && set.Dropped.Load() == 0 {
				continue
			}
			app, api, _ := strings.Cut(k, ".")
			ws := set.Summary()
			w.api.Write([]string{ts, t, app, api, u(ws.Req), u(ws.Err), u(ws.Skipped), u(ws.Dropped), f2(float64(ws.Req) / 5),
				f2(ws.ClientP50), f2(ws.ClientP95), f2(ws.ClientP99), f2(ws.DBP50), f2(ws.DBP99), f2(ws.LagP99), u(ws.Docs), u(ws.Bytes)})
		}
		for _, st := range rn.Reg.Apps {
			st.Rotate()
		}
		w.api.Flush()
	}
}

func u(x uint64) string { return strconv.FormatUint(x, 10) }
func ratio(a, b uint64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func (r *Run) activeCount() int {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	seen := map[string]bool{}
	for _, l := range r.loops {
		seen[l.app.ID] = true
	}
	return len(seen)
}

// recent merges the last (up to 5) 1 s windows.
func (r *Run) recent() metrics.Summary {
	r.hmu.Lock()
	defer r.hmu.Unlock()
	var m metrics.Set
	for _, s := range r.last5 {
		m.Merge(s)
	}
	return m.Summary()
}

// guard evaluates the abort guards on the last 5 seconds.
func (r *Run) guard() {
	g := r.rn.Cfg.Guards
	if !g.Enabled || r.Phase() == "warmup" {
		return
	}
	s := r.recent()
	if int(s.Req) < g.MinRequests {
		return
	}
	var why string
	switch {
	case ratio(s.Err, s.Req) > g.MaxErrRate:
		why = fmt.Sprintf("error rate %.1f%% above %.1f%%", 100*ratio(s.Err, s.Req), 100*g.MaxErrRate)
	case s.ClientP99 > g.MaxP99MS:
		why = fmt.Sprintf("p99 %.0f ms above %.0f ms", s.ClientP99, g.MaxP99MS)
	case s.LagP99 > g.MaxLagMS:
		why = fmt.Sprintf("load generator lag p99 %.0f ms above %.0f ms", s.LagP99, g.MaxLagMS)
	}
	if why == "" {
		r.violations = 0
		r.okStreak++
		if r.holding.Load() && r.okStreak >= 2 {
			r.holding.Store(false)
		}
		return
	}
	r.okStreak = 0
	r.violations++
	if r.violations < g.Consecutive {
		return
	}
	if g.Action == "hold" && r.Scenario.Profile != "steady" {
		if !r.holding.Load() {
			r.heldMult.Store(r.multBits.Load())
			r.holding.Store(true)
		}
		r.reason.Store("guard holding: " + why)
		return
	}
	r.reason.Store("aborted by guard: " + why)
	r.cancel()
}

// finish stops the loops, waits for in-flight requests, closes pools and writes the report.
func (r *Run) finish(w *writers, lwg *sync.WaitGroup, final string) {
	rn := r.rn
	r.state.Store("stopping")
	r.phase.Store("stopping")
	r.measureTo.Store(time.Now().UnixNano())
	r.cancel()
	r.lmu.Lock()
	for k, l := range r.loops {
		close(l.stop)
		delete(r.loops, k)
	}
	r.lmu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	for r.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	r.rotate(w, time.Since(r.Started), true, time.Second)
	var atlas map[string]any
	if rn.Collector != nil {
		atlas = rn.Collector.Stop()
	}
	rn.Host.DeactivateMany(r.allApps())
	close(r.logCh)
	lwg.Wait()
	r.Ended = time.Now().UTC()
	if final == "aborted" && r.Reason() == "" {
		r.reason.Store("stopped")
	}
	sum := r.buildSummary(final, atlas)
	if r.Opts.Explain && rn.Explain != nil && final != "failed" {
		r.phase.Store("explain checks")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		rep, err := rn.Explain.Run(ctx, r.activeAppIDs(), r.ID)
		cancel()
		if err != nil {
			sum.ExplainError = err.Error()
		} else {
			sum.Explain = rep
		}
	}
	r.summary = sum
	writeJSON(filepath.Join(r.dir, "summary.json"), sum)
	r.phase.Store(final)
	r.state.Store(final)
	rn.Log("run %s: %s", r.ID, final)
}

func (r *Run) allApps() []string {
	var out []string
	for _, a := range r.rn.M.Apps {
		if r.rn.Host.IsActive(a.ID) {
			out = append(out, a.ID)
		}
	}
	return out
}

func (r *Run) activeAppIDs() []string {
	plan := BuildPlan(r.rn.M, r.Scenario)
	return plan.ActiveApps
}

// Inflight is the number of requests currently outstanding.
func (r *Run) Inflight() int64 { return r.inflight.Load() }

// Wait blocks until the run has finished (for tests and the command line).
func (r *Run) Wait() { <-r.done }
