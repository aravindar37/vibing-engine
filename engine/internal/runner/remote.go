package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// RemoteHost drives an app runtime running in another process (--role=loadgen): it asks the api host
// to open and close pools through its /internal endpoints.
type RemoteHost struct {
	Base, Token string
	client      *http.Client
	mu          sync.Mutex
	active      map[string]bool
}

func NewRemoteHost(base, token string) *RemoteHost {
	return &RemoteHost{Base: base, Token: token, client: &http.Client{Timeout: 15 * time.Minute}, active: map[string]bool{}}
}

func (h *RemoteHost) post(ctx context.Context, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", h.Base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (h *RemoteHost) ActivateMany(ctx context.Context, ids []string) map[string]string {
	var out struct {
		Errors map[string]string `json:"errors"`
	}
	if err := h.post(ctx, "/internal/activate", map[string]any{"apps": ids}, &out); err != nil {
		errs := map[string]string{}
		for _, id := range ids {
			errs[id] = err.Error()
		}
		return errs
	}
	h.mu.Lock()
	for _, id := range ids {
		if _, bad := out.Errors[id]; !bad {
			h.active[id] = true
		}
	}
	h.mu.Unlock()
	return out.Errors
}

func (h *RemoteHost) DeactivateMany(ids []string) {
	_ = h.post(context.Background(), "/internal/deactivate", map[string]any{"apps": ids}, nil)
	h.mu.Lock()
	for _, id := range ids {
		delete(h.active, id)
	}
	h.mu.Unlock()
}

func (h *RemoteHost) SetRun(id string) {
	_ = h.post(context.Background(), "/internal/activate", map[string]any{"apps": []string{}, "runId": id}, nil)
}
func (h *RemoteHost) ResetRunState() {}
func (h *RemoteHost) IsActive(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active[id]
}
func (h *RemoteHost) TotalConns(string) int64 { return 0 }
