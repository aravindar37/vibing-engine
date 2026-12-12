package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"simengine/internal/gen"
	"simengine/internal/metrics"
	"simengine/internal/model"
)

// loop is the open-loop rate loop of one API. It keeps a credit counter: credits grow with rate*dt and a request
// is scheduled each time they cross the threshold (1, or an exponential draw for Poisson arrivals), whether or
// not earlier requests have finished.
type loop struct {
	run     *Run
	app     *model.App
	api     *model.API
	key     string
	target  *metrics.Target
	tps     atomic.Uint64 // float64 bits
	poisson atomic.Bool
	stop    chan struct{}
	rnd     *gen.SplitMix64
}

func (l *loop) set(tps float64, arrival string) {
	l.tps.Store(math.Float64bits(tps))
	l.poisson.Store(arrival == "poisson")
}

func (l *loop) threshold() float64 {
	if l.poisson.Load() {
		return -math.Log(1 - l.rnd.Float())
	}
	return 1
}

func (l *loop) run_() {
	r := l.run
	thr := l.threshold()
	credits := l.rnd.Float() * thr // random phase so 2,400 loops do not fire together
	last := time.Now()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		rate := math.Float64frombits(l.tps.Load()) * r.mult()
		wait := 500 * time.Millisecond
		if rate > 0 {
			if need := time.Duration((thr - credits) / rate * float64(time.Second)); need < wait {
				wait = need
			}
		}
		if wait < 0 {
			wait = 0
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-l.stop:
			return
		case <-r.ctx.Done():
			return
		case <-timer.C:
		}
		now := time.Now()
		dt := now.Sub(last).Seconds()
		last = now
		if rate <= 0 {
			credits = 0
			continue
		}
		credits += rate * dt
		for credits >= thr {
			credits -= thr
			sched := now.Add(-time.Duration(credits / rate * float64(time.Second)))
			l.dispatch(sched)
			thr = l.threshold()
		}
	}
}

// dispatch starts one request, or counts it as dropped when the in-flight limit is reached.
func (l *loop) dispatch(sched time.Time) {
	r := l.run
	select {
	case r.sem <- struct{}{}:
	default:
		l.target.Record(&metrics.Event{Dropped: true})
		return
	}
	req := l.app.BuildRequest(l.api, l.rnd)
	r.inflight.Add(1)
	go r.do(l, req, sched)
}

type logLine struct {
	TS       string  `json:"ts"`
	Run      string  `json:"run_id"`
	App      string  `json:"app_id"`
	API      string  `json:"api_id"`
	Shape    string  `json:"query_shape_id"`
	Cluster  string  `json:"cluster_id"`
	Status   int     `json:"status"`
	LagMS    float64 `json:"scheduled_lag_ms"`
	ClientMS float64 `json:"client_latency_ms"`
	DBMS     float64 `json:"db_latency_ms"`
	Docs     int     `json:"docs_returned"`
	Bytes    int     `json:"resp_bytes"`
	Error    string  `json:"error_class,omitempty"`
}

func (r *Run) do(l *loop, req model.Request, sched time.Time) {
	defer func() { <-r.sem; r.inflight.Add(-1) }()
	start := time.Now()
	u := r.base + req.Path
	if len(req.Query) > 0 {
		u += "?" + req.Query.Encode()
	}
	var body io.Reader
	if len(req.Body) > 0 {
		body = bytes.NewReader(req.Body)
	}
	hr, err := http.NewRequestWithContext(r.ctx, req.Method, u, body)
	if err != nil {
		return
	}
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	hr.Header.Set("X-Sim-Run", r.ID)
	ev := metrics.Event{DBUS: -1, LagUS: float64(start.Sub(sched).Microseconds())}
	resp, err := r.rn.client.Do(hr)
	if err != nil {
		if errors.Is(r.ctx.Err(), context.Canceled) {
			return // run ended: not a result
		}
		ev.Status = 0
		ev.Class = transportClass(err)
	} else {
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		ev.Status, ev.Bytes = resp.StatusCode, int(n)
		if v, err := strconv.ParseFloat(resp.Header.Get("X-Sim-DB-Ms"), 64); err == nil {
			ev.DBUS = v * 1000
		}
		ev.Docs, _ = strconv.Atoi(resp.Header.Get("X-Sim-Docs"))
		switch {
		case resp.StatusCode == 200:
		case resp.StatusCode == 404 && resp.Header.Get("X-Sim-Skip") == "1":
			ev.Skipped = true
		default:
			ev.Class = resp.Header.Get("X-Sim-Err")
			if ev.Class == "" {
				ev.Class = "http_" + strconv.Itoa(resp.StatusCode)
			}
		}
	}
	end := time.Now()
	ev.ClientUS = float64(end.Sub(sched).Microseconds()) // from the scheduled start, so overload is not hidden
	ms := ev.ClientUS / 1000
	ev.Slow = ms > r.rn.Cfg.SlowMS
	l.target.Record(&ev)
	if ev.Class != "" || ev.Slow || rand.Float64() < r.rn.Cfg.Sample {
		line := logLine{TS: start.UTC().Format("2006-01-02T15:04:05.000Z"), Run: r.ID, App: l.app.ID, API: l.api.ID, Shape: l.api.Shape,
			Cluster: r.rn.ClusterOf(l.app.ID), Status: ev.Status, LagMS: ev.LagUS / 1000, ClientMS: ms, DBMS: ev.DBUS / 1000,
			Docs: ev.Docs, Bytes: ev.Bytes, Error: ev.Class}
		if ev.DBUS < 0 {
			line.DBMS = -1
		}
		if b, err := json.Marshal(line); err == nil {
			select {
			case r.logCh <- append(b, '\n'):
			default:
				r.logDropped.Add(1)
			}
		}
	}
}

func transportClass(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "client_timeout"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return "connect"
	}
	return "transport"
}

func newClient(maxConns int) *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        maxConns,
			MaxIdleConnsPerHost: maxConns,
			MaxConnsPerHost:     0,
			IdleConnTimeout:     60 * time.Second,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		},
	}
}
