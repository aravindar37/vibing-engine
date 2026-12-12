// Package metrics holds latency histograms and counters for APIs, apps, clusters and the whole run.
//
// Histograms use logarithmic buckets (4% steps from 50 microseconds to 2 minutes), about 1.5 KB each, so
// that 2,400 APIs with cumulative and window sets fit in a few tens of MB. Percentile error is at most 4%.
package metrics

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
)

const (
	minUS = 50.0
	ratio = 1.04
	nBkt  = 380
)

var logRatio = math.Log(ratio)

// Hist is a concurrency-safe log-bucket histogram of microsecond values.
type Hist struct {
	b   atomic.Pointer[[nBkt]uint32]
	n   atomic.Uint64
	sum atomic.Uint64 // microseconds
	max atomic.Uint64
}

func (h *Hist) buckets() *[nBkt]uint32 {
	if p := h.b.Load(); p != nil {
		return p
	}
	np := new([nBkt]uint32)
	if h.b.CompareAndSwap(nil, np) {
		return np
	}
	return h.b.Load()
}

func bucketOf(us float64) int {
	if us <= minUS {
		return 0
	}
	i := int(math.Log(us/minUS)/logRatio) + 1
	if i >= nBkt {
		i = nBkt - 1
	}
	return i
}

func upperOf(i int) float64 {
	if i == 0 {
		return minUS
	}
	return minUS * math.Pow(ratio, float64(i))
}

func (h *Hist) Record(us float64) {
	if us < 0 {
		us = 0
	}
	atomic.AddUint32(&h.buckets()[bucketOf(us)], 1)
	h.n.Add(1)
	h.sum.Add(uint64(us))
	for {
		m := h.max.Load()
		if uint64(us) <= m || h.max.CompareAndSwap(m, uint64(us)) {
			break
		}
	}
}

func (h *Hist) Count() uint64 { return h.n.Load() }

// Mean in microseconds.
func (h *Hist) Mean() float64 {
	n := h.n.Load()
	if n == 0 {
		return 0
	}
	return float64(h.sum.Load()) / float64(n)
}

func (h *Hist) Max() float64 { return float64(h.max.Load()) }

// Quantiles returns the requested quantiles (0..1) in microseconds.
func (h *Hist) Quantiles(qs ...float64) []float64 {
	out := make([]float64, len(qs))
	p := h.b.Load()
	n := h.n.Load()
	if p == nil || n == 0 {
		return out
	}
	idx := make([]int, len(qs))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return qs[idx[a]] < qs[idx[b]] })
	var acc uint64
	k := 0
	for i := 0; i < nBkt && k < len(idx); i++ {
		acc += uint64(atomic.LoadUint32(&p[i]))
		for k < len(idx) && float64(acc) >= qs[idx[k]]*float64(n) {
			v := upperOf(i)
			if m := h.Max(); v > m && m > 0 {
				v = m
			}
			out[idx[k]] = v
			k++
		}
	}
	for ; k < len(idx); k++ {
		out[idx[k]] = h.Max()
	}
	return out
}

// Merge adds another histogram into h.
func (h *Hist) Merge(o *Hist) {
	p := o.b.Load()
	if p == nil {
		return
	}
	b := h.buckets()
	for i := 0; i < nBkt; i++ {
		if v := atomic.LoadUint32(&p[i]); v != 0 {
			atomic.AddUint32(&b[i], v)
		}
	}
	h.n.Add(o.n.Load())
	h.sum.Add(o.sum.Load())
	if m := o.max.Load(); m > h.max.Load() {
		h.max.Store(m)
	}
}

// Set is one counting period (cumulative or one window).
type Set struct {
	Req, Err, Skipped, Dropped atomic.Uint64
	Slow                       atomic.Uint64
	Bytes, Docs                atomic.Uint64
	Client, DB, Lag            Hist // microseconds
}

type Summary struct {
	Req, Err, Skipped, Dropped, Slow                       uint64
	Bytes, Docs                                            uint64
	ClientMean, ClientP50, ClientP95, ClientP99, ClientMax float64 // ms
	DBMean, DBP50, DBP95, DBP99                            float64 // ms
	LagP99                                                 float64 // ms
}

