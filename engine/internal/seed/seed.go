// Package seed populates app databases with the deterministic data described by app-definitions.json.
package seed

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/bson"

	"simengine/internal/defs"
	"simengine/internal/gen"
)

const ToolVersion = "seeder 1.0"

type Options struct {
	Defs             *defs.Defs
	Apps             []*defs.App
	Sink             Sink
	Anchor           time.Time
	Scale            float64 // data scale: multiplies every collection size and cap
	AppWorkers       int     // apps seeded in parallel
	InsertWorkers    int     // concurrent InsertMany calls per collection
	BatchSize        int     // documents per InsertMany
	Drop             bool    // drop each collection first
	Resume           bool    // allow a partly filled collection: re-insert everything, ignoring duplicate ids
	NoIndexes        bool    // skip index work entirely
	IndexesOnly      bool    // do not touch the documents: only create (and, unless KeepExtraIndexes, drop) indexes to match the app's profile
	KeepExtraIndexes bool    // do not drop indexes that the profile does not want
	Log              func(format string, a ...any)
	Progress         *atomic.Int64 // documents inserted so far (optional)
}

func (o *Options) defaults() {
	if o.AppWorkers < 1 {
		o.AppWorkers = 4
	}
	if o.InsertWorkers < 1 {
		o.InsertWorkers = 2
	}
	if o.BatchSize < 1 {
		o.BatchSize = 2000
	}
	if o.Scale <= 0 {
		o.Scale = 1
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	if o.Progress == nil {
		o.Progress = &atomic.Int64{}
	}
}

// Counts returns the documents per collection for an app.
func Counts(d *defs.Defs, a *defs.App, scale float64) map[string]int {
	m := map[string]int{}
	for _, c := range d.AppColls(a) {
		m[c.Name] = d.DocCount(c.Size, a.Size, scale)
	}
	return m
}

// NewAppCtx builds the generation context and compiled fields of every collection of an app.
func NewAppCtx(d *defs.Defs, a *defs.App, scale float64, anchor time.Time) (*gen.Ctx, map[string][]gen.CompiledField, error) {
	counts := Counts(d, a, scale)
	ctx := gen.NewCtx(a.ID, counts, anchor)
	b := d.Blueprint(a.BP)
	ctx.SetVocab(b.Vocab.Coll, b.Vocab.Field, a.Vocab)
	fields := map[string][]gen.CompiledField{}
	for _, c := range d.AppColls(a) {
		var names, toks []string
		for _, f := range c.Fields {
			names = append(names, f.Name)
			toks = append(toks, f.Gen)
		}
		cf, err := gen.Compile(names, toks)
		if err != nil {
			return nil, nil, fmt.Errorf("%s.%s: %w", a.ID, c.Name, err)
		}
		fields[c.Name] = cf
	}
	return ctx, fields, nil
}

// Run seeds every selected app. It returns one manifest per app that finished.
func Run(ctx context.Context, o Options) ([]*Manifest, error) {
	o.defaults()
	var (
		mu    sync.Mutex
		out   []*Manifest
		first error
	)
	jobs := make(chan *defs.App)
	var wg sync.WaitGroup
	for i := 0; i < o.AppWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				if ctx.Err() != nil {
					return
				}
				m, err := seedApp(ctx, &o, a)
				mu.Lock()
				if err != nil {
					o.Log("FAILED %s: %v", a.ID, err)
					if first == nil {
						first = fmt.Errorf("%s: %w", a.ID, err)
					}
				} else {
					out = append(out, m)
				}
				mu.Unlock()
			}
		}()
	}
	for _, a := range o.Apps {
		jobs <- a
	}
	close(jobs)
	wg.Wait()
	return out, first
}

