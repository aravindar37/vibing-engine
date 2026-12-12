// Package atlas samples the cluster side of a run: serverStatus of each cluster with the monitor user,
// and (optionally) process metrics, suggested indexes and slow query logs from the Atlas Admin API.
package atlas

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"simengine/internal/config"
)

type sample struct {
	at                               time.Time
	ins, qry, upd, del, getmore, cmd int64
	bytesIn, bytesOut                int64
	scannedObj, scannedKeys          int64
	connCur, connAvail               int64
	cacheUsed, cacheDirty            int64
	qReaders, qWriters               int64
	slowOps                          int64
}

type Collector struct {
	Cfg *config.Config

	mu     sync.Mutex
	latest map[string]any
	stop   chan struct{}
	wg     sync.WaitGroup
	notes  []string
	admin  *Admin
	series map[string][]map[string]any
	dir    string
}

func New(cfg *config.Config) *Collector {
	c := &Collector{Cfg: cfg, latest: map[string]any{}}
	if cfg.Atlas.PublicKey != "" && cfg.Atlas.PrivateKey != "" && cfg.Atlas.GroupID != "" {
		c.admin = &Admin{Public: cfg.Atlas.PublicKey, Private: cfg.Atlas.PrivateKey, Group: cfg.Atlas.GroupID}
	}
	return c
}

func (c *Collector) Latest() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]any{}
	for k, v := range c.latest {
		out[k] = v
	}
	return out
}

func (c *Collector) note(f string, a ...any) {
	c.mu.Lock()
	c.notes = append(c.notes, fmt.Sprintf(f, a...))
	c.mu.Unlock()
}

func (c *Collector) uriOf(cl config.Cluster) string {
	if cl.MonitorURI != "" {
		return cl.MonitorURI
	}
	if cl.URI != "" && !strings.Contains(cl.URI, "{") {
		return cl.URI
	}
	return ""
}

func (c *Collector) Start(runID, dir string) {
	if c.Cfg.Stub {
		return // no database to sample
	}
	c.mu.Lock()
	c.stop = make(chan struct{})
	c.latest = map[string]any{}
	c.notes = nil
	c.series = map[string][]map[string]any{}
	c.dir = dir
	c.mu.Unlock()
	f, err := os.Create(filepath.Join(dir, "atlas_samples.csv"))
	if err != nil {
		c.note("cannot create atlas_samples.csv: %v", err)
		return
	}
	w := csv.NewWriter(f)
	w.Write([]string{"ts", "cluster", "insert_s", "query_s", "update_s", "delete_s", "getmore_s", "command_s", "conns_current", "conns_available",
		"net_in_Bps", "net_out_Bps", "scanned_docs_s", "scanned_keys_s", "cache_used_MB", "cache_dirty_MB", "queue_readers", "queue_writers", "slow_ops_active"})
	var wmu sync.Mutex
	for _, cl := range c.Cfg.ClusterList() {
		uri := c.uriOf(cl)
		if uri == "" {
			c.note("cluster %s: no monitor_uri (and the cluster URI is a per-app template): server-side sampling skipped", cl.ID)
			continue
		}
		c.wg.Add(1)
		go func(cl config.Cluster, uri string) {
			defer c.wg.Done()
			c.sampleLoop(cl, uri, w, &wmu)
		}(cl, uri)
	}
	if c.admin != nil {
		c.wg.Add(1)
		go func() { defer c.wg.Done(); c.adminLoop() }()
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		<-c.stop
		wmu.Lock()
		w.Flush()
		f.Close()
		wmu.Unlock()
	}()
}

