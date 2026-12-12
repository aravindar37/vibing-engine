package control

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"simengine/internal/metrics"
)

func esc(s string) string { return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) }

// metrics writes Prometheus text exposition. ?detail=app (default) or ?detail=api adds per-app or per-API series.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	var b strings.Builder
	line := func(name, labels string, v float64) {
		if labels != "" {
			fmt.Fprintf(&b, "%s{%s} %g\n", name, labels, v)
		} else {
			fmt.Fprintf(&b, "%s %g\n", name, v)
		}
	}
	emit := func(labels string, st *metrics.Stats) {
		sm := st.Cum().Summary()
		line("sim_requests_total", labels, float64(sm.Req))
		line("sim_errors_total", labels, float64(sm.Err))
		line("sim_dropped_total", labels, float64(sm.Dropped))
		line("sim_slow_requests_total", labels, float64(sm.Slow))
		line("sim_response_bytes_total", labels, float64(sm.Bytes))
		sep := ""
		if labels != "" {
			sep = ","
		}
		line("sim_latency_seconds", labels+sep+`quantile="0.5"`, sm.ClientP50/1000)
		line("sim_latency_seconds", labels+sep+`quantile="0.95"`, sm.ClientP95/1000)
		line("sim_latency_seconds", labels+sep+`quantile="0.99"`, sm.ClientP99/1000)
		line("sim_db_latency_seconds", labels+sep+`quantile="0.99"`, sm.DBP99/1000)
	}
	b.WriteString("# TYPE sim_requests_total counter\n# TYPE sim_errors_total counter\n# TYPE sim_latency_seconds gauge\n")
	line("sim_active_apps", "", float64(func() int {
		n := 0
		if s.Host != nil {
			for _, a := range s.M.Apps {
				if s.Host.IsActive(a.ID) {
					n++
				}
			}
		}
		return n
	}()))
	if c := s.Runner.Current(); c != nil {
		line("sim_run_inflight", "", float64(c.Inflight()))
	}
	if s.Host != nil {
		line("sim_open_connections", "", float64(s.Host.TotalConns("")))
	}
	emit("", s.Reg.Global)
	var ids []string
	for id := range s.Reg.Clusters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		emit(fmt.Sprintf(`cluster="%s"`, esc(id)), s.Reg.Clusters[id])
	}
	detail := r.URL.Query().Get("detail")
	if detail == "" || detail == "app" || detail == "api" {
		for _, a := range s.M.Apps {
			st := s.Reg.Apps[a.ID]
			if st.Cum().Req.Load() == 0 {
				continue
			}
			emit(fmt.Sprintf(`app="%s"`, a.ID), st)
			line("sim_pool_wait_seconds", fmt.Sprintf(`app="%s",quantile="0.99"`, a.ID), st.PoolWait().Quantiles(0.99)[0]/1e6)
		}
	}
	if detail == "api" {
		for _, a := range s.M.Apps {
			for _, api := range a.APIs {
				st := s.Reg.APIs[a.ID+"."+api.ID]
				if st.Cum().Req.Load() == 0 {
					continue
				}
				emit(fmt.Sprintf(`app="%s",api="%s"`, a.ID, esc(api.ID)), st)
			}
		}
	}
	fmt.Fprint(w, b.String())
}
