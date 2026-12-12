// Package secondary decides which apps and which API endpoints may read from a secondary member of a replica set, and
// sets the read preference of a connection string.
//
// Two ways to use a secondary are simulated, as real apps do them:
//
//   - "url": the app's connection string carries readPreference=<mode>, so every read of the app (find, aggregate,
//     count, distinct) may be served by a secondary. Only apps whose reads all tolerate stale data qualify.
//   - "ops": the connection string has no read preference (primary). The app chooses a read preference for single
//     operations, here the collection handle of the endpoints that tolerate stale data (reports, dashboards, search).
package secondary

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Scopes of an app in a scenario.
const (
	ScopeNone = ""
	ScopeURL  = "url"
	ScopeOps  = "ops"
)

// DefaultMode is the read preference used when neither the scenario nor the classification names one.
const DefaultMode = "secondaryPreferred"

// Class is the content of secondary-reads.json.
type Class struct {
	Mode  string `json:"mode"` // read preference of the apps that use secondaries
	Notes string `json:"notes,omitempty"`

	// App holds the blueprints (by id) whose reads all tolerate stale data: the value says why.
	App map[string]string `json:"app"`
	// Ops holds, for the other blueprints, the endpoints that tolerate stale data.
	Ops map[string][]string `json:"ops"`

	ops map[string]map[string]bool
}

// Load reads and checks the classification.
func Load(path string) (*Class, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Class
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Mode == "" {
		c.Mode = DefaultMode
	}
	if !ValidMode(c.Mode) {
		return nil, fmt.Errorf("%s: mode %q is not a read preference that can use a secondary", path, c.Mode)
	}
	c.ops = map[string]map[string]bool{}
	for bp, apis := range c.Ops {
		if _, both := c.App[bp]; both {
			return nil, fmt.Errorf("%s: blueprint %s is in both app and ops", path, bp)
		}
		m := map[string]bool{}
		for _, a := range apis {
			m[a] = true
		}
		c.ops[bp] = m
	}
	return &c, nil
}

// ValidMode reports whether mode is a read preference that can send a read to a secondary.
func ValidMode(mode string) bool {
	switch mode {
	case "secondary", "secondaryPreferred", "primaryPreferred", "nearest":
		return true
	}
	return false
}

// AppOK reports whether every read of the blueprint tolerates stale data (scope "url").
func (c *Class) AppOK(bp string) bool { _, ok := c.App[bp]; return ok }

// OpOK reports whether one endpoint of the blueprint tolerates stale data (scope "ops").
func (c *Class) OpOK(bp, api string) bool { return c.ops[bp][api] }

// OpsAny reports whether the blueprint has any endpoint for scope "ops".
func (c *Class) OpsAny(bp string) bool { return len(c.ops[bp]) > 0 }

// OpsFor reports whether an app with these endpoints (a variant has some of the blueprint's endpoints, not all) has one
// that tolerates stale data.
func (c *Class) OpsFor(bp string, apis []string) bool {
	for _, a := range apis {
		if c.ops[bp][a] {
			return true
		}
	}
	return false
}

// Check says whether an app of the blueprint, with these endpoints, may use the scope.
func (c *Class) Check(app, bp string, apis []string, scope string) error {
	switch scope {
	case ScopeNone:
		return nil
	case ScopeURL:
		if !c.AppOK(bp) {
			return fmt.Errorf("%s (%s): not classified as safe for a read preference in the connection string; every read of the app would have to tolerate stale data", app, bp)
		}
	case ScopeOps:
		if !c.OpsFor(bp, apis) {
			return fmt.Errorf("%s (%s): none of its endpoints is classified as safe for a read preference per operation", app, bp)
		}
	default:
		return fmt.Errorf("%s: secondary_reads must be %q or %q, not %q", app, ScopeURL, ScopeOps, scope)
	}
	return nil
}

// WithReadPreference returns the connection string with readPreference=mode. A readPreference already in the string
// is an error: the string would say two things.
func WithReadPreference(uri, mode string) (string, error) {
	if !ValidMode(mode) {
		return "", fmt.Errorf("read preference %q cannot use a secondary", mode)
	}
	base, query, hasQ := strings.Cut(uri, "?")
	if hasQ {
		for _, kv := range strings.Split(query, "&") {
			if strings.EqualFold(strings.SplitN(kv, "=", 2)[0], "readPreference") {
				return "", fmt.Errorf("the connection string already has a readPreference")
			}
		}
	}
	if i := strings.Index(base, "://"); i >= 0 && !strings.Contains(base[i+3:], "/") {
		base += "/"
	}
	if hasQ && query != "" {
		return base + "?" + query + "&readPreference=" + mode, nil
	}
	return base + "?readPreference=" + mode, nil
}