func i64(v any) int64 {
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

func sub(m bson.M, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(bson.M)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

func take(ctx context.Context, cl *mongo.Client) (*sample, error) {
	var ss bson.M
	cmd := bson.D{{Key: "serverStatus", Value: 1}, {Key: "repl", Value: 0}, {Key: "locks", Value: 0}, {Key: "metrics", Value: 1},
		{Key: "tcmalloc", Value: 0}, {Key: "wiredTiger", Value: 1}, {Key: "opLatencies", Value: 0}, {Key: "oplog", Value: 0}}
	if err := cl.Database("admin").RunCommand(ctx, cmd).Decode(&ss); err != nil {
		return nil, err
	}
	s := &sample{at: time.Now()}
	oc, _ := ss["opcounters"].(bson.M)
	s.ins, s.qry, s.upd, s.del, s.getmore, s.cmd = i64(oc["insert"]), i64(oc["query"]), i64(oc["update"]), i64(oc["delete"]), i64(oc["getmore"]), i64(oc["command"])
	s.connCur, s.connAvail = i64(sub(ss, "connections", "current")), i64(sub(ss, "connections", "available"))
	s.bytesIn, s.bytesOut = i64(sub(ss, "network", "bytesIn")), i64(sub(ss, "network", "bytesOut"))
	s.scannedObj, s.scannedKeys = i64(sub(ss, "metrics", "queryExecutor", "scannedObjects")), i64(sub(ss, "metrics", "queryExecutor", "scanned"))
	s.cacheUsed, s.cacheDirty = i64(sub(ss, "wiredTiger", "cache", "bytes currently in the cache")), i64(sub(ss, "wiredTiger", "cache", "tracked dirty bytes in the cache"))
	s.qReaders, s.qWriters = i64(sub(ss, "globalLock", "currentQueue", "readers")), i64(sub(ss, "globalLock", "currentQueue", "writers"))
	// operations that have been running for more than a second
	var co bson.M
	if err := cl.Database("admin").RunCommand(ctx, bson.D{{Key: "currentOp", Value: 1}, {Key: "active", Value: true}, {Key: "secs_running", Value: bson.D{{Key: "$gt", Value: 1}}}}).Decode(&co); err == nil {
		if inprog, ok := co["inprog"].(bson.A); ok {
			s.slowOps = int64(len(inprog))
		}
	}
	return s, nil
}

func (c *Collector) sampleLoop(cl config.Cluster, uri string, w *csv.Writer, wmu *sync.Mutex) {
	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	ctx, cancelAll := context.WithCancel(context.Background())
	defer cancelAll()
	go func() { // a sample or connect in flight must not hold up the end of a run
		select {
		case <-stop:
			cancelAll()
		case <-ctx.Done():
		}
	}()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri).SetAppName("sim-monitor").SetMaxPoolSize(2).SetServerSelectionTimeout(15*time.Second))
	if err != nil {
		c.note("cluster %s: monitor connect: %v", cl.ID, err)
		return
	}
	defer client.Disconnect(context.Background())
	every := c.Cfg.CollectEvery.D()
	t := time.NewTicker(every)
	defer t.Stop()
	var prev *sample
	for {
		tc, cancel := context.WithTimeout(ctx, 10*time.Second)
		s, err := take(tc, client)
		cancel()
		if err != nil {
			c.note("cluster %s: serverStatus: %v", cl.ID, err)
		} else {
			if prev != nil {
				dt := s.at.Sub(prev.at).Seconds()
				rate := func(a, b int64) float64 {
					if a < b || dt <= 0 {
						return 0
					}
					return float64(a-b) / dt
				}
				row := map[string]any{
					"t": s.at.UTC().Format(time.RFC3339), "insert": rate(s.ins, prev.ins), "query": rate(s.qry, prev.qry), "update": rate(s.upd, prev.upd),
					"delete": rate(s.del, prev.del), "getmore": rate(s.getmore, prev.getmore), "command": rate(s.cmd, prev.cmd),
					"connections": s.connCur, "available": s.connAvail, "netIn": rate(s.bytesIn, prev.bytesIn), "netOut": rate(s.bytesOut, prev.bytesOut),
					"scannedDocs": rate(s.scannedObj, prev.scannedObj), "scannedKeys": rate(s.scannedKeys, prev.scannedKeys),
					"cacheUsedMB": float64(s.cacheUsed) / 1e6, "cacheDirtyMB": float64(s.cacheDirty) / 1e6, "queueReaders": s.qReaders, "queueWriters": s.qWriters, "slowOps": s.slowOps,
				}
				c.mu.Lock()
				c.latest[cl.ID] = row
				if len(c.series[cl.ID]) < 5000 {
					c.series[cl.ID] = append(c.series[cl.ID], row)
				}
				c.mu.Unlock()
				f := func(x float64) string { return strconv.FormatFloat(x, 'f', 1, 64) }
				wmu.Lock()
				w.Write([]string{s.at.UTC().Format(time.RFC3339), cl.ID, f(rate(s.ins, prev.ins)), f(rate(s.qry, prev.qry)), f(rate(s.upd, prev.upd)), f(rate(s.del, prev.del)),
					f(rate(s.getmore, prev.getmore)), f(rate(s.cmd, prev.cmd)), strconv.FormatInt(s.connCur, 10), strconv.FormatInt(s.connAvail, 10),
					f(rate(s.bytesIn, prev.bytesIn)), f(rate(s.bytesOut, prev.bytesOut)), f(rate(s.scannedObj, prev.scannedObj)), f(rate(s.scannedKeys, prev.scannedKeys)),
					f(float64(s.cacheUsed) / 1e6), f(float64(s.cacheDirty) / 1e6), strconv.FormatInt(s.qReaders, 10), strconv.FormatInt(s.qWriters, 10), strconv.FormatInt(s.slowOps, 10)})
				w.Flush()
				wmu.Unlock()
			}
			prev = s
		}
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
	}
}

func (c *Collector) adminLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		for _, cl := range c.Cfg.ClusterList() {
			for _, pid := range cl.AtlasProcessIDs {
				m, err := c.admin.Measurements(pid)
				if err != nil {
					c.note("Atlas Admin API %s: %v", pid, err)
					continue
				}
				c.mu.Lock()
				c.latest["admin:"+pid] = m
				c.mu.Unlock()
			}
		}
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
	}
}

// Stop ends sampling and returns what the report stores: the sample series, notes, and (if the Admin API is
// configured) suggested indexes and slow query logs.
func (c *Collector) Stop() map[string]any {
	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]any{"series": c.series, "notes": c.notes}
	if c.admin != nil {
		adv := map[string]any{}
		for _, cl := range c.Cfg.ClusterList() {
			for _, pid := range cl.AtlasProcessIDs {
				entry := map[string]any{}
				if v, err := c.admin.SuggestedIndexes(pid); err != nil {
					entry["suggestedIndexesError"] = err.Error()
				} else {
					entry["suggestedIndexes"] = v
				}
				if v, err := c.admin.SlowQueries(pid); err != nil {
					entry["slowQueriesError"] = err.Error()
				} else {
					entry["slowQueries"] = v
				}
				if m, ok := c.latest["admin:"+pid]; ok {
					entry["measurements"] = m
				}
				adv[pid] = entry
			}
		}
		out["adminApi"] = adv
	}
	return out
}
