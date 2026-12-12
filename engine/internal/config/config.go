// Package config holds the engine configuration file and the scenario (the working configuration edited in the UI).
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"simengine/internal/secondary"
)

// Dur is a time.Duration written as "15m" in YAML and JSON.
type Dur time.Duration

func (d Dur) D() time.Duration { return time.Duration(d) }
func (d Dur) String() string   { return time.Duration(d).String() }
func (d Dur) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}
func (d *Dur) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) != nil {
		var f float64
		if err := json.Unmarshal(b, &f); err != nil {
			return err
		}
		*d = Dur(time.Duration(f * float64(time.Second)))
		return nil
	}
	return d.parse(s)
}
func (d Dur) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }
func (d *Dur) UnmarshalYAML(n *yaml.Node) error {
	return d.parse(n.Value)
}
func (d *Dur) parse(s string) error {
	if s == "" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("bad duration %q", s)
	}
	*d = Dur(v)
	return nil
}

type Cluster struct {
	ID              string   `yaml:"id" json:"id"`
	Name            string   `yaml:"name" json:"name"`
	Tier            string   `yaml:"tier" json:"tier"`                                // M10 | M20 | M30 (label)
	URI             string   `yaml:"uri" json:"-"`                                    // URI or URI template with {user} {pass} {app} {db}
	ConnLimit       int      `yaml:"conn_limit" json:"connLimit"`                     // planned-connection ceiling (0: from tier)
	MonitorURI      string   `yaml:"monitor_uri" json:"-"`                            // monitor user for the collector (default: URI)
	AtlasProcessIDs []string `yaml:"atlas_processes" json:"atlasProcesses,omitempty"` // host:port of cluster members for the Admin API
}

type Rule struct {
	Apps    string `yaml:"apps" json:"apps"` // seeder selector syntax
	Cluster string `yaml:"cluster" json:"cluster"`
}

type Pool struct {
	Max         uint64 `yaml:"max" json:"max"`
	Min         uint64 `yaml:"min" json:"min"`
	MaxTimeMS   int    `yaml:"max_time_ms" json:"maxTimeMS"`
	OpenPerSec  int    `yaml:"open_per_sec" json:"openPerSec"`
	CloseGrace  Dur    `yaml:"close_grace" json:"closeGrace"`
	ResultLimit int    `yaml:"result_limit" json:"resultLimit"`
}

type Guards struct {
	Enabled     bool    `yaml:"enabled" json:"enabled"`
	MaxErrRate  float64 `yaml:"max_error_rate" json:"maxErrorRate"`
	MaxP99MS    float64 `yaml:"max_p99_ms" json:"maxP99ms"`
	MaxLagMS    float64 `yaml:"max_lag_ms" json:"maxLagMs"`
	Action      string  `yaml:"action" json:"action"` // stop | hold
	MinRequests int     `yaml:"min_requests" json:"minRequests"`
	Consecutive int     `yaml:"consecutive" json:"consecutive"`
}

type Atlas struct {
	PublicKey  string `yaml:"public_key" json:"-"`
	PrivateKey string `yaml:"private_key" json:"-"`
	GroupID    string `yaml:"group_id" json:"groupId"`
}

type Config struct {
	Role    string  `yaml:"role" json:"role"`      // all | api | loadgen
	Listen  string  `yaml:"listen" json:"listen"`  // control plane, UI and app routes
	APIURL  string  `yaml:"api_url" json:"apiUrl"` // where the loadgen sends requests (default: this process)
	Token   string  `yaml:"token" json:"-"`        // bearer token for /api (empty: none)
	Defs    string  `yaml:"defs" json:"defs"`
	DataDir string  `yaml:"data_dir" json:"dataDir"`
	Anchor  string  `yaml:"anchor" json:"anchor"` // default: the definitions' anchor
	Scale   float64 `yaml:"data_scale" json:"dataScale"`
	Creds   string  `yaml:"creds" json:"-"` // per-app credentials file (as for the seeder)
	// SecondaryReads is the classification of the apps and endpoints that tolerate stale data (secondary-reads.json).
	// A scenario can send reads of the apps it names to a secondary only when this file is set.
	SecondaryReads string    `yaml:"secondary_reads" json:"secondaryReads"`
	Clusters       []Cluster `yaml:"clusters" json:"clusters"`
	Rules          []Rule    `yaml:"cluster_rules" json:"clusterRules"`
	Pool           Pool      `yaml:"pool" json:"pool"`
	Guards         Guards    `yaml:"guards" json:"guards"`
	Atlas          Atlas     `yaml:"atlas" json:"atlas"`
	SlowMS         float64   `yaml:"slow_ms" json:"slowMs"`
	Sample         float64   `yaml:"sample_rate" json:"sampleRate"`
	MaxInflight    int       `yaml:"max_inflight" json:"maxInflight"`
	WarnTPS        float64   `yaml:"warn_tps" json:"warnTps"`
	Stub           bool      `yaml:"stub" json:"stub"` // calibration: answer without touching MongoDB
	CollectEvery   Dur       `yaml:"collect_every" json:"collectEvery"`

	mu     sync.RWMutex
	assign map[string]string // app id -> cluster id, from the rules

	secOnce sync.Once
	sec     *secondary.Class
	secErr  error
}

