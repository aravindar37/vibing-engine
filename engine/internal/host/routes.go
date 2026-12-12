package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/mongo"

	"simengine/internal/model"
)

// Register adds one route per API of every app: <METHOD> /apps/<app-id><path>.
func (h *Host) Register(mux *http.ServeMux) {
	for _, a := range h.M.Apps {
		ar := h.apps[a.ID]
		for _, api := range a.APIs {
			mux.HandleFunc(api.Method+" /apps/"+a.ID+api.Path, h.handler(ar, api))
		}
	}
}

func jsonErr(w http.ResponseWriter, status int, class, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Sim-Err", class)
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{"ok": false, "error": msg})
	w.Write(b)
}

func classify(err error) (int, string) {
	switch {
	case errors.Is(err, errNothingToDelete):
		return http.StatusNotFound, "nothing_to_delete"
	case errors.Is(err, context.DeadlineExceeded), mongo.IsTimeout(err):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, context.Canceled):
		return 499, "canceled"
	case mongo.IsDuplicateKeyError(err):
		return http.StatusInternalServerError, "duplicate_key"
	case mongo.IsNetworkError(err):
		return http.StatusBadGateway, "network"
	}
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		if ce.Code == 50 {
			return http.StatusGatewayTimeout, "timeout"
		}
		return http.StatusInternalServerError, "db_error"
	}
	if strings.Contains(err.Error(), "server selection") {
		return http.StatusBadGateway, "unavailable"
	}
	return http.StatusInternalServerError, "db_error"
}

func (h *Host) handler(ar *AppRT, api *model.API) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ar.inflight.Add(1)
		defer ar.inflight.Add(-1)
		switch ar.state.Load() {
		case StateActive:
		default:
			// OFF apps and apps without a pool answer 503, so a stray caller is visible in the logs.
			jsonErr(w, http.StatusServiceUnavailable, "app_disabled", "app disabled")
			return
		}
		var body map[string]any
		if r.ContentLength != 0 && r.Body != nil {
			b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				jsonErr(w, http.StatusBadRequest, "bad_request", err.Error())
				return
			}
			if len(b) > 0 {
				if err := json.Unmarshal(b, &body); err != nil {
					jsonErr(w, http.StatusBadRequest, "bad_request", "bad JSON body")
					return
				}
			}
		}
		vals, err := api.ParseRequest(r.PathValue, r.URL.Query(), body)
		if err != nil {
			jsonErr(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		var res result
		var dbMS float64
		if h.Cfg.Stub {
			res = result{n: 1, docs: []string{`{"stub":true}`}}
		} else {
			ctx, cancel := context.WithTimeout(r.Context(), time.Duration(h.Cfg.Pool.MaxTimeMS)*time.Millisecond+time.Second)
			defer cancel()
			t0 := time.Now()
			res, err = h.exec(ctx, ar, api, vals, ar.rnd(h))
			dbMS = float64(time.Since(t0).Microseconds()) / 1000
			w.Header().Set("X-Sim-DB-Ms", strconv.FormatFloat(dbMS, 'f', 3, 64))
			if err != nil {
				status, class := classify(err)
				w.Header().Set("X-Sim-Docs", "0")
				if class == "nothing_to_delete" {
					w.Header().Set("X-Sim-Skip", "1")
				}
				jsonErr(w, status, class, err.Error())
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Sim-Docs", strconv.Itoa(res.n))
		var sb strings.Builder
		fmt.Fprintf(&sb, `{"ok":true,"n":%d`, res.n)
		if len(res.docs) > 0 {
			sb.WriteString(`,"docs":[`)
			sb.WriteString(strings.Join(res.docs, ","))
			sb.WriteByte(']')
		}
		sb.WriteByte('}')
		io.WriteString(w, sb.String())
	}
}

// RegisterInternal adds the endpoints the load generator uses when it runs on another host.
func (h *Host) RegisterInternal(mux *http.ServeMux, token string) {
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("POST /internal/activate", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Apps  []string `json:"apps"`
			RunID string   `json:"runId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.RunID != "" {
			h.SetRun(req.RunID)
		}
		errs := h.ActivateMany(r.Context(), req.Apps)
		json.NewEncoder(w).Encode(map[string]any{"errors": errs})
	}))
	mux.HandleFunc("POST /internal/deactivate", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Apps []string `json:"apps"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.DeactivateMany(req.Apps)
		w.Write([]byte(`{}`))
	}))
}

// ActivateMany opens pools for the apps with bounded parallelism (the open rate limiter does the pacing).
func (h *Host) ActivateMany(ctx context.Context, ids []string) map[string]string {
	errs := map[string]string{}
	var mu = make(chan struct{}, 1)
	sem := make(chan struct{}, 16)
	done := make(chan struct{})
	n := len(ids)
	if n == 0 {
		return errs
	}
	for _, id := range ids {
		sem <- struct{}{}
		go func(id string) {
			defer func() { <-sem; done <- struct{}{} }()
			if err := h.Activate(ctx, id); err != nil {
				mu <- struct{}{}
				errs[id] = err.Error()
				<-mu
			}
		}(id)
	}
	for i := 0; i < n; i++ {
		<-done
	}
	return errs
}

func (h *Host) DeactivateMany(ids []string) {
	done := make(chan struct{})
	for _, id := range ids {
		go func(id string) { h.Deactivate(id); done <- struct{}{} }(id)
	}
	for range ids {
		<-done
	}
}

// Listener is a convenience for tests.
func Listener() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
