package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"simengine/internal/gen"
	"simengine/internal/host"
	"simengine/internal/model"
	"simengine/internal/seed"
)

// smoke calls every endpoint of the selected apps a few times through the real HTTP path and reports failures.
// Write endpoints (insert, update, delete, bulk, transaction) only run for the apps in writeSel, because they
// change the seeded data a little.
func smoke(h *host.Host, m *model.Model, base string, sel, writeSel string, n int) bool {
	apps, err := seed.Select(m.Defs, sel)
	fatal(err)
	writeApps := map[string]bool{}
	if writeSel != "" {
		wa, err := seed.Select(m.Defs, writeSel)
		fatal(err)
		for _, a := range wa {
			writeApps[a.ID] = true
		}
	}
	var ids []string
	for _, a := range apps {
		ids = append(ids, a.ID)
	}
	fmt.Printf("smoke: opening %d pools (at most %d per second)...\n", len(ids), h.Cfg.Pool.OpenPerSec)
	t0 := time.Now()
	errs := h.ActivateMany(context.Background(), ids)
	for id, e := range errs {
		fmt.Printf("  pool failed %s: %s\n", id, e)
	}
	fmt.Printf("smoke: pools open in %s\n", time.Since(t0).Round(time.Second))

	type fail struct{ app, api, op, msg string }
	var mu sync.Mutex
	var fails []fail
	type tally struct{ ok, bad, skipped int }
	byOp := map[string]*tally{}
	var warnings []string
	client := &http.Client{Timeout: 30 * time.Second}
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, a := range apps {
		if _, bad := errs[a.ID]; bad {
			continue
		}
		app := m.ByID[a.ID]
		if w := h.Info(a.ID).Warn; w != "" {
			warnings = append(warnings, a.ID+": "+w)
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r := gen.NewSplitMix64(gen.Seed("smoke", app.ID))
			for _, api := range app.APIs {
				if !api.Read && !writeApps[app.ID] {
					continue
				}
				for i := 0; i < n; i++ {
					req := app.BuildRequest(api, r)
					u := base + req.Path
					if len(req.Query) > 0 {
						u += "?" + url.Values(req.Query).Encode()
					}
					var body io.Reader
					if len(req.Body) > 0 {
						body = strings.NewReader(string(req.Body))
					}
					hr, _ := http.NewRequest(req.Method, u, body)
					if body != nil {
						hr.Header.Set("Content-Type", "application/json")
					}
					resp, err := client.Do(hr)
					status, msg := 0, ""
					if err != nil {
						msg = err.Error()
					} else {
						b, _ := io.ReadAll(resp.Body)
						resp.Body.Close()
						status = resp.StatusCode
						if status != 200 {
							msg = fmt.Sprintf("HTTP %d %s", status, strings.TrimSpace(string(b)))
						}
					}
					mu.Lock()
					t := byOp[api.Op]
					if t == nil {
						t = &tally{}
						byOp[api.Op] = t
					}
					switch {
					case status == 200:
						t.ok++
					case status == 404 && resp != nil && resp.Header.Get("X-Sim-Skip") == "1":
						t.skipped++
					default:
						t.bad++
						fails = append(fails, fail{app.ID, api.ID, api.Op, msg})
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	h.DeactivateMany(ids)
	var ops []string
	for o := range byOp {
		ops = append(ops, o)
	}
	sort.Strings(ops)
	total, bad := 0, 0
	fmt.Printf("\n%-18s %8s %8s %8s\n", "operation", "ok", "failed", "skipped")
	for _, o := range ops {
		t := byOp[o]
		fmt.Printf("%-18s %8d %8d %8d\n", o, t.ok, t.bad, t.skipped)
		total += t.ok + t.bad + t.skipped
		bad += t.bad
	}
	fmt.Printf("\n%d requests, %d failed, %d pool failures\n", total, bad, len(errs))
	sort.Slice(fails, func(i, j int) bool { return fails[i].app+fails[i].api < fails[j].app+fails[j].api })
	seen := map[string]bool{}
	shown := 0
	for _, f := range fails {
		k := f.op + "|" + f.msg
		if len(k) > 160 {
			k = k[:160]
		}
		if seen[k] && shown > 10 {
			continue
		}
		seen[k] = true
		if shown++; shown > 40 {
			break
		}
		fmt.Printf("  FAIL %s.%s (%s): %.300s\n", f.app, f.api, f.op, f.msg)
	}
	for i, w := range warnings {
		if i < 5 {
			fmt.Println("  WARN", w)
		}
	}
	return bad == 0 && len(errs) == 0
}
