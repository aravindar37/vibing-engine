// Package host is the app runtime ("api role"): one HTTP route per API of every app and one MongoDB client
// (own credentials, own pool, appName=<app id>) per active app.
package host

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"simengine/internal/config"
	"simengine/internal/gen"
	"simengine/internal/metrics"
	"simengine/internal/model"
	"simengine/internal/secondary"
	"simengine/internal/seed"
)

const (
	StateInactive int32 = iota
	StateOpening
	StateActive
	StateClosing
)

var stateName = map[int32]string{StateInactive: "inactive", StateOpening: "opening", StateActive: "active", StateClosing: "closing"}

// idPool holds ids of documents inserted during the run (for the delete rule). Bounded at 1,000 per collection.
type idPool struct {
	mu  sync.Mutex
	ids []any
}

func (p *idPool) Add(id any) {
	p.mu.Lock()
	if len(p.ids) >= 1000 {
		p.ids = p.ids[1:]
	}
	p.ids = append(p.ids, id)
	p.mu.Unlock()
}

func (p *idPool) Take() (any, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ids) == 0 {
		return nil, false
	}
	id := p.ids[len(p.ids)-1]
	p.ids = p.ids[:len(p.ids)-1]
	return id, true
}

// AppRT is the runtime of one app.
type AppRT struct {
	App *model.App

	state    atomic.Int32
	inflight atomic.Int64
	mu       sync.Mutex // serialises activate / deactivate
	client   *mongo.Client
	db       *mongo.Database
	pools    map[string]*idPool
	seq      atomic.Uint64

	connsOpen, connsInUse atomic.Int64
	checkoutFails         atomic.Uint64
	openedAt              time.Time
	openMS                int64
	warn, lastErr         atomic.Value // string
	uriSource             atomic.Value // string

	// Secondary reads (see package secondary): scope is "", "url" or "ops"; mode is the read preference. In scope "ops"
	// secColl holds, for each collection, a handle with that read preference and secOK the endpoints that use it.
	scope, mode string
	secColl     map[string]*mongo.Collection
	secOK       map[string]bool
	priColl     map[string]*mongo.Collection // scope "url": handles that read from the primary (reads that precede a write)
}

type Host struct {
	Cfg *config.Config
	M   *model.Model

	apps  map[string]*AppRT
	creds map[string]seed.Cred

	runID atomic.Value // string

	// StatsFor returns the statistics entity of an app (for pool wait times). May be nil.
	StatsFor func(appID string) *metrics.Stats
	// URIOverride returns a full URI set in the UI for an app, or "".
	URIOverride func(appID string) string
	// Scenario returns the working scenario (a copy); it says which apps read from a secondary. May be nil.
	Scenario func() *config.Scenario

	limiter chan struct{}
	seedN   atomic.Uint64
}

func New(cfg *config.Config, m *model.Model) (*Host, error) {
	h := &Host{Cfg: cfg, M: m, apps: map[string]*AppRT{}}
	h.runID.Store("")
	if cfg.Creds != "" {
		c, err := seed.LoadCreds(cfg.Creds)
		if err != nil {
			return nil, err
		}
		h.creds = c
	}
	for _, a := range m.Apps {
		ar := &AppRT{App: a, pools: map[string]*idPool{}}
		for _, c := range a.Colls {
			ar.pools[c] = &idPool{}
		}
		ar.warn.Store("")
		ar.lastErr.Store("")
		ar.uriSource.Store("")
		h.apps[a.ID] = ar
	}
	// token bucket for opening pools (new-connection limit of Atlas)
	h.limiter = make(chan struct{}, 1)
	go func() {
		t := time.NewTicker(time.Second / time.Duration(max(1, cfg.Pool.OpenPerSec)))
		defer t.Stop()
		for range t.C {
			select {
			case h.limiter <- struct{}{}:
			default:
			}
		}
	}()
	return h, nil
}

func (h *Host) SetRun(id string)     { h.runID.Store(id) }
func (h *Host) RunID() string        { return h.runID.Load().(string) }
func (h *Host) App(id string) *AppRT { return h.apps[id] }

// ---- connection strings

func (h *Host) cluster(id string) *config.Cluster {
	if cl, ok := h.Cfg.Cluster(id); ok {
		return &cl
	}
	return nil
}

