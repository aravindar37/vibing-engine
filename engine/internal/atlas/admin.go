package atlas

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Admin is a small Atlas Admin API client with HTTP digest authentication (API public/private key).
// NOTE: written from the API documentation; it has not been run against Atlas in this project.
type Admin struct {
	Public, Private, Group string
	Base                   string
	client                 http.Client
	nc                     int
}

func (a *Admin) base() string {
	if a.Base != "" {
		return a.Base
	}
	return "https://cloud.mongodb.com/api/atlas/v2"
}

func md5hex(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }

func parseChallenge(h string) map[string]string {
	out := map[string]string{}
	h = strings.TrimPrefix(h, "Digest ")
	for _, part := range strings.Split(h, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			out[k] = strings.Trim(v, `"`)
		}
	}
	return out
}

func (a *Admin) get(path string, q url.Values) ([]byte, error) {
	u := a.base() + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	do := func(auth string) (*http.Response, error) {
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("Accept", "application/vnd.atlas.2023-01-01+json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		a.client.Timeout = 30 * time.Second
		return a.client.Do(req)
	}
	resp, err := do("")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		ch := parseChallenge(resp.Header.Get("WWW-Authenticate"))
		resp.Body.Close()
		uri := "/api/atlas/v2" + path
		if len(q) > 0 {
			uri += "?" + q.Encode()
		}
		cn := make([]byte, 8)
		rand.Read(cn)
		cnonce := hex.EncodeToString(cn)
		a.nc++
		nc := fmt.Sprintf("%08x", a.nc)
		ha1 := md5hex(a.Public + ":" + ch["realm"] + ":" + a.Private)
		ha2 := md5hex("GET:" + uri)
		response := md5hex(ha1 + ":" + ch["nonce"] + ":" + nc + ":" + cnonce + ":auth:" + ha2)
		auth := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", cnonce="%s", nc=%s, qop=auth, response="%s", algorithm=MD5`,
			a.Public, ch["realm"], ch["nonce"], uri, cnonce, nc, response)
		resp, err = do(auth)
		if err != nil {
			return nil, err
		}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("rate limited (429), Retry-After %s", resp.Header.Get("Retry-After"))
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d: %.200s", resp.StatusCode, string(b))
	}
	return b, nil
}

func (a *Admin) json(path string, q url.Values) (any, error) {
	b, err := a.get(path, q)
	if err != nil {
		return nil, err
	}
	var v any
	return v, json.Unmarshal(b, &v)
}

// Measurements returns the last minutes of process metrics at 1-minute granularity.
func (a *Admin) Measurements(processID string) (any, error) {
	q := url.Values{"granularity": {"PT1M"}, "period": {"PT10M"}}
	for _, m := range []string{"SYSTEM_NORMALIZED_CPU_USER", "SYSTEM_NORMALIZED_CPU_IOWAIT", "PROCESS_NORMALIZED_CPU_USER", "CONNECTIONS",
		"DISK_PARTITION_IOPS_READ", "DISK_PARTITION_IOPS_WRITE", "QUERY_TARGETING_SCANNED_OBJECTS_PER_RETURNED", "SYSTEM_MEMORY_USED"} {
		q.Add("m", m)
	}
	return a.json("/groups/"+a.Group+"/processes/"+url.PathEscape(processID)+"/measurements", q)
}

func (a *Admin) SuggestedIndexes(processID string) (any, error) {
	return a.json("/groups/"+a.Group+"/processes/"+url.PathEscape(processID)+"/performanceAdvisor/suggestedIndexes", nil)
}

func (a *Admin) SlowQueries(processID string) (any, error) {
	return a.json("/groups/"+a.Group+"/processes/"+url.PathEscape(processID)+"/performanceAdvisor/slowQueryLogs", url.Values{"duration": {"3600000"}, "nLogs": {"100"}})
}