// Secondary returns the classification of the apps that may read from secondaries (nil, nil when none is configured).
func (c *Config) Secondary() (*secondary.Class, error) {
	if c.SecondaryReads == "" {
		return nil, nil
	}
	c.secOnce.Do(func() { c.sec, c.secErr = secondary.Load(c.SecondaryReads) })
	return c.sec, c.secErr
}

var tierLimit = map[string]int{"M10": 1500, "M20": 3000, "M30": 3000, "M40": 6000}

func (c *Config) ClusterLimit(id string) int {
	cl, ok := c.Cluster(id)
	if ok {
		if cl.ConnLimit > 0 {
			return cl.ConnLimit
		}
		if v, ok := tierLimit[cl.Tier]; ok {
			return v
		}
	}
	return 1500
}

// Cluster returns a copy of one cluster definition.
func (c *Config) Cluster(id string) (Cluster, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, cl := range c.Clusters {
		if cl.ID == id {
			return cl, true
		}
	}
	return Cluster{}, false
}

func (c *Config) ClusterList() []Cluster {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Cluster(nil), c.Clusters...)
}

// SetTopology replaces the clusters, the rules and the resulting app to cluster assignment.
func (c *Config) SetTopology(cl []Cluster, rules []Rule, assign map[string]string) {
	c.mu.Lock()
	c.Clusters, c.Rules, c.assign = cl, rules, assign
	c.mu.Unlock()
}

func (c *Config) RuleList() []Rule {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Rule(nil), c.Rules...)
}

// ClusterOf is the cluster an app belongs to ("" when there is none).
func (c *Config) ClusterOf(appID string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.assign[appID]
}

// Load reads the YAML file. ${NAME} in the text is replaced by the environment variable NAME, so that
// secrets stay out of the file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := os.Expand(string(raw), func(k string) string { return os.Getenv(k) })
	var c Config
	if err := yaml.Unmarshal([]byte(text), &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.defaults()
	return &c, nil
}