func seedApp(ctx context.Context, o *Options, a *defs.App) (*Manifest, error) {
	gctx, fields, err := NewAppCtx(o.Defs, a, o.Scale, o.Anchor)
	if err != nil {
		return nil, err
	}
	as, err := o.Sink.OpenApp(ctx, a.ID, a.DB)
	if err != nil {
		return nil, err
	}
	defer as.Close(context.Background())
	b := o.Defs.Blueprint(a.BP)
	mf := &Manifest{App: a.ID, DB: a.DB, Anchor: o.Anchor, DataScale: o.Scale, DefsSHA: o.Defs.Hash, Tool: ToolVersion,
		IndexProfil: a.Index, SeededAt: time.Now().UTC(), Collections: map[string]CollResult{}}
	t0 := time.Now()
	total := 0
	for _, c := range o.Defs.AppColls(a) {
		n := gctx.Counts[c.Name]
		var cr *CollResult
		if o.IndexesOnly {
			// the documents stay as they are (load runs may have inserted or deleted some, so no count is compared)
			cr = &CollResult{Docs: n, Skipped: true}
		} else {
			var err error
			if cr, err = seedColl(ctx, o, as, a, c, gctx, fields[c.Name], n); err != nil {
				return nil, fmt.Errorf("%s: %w", c.Name, err)
			}
		}
		if !o.NoIndexes {
			var want []IndexSpec
			if a.Index == "indexed" {
				for _, s := range c.Idx {
					want = append(want, ParseIndex(s))
				}
			}
			created, dropped, err := as.SyncIndexes(ctx, c.Name, want, !o.KeepExtraIndexes)
			if err != nil {
				return nil, fmt.Errorf("%s indexes: %w", c.Name, err)
			}
			for _, w := range want {
				cr.Indexes = append(cr.Indexes, w.Name())
			}
			if len(created)+len(dropped) > 0 {
				o.Log("%s.%s indexes: created %d, dropped %d", a.ID, c.Name, len(created), len(dropped))
			}
		}
		mf.Collections[c.Name] = *cr
		total += cr.Inserted
	}
	_ = b
	if err := as.WriteManifest(ctx, mf); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	o.Log("done %s %s (%s, %s): %d documents inserted in %.1fs", a.ID, a.Name, a.Size, a.Index, total, time.Since(t0).Seconds())
	return mf, nil
}

func seedColl(ctx context.Context, o *Options, as AppSink, a *defs.App, c *defs.Coll, gctx *gen.Ctx, fields []gen.CompiledField, n int) (*CollResult, error) {
	t0 := time.Now()
	cr := &CollResult{Docs: n}
	existing, err := as.ExistingCount(ctx, c.Name)
	if err != nil {
		return nil, err
	}
	if o.Drop && existing > 0 {
		if err := as.Drop(ctx, c.Name); err != nil {
			return nil, err
		}
		existing = 0
	}
	switch {
	case existing == int64(n):
		cr.Skipped = true
		o.Log("skip %s.%s: already has %d documents", a.ID, c.Name, n)
	case existing > 0 && !o.Resume:
		return nil, fmt.Errorf("has %d documents, expected %d: use --drop to start over or --resume to top up", existing, n)
	default:
		// average document size from a sample (informational)
		sample, sum := 100, 0
		if n < sample {
			sample = n
		}
		for r := 0; r < sample; r++ {
			b, _ := bson.Marshal(gen.MakeDoc(gctx, c.Name, fields, r))
			sum += len(b)
		}
		if sample > 0 {
			cr.AvgBytes = sum / sample
		}
		if err := insertRange(ctx, o, as, c.Name, gctx, fields, n); err != nil {
			return nil, err
		}
		cr.Inserted = n
	}
	cr.Seconds = time.Since(t0).Seconds()
	if !cr.Skipped {
		o.Log("seeded %s.%s: %d documents in %.1fs (%.0f docs/s)", a.ID, c.Name, n, cr.Seconds, float64(n)/maxf(cr.Seconds, 1e-9))
	}
	return cr, nil
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func insertRange(ctx context.Context, o *Options, as AppSink, coll string, gctx *gen.Ctx, fields []gen.CompiledField, n int) error {
	type rng struct{ lo, hi int }
	ch := make(chan rng)
	var wg sync.WaitGroup
	var firstErr atomic.Value
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for w := 0; w < o.InsertWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range ch {
				if cctx.Err() != nil {
					continue
				}
				docs := make([]any, 0, r.hi-r.lo)
				for row := r.lo; row < r.hi; row++ {
					docs = append(docs, gen.MakeDoc(gctx, coll, fields, row))
				}
				if err := insertRetry(cctx, as, coll, docs); err != nil {
					firstErr.CompareAndSwap(nil, err)
					cancel()
					continue
				}
				o.Progress.Add(int64(len(docs)))
			}
		}()
	}
	for lo := 0; lo < n; lo += o.BatchSize {
		hi := lo + o.BatchSize
		if hi > n {
			hi = n
		}
		select {
		case ch <- rng{lo, hi}:
		case <-cctx.Done():
		}
		if cctx.Err() != nil {
			break
		}
	}
	close(ch)
	wg.Wait()
	if e := firstErr.Load(); e != nil {
		return e.(error)
	}
	return ctx.Err()
}

func insertRetry(ctx context.Context, as AppSink, coll string, docs []any) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if err = as.Insert(ctx, coll, docs); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-time.After(time.Duration(500<<attempt) * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}
