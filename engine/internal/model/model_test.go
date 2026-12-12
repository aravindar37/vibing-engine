package model

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"simengine/internal/defs"
	"simengine/internal/gen"
)

func load(t *testing.T) *Model {
	d, err := defs.Load("../../../app-definitions.json")
	if err != nil {
		t.Fatal(err)
	}
	anchor, _ := time.Parse(time.RFC3339, d.AnchorDefault)
	m, err := Build(d, 1, anchor)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Every API of every app must build a request, survive the wire encoding and substitute into its spec.
func TestAllAPIsRoundTrip(t *testing.T) {
	m := load(t)
	r := gen.NewSplitMix64(42)
	n := 0
	for _, a := range m.Apps {
		for _, api := range a.APIs {
			for i := 0; i < 20; i++ {
				req := a.BuildRequest(api, r)
				if strings.Contains(req.Path, "{") {
					t.Fatalf("%s %s: unresolved path %s", a.ID, api.ID, req.Path)
				}
				u, err := url.Parse(req.Path)
				if err != nil {
					t.Fatal(err)
				}
				body := map[string]any{}
				if len(req.Body) > 0 {
					if err := jsonUnmarshal(req.Body, &body); err != nil {
						t.Fatal(err)
					}
				}
				vals, err := api.ParseRequest(func(name string) string { return pathVal(api, u.Path, a.ID, name) }, req.Query, body)
				if err != nil {
					t.Fatalf("%s %s: %v (path %s)", a.ID, api.ID, err, req.Path)
				}
				for _, p := range api.Params {
					if !p.Optional {
						if _, ok := vals[p.Name]; !ok {
							t.Fatalf("%s %s: lost parameter %s", a.ID, api.ID, p.Name)
						}
					}
				}
				Subst(api.F, vals)
				Subst(api.Pipe, vals)
				n++
			}
		}
	}
	t.Logf("%d requests round-tripped", n)
}
