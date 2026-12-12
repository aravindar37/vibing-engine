package seed

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"go.mongodb.org/mongo-driver/bson"
)

// NDJSONSink writes <dir>/<app>/<coll>.ndjson (MongoDB relaxed extended JSON, loadable with mongoimport).
// With dir == "" it is a counting null sink (dry run).
type NDJSONSink struct {
	Dir   string
	Total atomic.Int64
	Bytes atomic.Int64
}

func (s *NDJSONSink) OpenApp(ctx context.Context, appID, db string) (AppSink, error) {
	a := &fileApp{s: s, dir: filepath.Join(s.Dir, appID), files: map[string]*fileOut{}}
	if s.Dir != "" {
		if err := os.MkdirAll(a.dir, 0o755); err != nil {
			return nil, err
		}
	}
	return a, nil
}

type fileOut struct {
	mu sync.Mutex
	f  *os.File
	w  *bufio.Writer
}

type fileApp struct {
	s     *NDJSONSink
	dir   string
	mu    sync.Mutex
	files map[string]*fileOut
	mf    *Manifest
}

func (a *fileApp) out(coll string) (*fileOut, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if o, ok := a.files[coll]; ok {
		return o, nil
	}
	f, err := os.OpenFile(filepath.Join(a.dir, coll+".ndjson"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	o := &fileOut{f: f, w: bufio.NewWriterSize(f, 1<<20)}
	a.files[coll] = o
	return o, nil
}

func (a *fileApp) ExistingCount(ctx context.Context, coll string) (int64, error) { return 0, nil }

func (a *fileApp) Drop(ctx context.Context, coll string) error {
	if a.s.Dir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(a.dir, coll+".ndjson"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (a *fileApp) Insert(ctx context.Context, coll string, docs []any) error {
	a.s.Total.Add(int64(len(docs)))
	if a.s.Dir == "" {
		return nil
	}
	o, err := a.out(coll)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, d := range docs {
		b, err := bson.MarshalExtJSON(d, false, false)
		if err != nil {
			return err
		}
		a.s.Bytes.Add(int64(len(b) + 1))
		o.w.Write(b)
		o.w.WriteByte('\n')
	}
	return nil
}

func (a *fileApp) SyncIndexes(ctx context.Context, coll string, want []IndexSpec, dropExtra bool) ([]string, []string, error) {
	var names []string
	for _, ix := range want {
		names = append(names, ix.Name())
	}
	if a.s.Dir != "" && len(names) > 0 {
		b, _ := json.MarshalIndent(names, "", " ")
		_ = os.WriteFile(filepath.Join(a.dir, coll+".indexes.json"), b, 0o644)
	}
	return names, nil, nil
}

func (a *fileApp) WriteManifest(ctx context.Context, m *Manifest) error {
	a.mf = m
	if a.s.Dir == "" {
		return nil
	}
	b, _ := json.MarshalIndent(m, "", " ")
	return os.WriteFile(filepath.Join(a.dir, "manifest.json"), b, 0o644)
}

func (a *fileApp) ReadManifest(ctx context.Context) (*Manifest, error)           { return a.mf, nil }
func (a *fileApp) IndexNames(ctx context.Context, coll string) ([]string, error) { return nil, nil }

func (a *fileApp) Close(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, o := range a.files {
		o.w.Flush()
		o.f.Close()
	}
}