// ResolveURI picks the connection string for an app: UI override, then the credentials file, then the cluster URI.
func (h *Host) ResolveURI(appID string) (uri, source string, err error) {
	ar := h.apps[appID]
	if ar == nil {
		return "", "", fmt.Errorf("unknown app %s", appID)
	}
	if h.URIOverride != nil {
		if u := h.URIOverride(appID); u != "" {
			return u, "override", nil
		}
	}
	cl := h.cluster(h.Cfg.ClusterOf(appID))
	if c, ok := h.creds[appID]; ok {
		if c.URI != "" {
			return c.URI, "creds file", nil
		}
		if cl == nil || cl.URI == "" {
			return "", "", fmt.Errorf("%s: credentials need a cluster URI template", appID)
		}
		return fill(cl.URI, appID, ar.App.DB, c.Username, c.Password), "creds file + cluster template", nil
	}
	if cl == nil || cl.URI == "" {
		return "", "", fmt.Errorf("%s: no cluster URI (cluster %q)", appID, h.Cfg.ClusterOf(appID))
	}
	if strings.Contains(cl.URI, "{user}") {
		return "", "", fmt.Errorf("%s: cluster URI is a template but no credentials for this app", appID)
	}
	return fill(cl.URI, appID, ar.App.DB, "", ""), "cluster", nil
}

func fill(t, app, db, user, pass string) string {
	return strings.NewReplacer("{user}", url.QueryEscape(user), "{pass}", url.QueryEscape(pass), "{app}", app, "{db}", db).Replace(t)
}

var reCred = regexp.MustCompile(`(://[^:/@]+:)[^@]*@`)

// Mask hides the password of a connection string.
func Mask(uri string) string { return reCred.ReplaceAllString(uri, "${1}***@") }

func (h *Host) clientOptions(appID, uri string, ar *AppRT) *options.ClientOptions {
	o := options.Client().ApplyURI(uri).SetAppName(appID).
		SetMaxPoolSize(h.Cfg.Pool.Max).SetMinPoolSize(h.Cfg.Pool.Min).SetMaxConnecting(2).
		SetServerSelectionTimeout(15 * time.Second).SetConnectTimeout(15 * time.Second)
	if ar != nil {
		o.SetPoolMonitor(&event.PoolMonitor{Event: func(e *event.PoolEvent) {
			switch e.Type {
			case event.ConnectionCreated:
				ar.connsOpen.Add(1)
			case event.ConnectionClosed:
				ar.connsOpen.Add(-1)
			case event.GetSucceeded:
				ar.connsInUse.Add(1)
				if h.StatsFor != nil {
					if st := h.StatsFor(appID); st != nil {
						st.PoolWait().Record(float64(e.Duration.Microseconds()))
					}
				}
			case event.ConnectionReturned:
				ar.connsInUse.Add(-1)
			case event.GetFailed:
				ar.checkoutFails.Add(1)
			}
		}})
	}
	return o
}

// Connect opens a separate client for an app (used by Test and explain), regardless of the app's switch.
func (h *Host) Connect(ctx context.Context, appID string) (*mongo.Client, *mongo.Database, error) {
	uri, _, err := h.ResolveURI(appID)
	if err != nil {
		return nil, nil, err
	}
	cl, err := mongo.Connect(ctx, h.clientOptions(appID, uri, nil).SetMinPoolSize(0).SetMaxPoolSize(2))
	if err != nil {
		return nil, nil, err
	}
	return cl, cl.Database(h.apps[appID].App.DB), nil
}

// ---- activation