func (c *Config) defaults() {
	if c.Role == "" {
		c.Role = "all"
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if c.APIURL == "" {
		host := c.Listen
		if strings.HasPrefix(host, ":") {
			host = "127.0.0.1" + host
		}
		c.APIURL = "http://" + host
	}
	if c.Defs == "" {
		c.Defs = "../app-definitions.json"
	}
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if c.Scale <= 0 {
		c.Scale = 1
	}
	if c.Pool.Max == 0 {
		c.Pool.Max = 5
	}
	if c.Pool.Min == 0 {
		c.Pool.Min = 1
	}
	if c.Pool.MaxTimeMS == 0 {
		c.Pool.MaxTimeMS = 5000
	}
	if c.Pool.OpenPerSec == 0 {
		c.Pool.OpenPerSec = 10
	}
	if c.Pool.CloseGrace == 0 {
		c.Pool.CloseGrace = Dur(10 * time.Second)
	}
	if c.Pool.ResultLimit == 0 {
		c.Pool.ResultLimit = 100
	}
	if c.SlowMS == 0 {
		c.SlowMS = 100
	}
	if c.Sample == 0 {
		c.Sample = 0.01
	}
	if c.MaxInflight == 0 {
		c.MaxInflight = 4000
	}
	if c.WarnTPS == 0 {
		c.WarnTPS = 2000
	}
	if c.CollectEvery == 0 {
		c.CollectEvery = Dur(10 * time.Second)
	}
	g := &c.Guards
	if g.MaxErrRate == 0 {
		g.MaxErrRate = 0.05
	}
	if g.MaxP99MS == 0 {
		g.MaxP99MS = 5000
	}
	if g.MaxLagMS == 0 {
		g.MaxLagMS = 1000
	}
	if g.Action == "" {
		g.Action = "stop"
	}
	if g.MinRequests == 0 {
		g.MinRequests = 200
	}
	if g.Consecutive == 0 {
		g.Consecutive = 3
	}
}

// ReadMode is the read preference of the apps that use secondary reads in a scenario: the scenario's, else the
// classification's, else secondaryPreferred.
func (c *Config) ReadMode(sc *Scenario) (string, error) {
	cl, err := c.Secondary()
	if err != nil {
		return "", err
	}
	mode := sc.ReadPreference
	if mode == "" && cl != nil {
		mode = cl.Mode
	}
	if mode == "" {
		mode = secondary.DefaultMode
	}
	if !secondary.ValidMode(mode) {
		return "", fmt.Errorf("read_preference %q cannot send reads to a secondary (use secondaryPreferred, secondary, primaryPreferred or nearest)", mode)
	}
	return mode, nil
}

// ---- scenario

type Step struct {
	Multiplier float64 `yaml:"multiplier" json:"multiplier"`
	Hold       Dur     `yaml:"hold" json:"hold"`
}

type AppOv struct {
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// SecondaryReads makes the app read from a secondary: "url" puts the read preference in its connection string
	// (every read of the app), "ops" sets it on the collection handles of the endpoints that tolerate stale data.
	// Empty: primary reads. Needs the classification file (config secondary_reads).
	SecondaryReads string `yaml:"secondary_reads,omitempty" json:"secondaryReads,omitempty"`
}

type APIOv struct {
	TPS     *float64 `yaml:"tps,omitempty" json:"tps,omitempty"`
	Enabled *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Arrival string   `yaml:"arrival,omitempty" json:"arrival,omitempty"` // constant | poisson
}

// Scenario is both the file format and the working configuration the UI edits.
type Scenario struct {
	Name       string  `yaml:"name" json:"name"`
	Duration   Dur     `yaml:"duration" json:"duration"`
	Warmup     Dur     `yaml:"warmup" json:"warmup"`
	Profile    string  `yaml:"profile" json:"profile"` // steady | ramp | step
	Multiplier float64 `yaml:"multiplier" json:"multiplier"`
	Ramp       Dur     `yaml:"ramp,omitempty" json:"ramp"`
	Steps      []Step  `yaml:"steps,omitempty" json:"steps"`
	Arrival    string  `yaml:"arrival,omitempty" json:"arrival"` // default for APIs: constant | poisson
	// ReadPreference is the mode of the apps that use secondary reads (default: the classification's, secondaryPreferred).
	ReadPreference string           `yaml:"read_preference,omitempty" json:"readPreference,omitempty"`
	Apps           map[string]AppOv `yaml:"apps,omitempty" json:"apps"`
	APIs           map[string]APIOv `yaml:"apis,omitempty" json:"apis"`
}

func DefaultScenario() *Scenario {
	return &Scenario{Name: "default", Duration: Dur(10 * time.Minute), Warmup: Dur(1 * time.Minute), Profile: "steady",
		Multiplier: 1, Ramp: Dur(5 * time.Minute), Arrival: "constant", Apps: map[string]AppOv{}, APIs: map[string]APIOv{}}
}

func (s *Scenario) Normalise() {
	if s.Profile == "" {
		s.Profile = "steady"
	}
	if s.Multiplier == 0 && s.Profile == "steady" {
		s.Multiplier = 1
	}
	if s.Arrival == "" {
		s.Arrival = "constant"
	}
	if s.Apps == nil {
		s.Apps = map[string]AppOv{}
	}
	if s.APIs == nil {
		s.APIs = map[string]APIOv{}
	}
}

func (s *Scenario) Clone() *Scenario {
	b, _ := json.Marshal(s)
	var c Scenario
	_ = json.Unmarshal(b, &c)
	c.Normalise()
	return &c
}

func ParseScenario(raw []byte) (*Scenario, error) {
	var s Scenario
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	s.Normalise()
	if s.Profile != "steady" && s.Profile != "ramp" && s.Profile != "step" {
		return nil, fmt.Errorf("profile must be steady, ramp or step")
	}
	if s.Profile == "step" && len(s.Steps) == 0 {
		return nil, fmt.Errorf("profile step needs steps")
	}
	return &s, nil
}

// TotalDuration is the planned length of a run including warm-up.
func (s *Scenario) TotalDuration() time.Duration {
	if s.Profile == "step" {
		var t time.Duration
		for _, st := range s.Steps {
			t += st.Hold.D()
		}
		return s.Warmup.D() + t
	}
	return s.Warmup.D() + s.Duration.D()
}

// MultiplierAt is the global rate multiplier t after the start of the run (warm-up included) and the phase name.
func (s *Scenario) MultiplierAt(t time.Duration) (float64, string) {
	w := s.Warmup.D()
	switch s.Profile {
	case "ramp":
		if t < w {
			return 0, "warmup"
		}
		e := t - w
		if r := s.Ramp.D(); r > 0 && e < r {
			return s.Multiplier * float64(e) / float64(r), "ramp"
		}
		return s.Multiplier, "hold"
	case "step":
		if t < w {
			return s.Steps[0].Multiplier, "warmup"
		}
		e := t - w
		for i, st := range s.Steps {
			if e < st.Hold.D() {
				return st.Multiplier, fmt.Sprintf("step %d/%d", i+1, len(s.Steps))
			}
			e -= st.Hold.D()
		}
		return s.Steps[len(s.Steps)-1].Multiplier, "end"
	}
	if t < w {
		return s.Multiplier, "warmup"
	}
	return s.Multiplier, "steady"
}
