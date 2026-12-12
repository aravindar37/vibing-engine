// Package control is the control plane: persistent state, REST API, Prometheus metrics and the web UI.
package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"simengine/internal/config"
	"simengine/internal/defs"
	"simengine/internal/seed"
)

// Store persists what the UI edits. state.json holds the working scenario, saved scenarios and the cluster
// topology; secrets.json (mode 600) holds every connection string, which the UI can write but never read back.
type Store struct {
	dir string
	mu  sync.Mutex

	Working    *config.Scenario
	Saved      map[string]*config.Scenario
	Clusters   []config.Cluster // overrides the config file when present
	Rules      []config.Rule
	hasTopo    bool
	URIs       map[string]string // app id -> full URI override
	ClusterURI map[string]string // cluster id -> URI or template
	MonitorURI map[string]string
}

type stateFile struct {
	Working  *config.Scenario            `json:"working"`
	Saved    map[string]*config.Scenario `json:"saved"`
	Clusters []config.Cluster            `json:"clusters,omitempty"`
	Rules    []config.Rule               `json:"rules,omitempty"`
	HasTopo  bool                        `json:"hasTopology"`
}

type secretsFile struct {
	AppURIs     map[string]string `json:"appUris"`
	ClusterURIs map[string]string `json:"clusterUris"`
	MonitorURIs map[string]string `json:"monitorUris"`
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, Working: config.DefaultScenario(), Saved: map[string]*config.Scenario{}, URIs: map[string]string{},
		ClusterURI: map[string]string{}, MonitorURI: map[string]string{}}
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		var sf stateFile
		if err := json.Unmarshal(b, &sf); err != nil {
			return nil, fmt.Errorf("state.json: %w", err)
		}
		if sf.Working != nil {
			s.Working = sf.Working
			s.Working.Normalise()
		}
		if sf.Saved != nil {
			s.Saved = sf.Saved
		}
		s.Clusters, s.Rules, s.hasTopo = sf.Clusters, sf.Rules, sf.HasTopo
	}
	if b, err := os.ReadFile(filepath.Join(dir, "secrets.json")); err == nil {
		var sf secretsFile
		if err := json.Unmarshal(b, &sf); err != nil {
			return nil, fmt.Errorf("secrets.json: %w", err)
		}
		if sf.AppURIs != nil {
			s.URIs = sf.AppURIs
		}
		if sf.ClusterURIs != nil {
			s.ClusterURI = sf.ClusterURIs
		}
		if sf.MonitorURIs != nil {
			s.MonitorURI = sf.MonitorURIs
		}
	}
	return s, nil
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// saveLocked writes both files. The caller holds s.mu.
func (s *Store) saveLocked() error {
	sf := stateFile{Working: s.Working, Saved: s.Saved, Clusters: s.Clusters, Rules: s.Rules, HasTopo: s.hasTopo}
	b, _ := json.MarshalIndent(sf, "", " ")
	if err := writeAtomic(filepath.Join(s.dir, "state.json"), b, 0o644); err != nil {
		return err
	}
	sec := secretsFile{AppURIs: s.URIs, ClusterURIs: s.ClusterURI, MonitorURIs: s.MonitorURI}
	b, _ = json.MarshalIndent(sec, "", " ")
	return writeAtomic(filepath.Join(s.dir, "secrets.json"), b, 0o600)
}

// Scenario returns a copy of the working scenario.
func (s *Store) Scenario() *config.Scenario {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Working.Clone()
}

// Update changes the working scenario under the lock and saves it.
func (s *Store) Update(f func(sc *config.Scenario)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s.Working)
	s.Working.Normalise()
	return s.saveLocked()
}

func (s *Store) AppURI(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.URIs[id]
}

func (s *Store) SetAppURI(id, uri string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if uri == "" {
		delete(s.URIs, id)
	} else {
		s.URIs[id] = uri
	}
	return s.saveLocked()
}

func (s *Store) savedNamesLocked() []string {
	var n []string
	for k := range s.Saved {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// ---- topology

// ApplyTopology merges the config file's clusters with the UI's, fills in URIs from the secrets, resolves the
// rules into an app to cluster assignment and installs the result into the config.
func (s *Store) ApplyTopology(cfg *config.Config, d *defs.Defs, fileClusters []config.Cluster, fileRules []config.Rule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cl, rules := fileClusters, fileRules
	if s.hasTopo {
		cl, rules = s.Clusters, s.Rules
	}
	if len(cl) == 0 {
		cl = []config.Cluster{{ID: "cluster-1", Name: "Cluster 1", Tier: "M10"}}
	}
	out := make([]config.Cluster, len(cl))
	for i, c := range cl {
		for _, fc := range fileClusters { // URIs from the config file stay unless the UI replaced them
			if fc.ID == c.ID {
				c.URI, c.MonitorURI = fc.URI, fc.MonitorURI
				if len(c.AtlasProcessIDs) == 0 {
					c.AtlasProcessIDs = fc.AtlasProcessIDs
				}
			}
		}
		if u, ok := s.ClusterURI[c.ID]; ok && u != "" {
			c.URI = u
		}
		if u, ok := s.MonitorURI[c.ID]; ok && u != "" {
			c.MonitorURI = u
		}
		out[i] = c
	}
	assign := map[string]string{}
	for _, a := range d.Apps {
		assign[a.ID] = out[0].ID
	}
	for _, r := range rules {
		apps, err := seed.Select(d, r.Apps)
		if err != nil {
			return fmt.Errorf("cluster rule %q: %w", r.Apps, err)
		}
		found := false
		for _, c := range out {
			if c.ID == r.Cluster {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("cluster rule %q: unknown cluster %q", r.Apps, r.Cluster)
		}
		for _, a := range apps {
			assign[a.ID] = r.Cluster
		}
	}
	cfg.SetTopology(out, rules, assign)
	return nil
}

// SetTopology stores UI edits. A cluster's URI is only replaced when a new one is sent (write-only).
func (s *Store) SetTopology(cl []config.Cluster, uris, monitors map[string]string, rules []config.Rule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := map[string]bool{}
	for _, c := range cl {
		keep[c.ID] = true
		c.URI, c.MonitorURI = "", ""
	}
	for id := range s.ClusterURI {
		if !keep[id] {
			delete(s.ClusterURI, id)
			delete(s.MonitorURI, id)
		}
	}
	for id, u := range uris {
		if u != "" {
			s.ClusterURI[id] = u
		}
	}
	for id, u := range monitors {
		if u != "" {
			s.MonitorURI[id] = u
		}
	}
	clean := make([]config.Cluster, len(cl))
	for i, c := range cl {
		c.URI, c.MonitorURI = "", ""
		clean[i] = c
	}
	s.Clusters, s.Rules, s.hasTopo = clean, rules, true
	return s.saveLocked()
}

func (s *Store) HasClusterURI(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ClusterURI[id] != ""
}