// Activate opens the pool of an app (rate limited). Idempotent.
func (h *Host) Activate(ctx context.Context, appID string) error {
	ar := h.apps[appID]
	if ar == nil {
		return fmt.Errorf("unknown app %s", appID)
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.state.Load() == StateActive {
		return nil
	}
	ar.state.Store(StateOpening)
	if h.Cfg.Stub {
		ar.openedAt = time.Now()
		ar.state.Store(StateActive)
		return nil
	}
	select {
	case <-h.limiter:
	case <-ctx.Done():
		ar.state.Store(StateInactive)
		return ctx.Err()
	}
	t0 := time.Now()
	uri, src, err := h.ResolveURI(appID)
	if err != nil {
		ar.lastErr.Store(err.Error())
		ar.state.Store(StateInactive)
		return err
	}
	scope, mode, err := h.readScope(appID)
	if err != nil {
		ar.lastErr.Store(err.Error())
		ar.state.Store(StateInactive)
		return err
	}
	if scope == secondary.ScopeURL {
		if uri, err = secondary.WithReadPreference(uri, mode); err != nil {
			ar.lastErr.Store(err.Error())
			ar.state.Store(StateInactive)
			return fmt.Errorf("%s: %w", appID, err)
		}
	}
	cl, err := mongo.Connect(ctx, h.clientOptions(appID, uri, ar))
	if err != nil {
		ar.lastErr.Store(err.Error())
		ar.state.Store(StateInactive)
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cl.Ping(pctx, readpref.Primary()); err != nil {
		_ = cl.Disconnect(context.Background())
		ar.lastErr.Store(err.Error())
		ar.state.Store(StateInactive)
		return fmt.Errorf("%s: ping: %w", appID, err)
	}
	ar.client, ar.db = cl, cl.Database(ar.App.DB)
	h.setReadScope(ar, scope, mode)
	ar.uriSource.Store(src)
	ar.lastErr.Store("")
	ar.warn.Store(h.checkManifest(pctx, ar))
	ar.openedAt = time.Now()
	ar.openMS = time.Since(t0).Milliseconds()
	ar.state.Store(StateActive)
	return nil
}

// readScope says whether the working scenario makes the app read from a secondary, and with which read preference.
func (h *Host) readScope(appID string) (scope, mode string, err error) {
	if h.Scenario == nil {
		return "", "", nil
	}
	sc := h.Scenario()
	if sc == nil {
		return "", "", nil
	}
	scope = sc.Apps[appID].SecondaryReads
	if scope == secondary.ScopeNone {
		return "", "", nil
	}
	cl, err := h.Cfg.Secondary()
	if err != nil {
		return "", "", err
	}
	if cl == nil {
		return "", "", fmt.Errorf("%s: secondary_reads needs the classification file (config secondary_reads)", appID)
	}
	if err := cl.Check(appID, h.apps[appID].App.BP, apiIDs(h.apps[appID].App), scope); err != nil {
		return "", "", err
	}
	mode, err = h.Cfg.ReadMode(sc)
	return scope, mode, err
}

// setReadScope prepares the collection handles of an app for its scope.
func (h *Host) setReadScope(ar *AppRT, scope, mode string) {
	ar.scope, ar.mode, ar.secColl, ar.secOK, ar.priColl = scope, mode, nil, nil, nil
	switch scope {
	case secondary.ScopeURL:
		ar.priColl = map[string]*mongo.Collection{}
		for _, c := range ar.App.Colls {
			ar.priColl[c] = ar.db.Collection(c, options.Collection().SetReadPreference(readpref.Primary()))
		}
	case secondary.ScopeOps:
		cl, _ := h.Cfg.Secondary()
		rp := readPrefOf(mode)
		ar.secColl, ar.secOK = map[string]*mongo.Collection{}, map[string]bool{}
		for _, c := range ar.App.Colls {
			ar.secColl[c] = ar.db.Collection(c, options.Collection().SetReadPreference(rp))
		}
		for _, api := range ar.App.APIs {
			if api.Read && cl.OpOK(ar.App.BP, api.ID) {
				ar.secOK[api.ID] = true
			}
		}
	}
}

func apiIDs(a *model.App) []string {
	ids := make([]string, len(a.APIs))
	for i, api := range a.APIs {
		ids[i] = api.ID
	}
	return ids
}

// readPrefOf is the driver's read preference for a mode that ValidMode accepted.
func readPrefOf(mode string) *readpref.ReadPref {
	switch mode {
	case "secondary":
		return readpref.Secondary()
	case "primaryPreferred":
		return readpref.PrimaryPreferred()
	case "nearest":
		return readpref.Nearest()
	}
	return readpref.SecondaryPreferred()
}

// checkManifest compares the seed manifest of the app database with the engine's anchor and scale.
func (h *Host) checkManifest(ctx context.Context, ar *AppRT) string {
	var mf struct {
		Anchor    time.Time `bson:"anchor"`
		DataScale float64   `bson:"dataScale"`
	}
	err := ar.db.Collection("_sim_seed").FindOne(ctx, bson.D{{Key: "_id", Value: "seed"}}).Decode(&mf)
	if err != nil {
		return "no seed manifest found: has the app been seeded?"
	}
	if !mf.Anchor.Equal(h.M.Anchor) || mf.DataScale != h.M.Scale {
		return fmt.Sprintf("seeded with anchor %s scale %g, engine uses anchor %s scale %g: parameters may miss data",
			mf.Anchor.Format(time.RFC3339), mf.DataScale, h.M.Anchor.Format(time.RFC3339), h.M.Scale)
	}
	return ""
}

// Deactivate stops accepting requests for the app, lets in-flight ones finish (grace period), then closes the pool.
func (h *Host) Deactivate(appID string) {
	ar := h.apps[appID]
	if ar == nil {
		return
	}
	ar.mu.Lock()
	defer ar.mu.Unlock()
	if ar.state.Load() == StateInactive {
		return
	}
	ar.state.Store(StateClosing)
	deadline := time.Now().Add(h.Cfg.Pool.CloseGrace.D())
	for ar.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if ar.client != nil {
		_ = ar.client.Disconnect(context.Background())
		ar.client, ar.db = nil, nil
	}
	ar.connsOpen.Store(0)
	ar.connsInUse.Store(0)
	ar.state.Store(StateInactive)
}

// ResetRunState clears the delete pools and failure counters at the start of a run.
func (h *Host) ResetRunState() {
	for _, ar := range h.apps {
		for c := range ar.pools {
			ar.pools[c] = &idPool{}
		}
		ar.checkoutFails.Store(0)
	}
}

// AppInfo is what the UI shows about an app's runtime.
type AppInfo struct {
	State         string `json:"state"`
	ConnsOpen     int64  `json:"connsOpen"`
	ConnsInUse    int64  `json:"connsInUse"`
	CheckoutFails uint64 `json:"checkoutFails"`
	Warn          string `json:"warn"`
	LastErr       string `json:"lastErr"`
	URISource     string `json:"uriSource"`
	OpenMS        int64  `json:"openMs"`
	Inflight      int64  `json:"inflight"`
	ReadPref      string `json:"readPref,omitempty"` // "url:secondaryPreferred", "ops:secondaryPreferred" or empty (primary)
}

func (h *Host) Info(appID string) AppInfo {
	ar := h.apps[appID]
	return AppInfo{State: stateName[ar.state.Load()], ConnsOpen: ar.connsOpen.Load(), ConnsInUse: ar.connsInUse.Load(),
		CheckoutFails: ar.checkoutFails.Load(), Warn: ar.warn.Load().(string), LastErr: ar.lastErr.Load().(string),
		URISource: ar.uriSource.Load().(string), OpenMS: ar.openMS, Inflight: ar.inflight.Load(), ReadPref: readPrefLabel(ar)}
}

func readPrefLabel(ar *AppRT) string {
	if ar.scope == "" {
		return ""
	}
	return ar.scope + ":" + ar.mode
}

func (h *Host) IsActive(appID string) bool { return h.apps[appID].state.Load() == StateActive }

// TotalConns is the number of connections currently open to the cluster (this engine only).
func (h *Host) TotalConns(cluster string) int64 {
	var n int64
	for _, ar := range h.apps {
		if cluster == "" || h.Cfg.ClusterOf(ar.App.ID) == cluster {
			n += ar.connsOpen.Load()
		}
	}
	return n
}

// Test pings the app's database with its own credentials and reads one document of its first collection.
func (h *Host) Test(ctx context.Context, appID string) (map[string]any, error) {
	ar := h.apps[appID]
	if ar == nil {
		return nil, fmt.Errorf("unknown app %s", appID)
	}
	uri, src, err := h.ResolveURI(appID)
	if err != nil {
		return nil, err
	}
	t0 := time.Now()
	cl, db, err := h.Connect(ctx, appID)
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.Background())
	res := map[string]any{"uri": Mask(uri), "source": src}
	if err := cl.Ping(ctx, readpref.Primary()); err != nil {
		return nil, fmt.Errorf("ping: %w", err)
	}
	res["pingMs"] = time.Since(t0).Milliseconds()
	t1 := time.Now()
	coll := ar.App.Colls[0]
	var raw bson.Raw
	err = db.Collection(coll).FindOne(ctx, bson.D{}).Decode(&raw)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, fmt.Errorf("read %s.%s: %w", ar.App.DB, coll, err)
	}
	res["readMs"] = time.Since(t1).Milliseconds()
	res["readCollection"] = coll
	res["foundDocument"] = err == nil
	res["manifestWarning"] = h.checkManifest(ctx, &AppRT{App: ar.App, db: db})
	return res, nil
}

func (ar *AppRT) rnd(h *Host) *gen.SplitMix64 {
	return gen.NewSplitMix64(uint64(time.Now().UnixNano()) ^ (h.seedN.Add(1) * 0x9E3779B97F4A7C15))
}