func (s *Set) Summary() Summary {
	q := s.Client.Quantiles(0.5, 0.95, 0.99)
	d := s.DB.Quantiles(0.5, 0.95, 0.99)
	l := s.Lag.Quantiles(0.99)
	return Summary{
		Req: s.Req.Load(), Err: s.Err.Load(), Skipped: s.Skipped.Load(), Dropped: s.Dropped.Load(), Slow: s.Slow.Load(),
		Bytes: s.Bytes.Load(), Docs: s.Docs.Load(),
		ClientMean: s.Client.Mean() / 1000, ClientP50: q[0] / 1000, ClientP95: q[1] / 1000, ClientP99: q[2] / 1000, ClientMax: s.Client.Max() / 1000,
		DBMean: s.DB.Mean() / 1000, DBP50: d[0] / 1000, DBP95: d[1] / 1000, DBP99: d[2] / 1000,
		LagP99: l[0] / 1000,
	}
}

// Event is one finished request.
type Event struct {
	Status   int
	Class    string // error class, "" when ok
	Slow     bool   // client latency above slow_ms
	Skipped  bool   // expected no-op (nothing to delete)
	Dropped  bool   // never started: in-flight limit reached
	LagUS    float64
	ClientUS float64
	DBUS     float64 // -1 when not measured
	Docs     int
	Bytes    int
}

// Stats is the statistics of one entity: a cumulative set plus a window set that is rotated.
type Stats struct {
	cum atomic.Pointer[Set]
	win atomic.Pointer[Set]
	pw  atomic.Pointer[Hist] // apps only: time to check a connection out of the pool

	mu      sync.Mutex
	classes map[string]uint64
}

func NewStats() *Stats {
	s := &Stats{}
	s.cum.Store(new(Set))
	s.win.Store(new(Set))
	s.pw.Store(new(Hist))
	return s
}

func (s *Stats) Record(e *Event) {
	w := s.win.Load()
	for _, set := range [2]*Set{s.cum.Load(), w} {
		switch {
		case e.Dropped:
			set.Dropped.Add(1)
			continue
		case e.Skipped:
			set.Skipped.Add(1)
		case e.Class != "":
			set.Err.Add(1)
		}
		set.Req.Add(1)
		if e.Slow {
			set.Slow.Add(1)
		}
		set.Bytes.Add(uint64(e.Bytes))
		set.Docs.Add(uint64(e.Docs))
		if !e.Skipped {
			set.Client.Record(e.ClientUS)
			if e.DBUS >= 0 {
				set.DB.Record(e.DBUS)
			}
			set.Lag.Record(e.LagUS)
		}
	}
	if e.Class != "" {
		s.mu.Lock()
		if s.classes == nil {
			s.classes = map[string]uint64{}
		}
		s.classes[e.Class]++
		s.mu.Unlock()
	}
}

// Cum is the cumulative set; PoolWait the connection check-out wait histogram (microseconds).
func (s *Stats) Cum() *Set       { return s.cum.Load() }
func (s *Stats) PoolWait() *Hist { return s.pw.Load() }

// Rotate returns the finished window and starts a new one.
func (s *Stats) Rotate() *Set { return s.win.Swap(new(Set)) }

// Window returns the current (unfinished) window.
func (s *Stats) Window() *Set { return s.win.Load() }

func (s *Stats) Classes() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(s.classes))
	for k, v := range s.classes {
		out[k] = v
	}
	return out
}

// ResetCum clears the cumulative statistics but keeps the running window (end of warm-up).
func (s *Stats) ResetCum() {
	s.cum.Store(new(Set))
	s.pw.Store(new(Hist))
	s.mu.Lock()
	s.classes = nil
	s.mu.Unlock()
}

// Reset clears cumulative statistics (used at the end of the warm-up).
func (s *Stats) Reset() {
	s.cum.Store(new(Set))
	s.pw.Store(new(Hist))
	s.win.Store(new(Set))
	s.mu.Lock()
	s.classes = nil
	s.mu.Unlock()
}

// Target is the set of entities one API call is counted against.
type Target struct {
	API, App, Cluster, Global *Stats
}

func (t *Target) Record(e *Event) {
	t.API.Record(e)
	t.App.Record(e)
	t.Cluster.Record(e)
	t.Global.Record(e)
}

// Merge adds the counters and histograms of o into s.
func (s *Set) Merge(o *Set) {
	s.Req.Add(o.Req.Load())
	s.Err.Add(o.Err.Load())
	s.Skipped.Add(o.Skipped.Load())
	s.Dropped.Add(o.Dropped.Load())
	s.Slow.Add(o.Slow.Load())
	s.Bytes.Add(o.Bytes.Load())
	s.Docs.Add(o.Docs.Load())
	s.Client.Merge(&o.Client)
	s.DB.Merge(&o.DB)
	s.Lag.Merge(&o.Lag)
}
