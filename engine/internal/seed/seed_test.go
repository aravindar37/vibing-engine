package seed

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"simengine/internal/defs"
)

const defsPath = "../../../app-definitions.json"

var anchor = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func load(t *testing.T) *defs.Defs {
	d, err := defs.Load(defsPath)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSelect(t *testing.T) {
	d := load(t)
	n := func(sel string) int {
		a, err := Select(d, sel)
		if err != nil {
			t.Fatal(err)
		}
		return len(a)
	}
	for sel, want := range map[string]int{"default": 100, "all": 600, "off": 500, "xl": 10, "size:XL": 10, "app-0001..app-0010": 10, "1..50": 50,
		"default,-xl": 100, "all,-default": 500, "app-0007,app-0007": 1, "idx:indexed": 312, "cat:crm": 5, "7": 1,
		"batch:1": 300, "batch:2": 300, "batch:2,idx:indexed": 402, "batch:2,-idx:indexed": 90, "batch:2,-xl": 295, "app-0301..app-0600": 300, "301": 1} {
		if got := n(sel); got != want {
			t.Errorf("%q selected %d, want %d", sel, got, want)
		}
	}
	if _, err := Select(d, "nonsense"); err == nil {
		t.Error("expected an error for an unknown selector")
	}
	if _, err := Select(d, "batch:x"); err == nil {
		t.Error("expected an error for a bad batch")
	}
	// the apps of batch 2 are all selected by batch:2 and none by default
	b2, _ := Select(d, "batch:2")
	def, _ := Select(d, "default")
	for _, a := range b2 {
		if a.On || a.Batch != 2 {
			t.Errorf("%s: on=%v batch=%d", a.ID, a.On, a.Batch)
		}
	}
	for _, a := range def {
		if a.Batch != 1 {
			t.Errorf("default app %s is not in batch 1", a.ID)
		}
	}
}

func TestIndexNames(t *testing.T) {
	if got := ParseIndex("user_id,status,-created_at").Name(); got != "user_id_1_status_1_created_at_-1" {
		t.Fatal(got)
	}
}

type memSink struct {
	mu      sync.Mutex
	docs    map[string]map[string]bool // coll -> ids
	idx     map[string][]IndexSpec
	dropped map[string]bool
	mf      *Manifest
	extra   bool
}

func newMem() *memSink {
	return &memSink{docs: map[string]map[string]bool{}, idx: map[string][]IndexSpec{}, dropped: map[string]bool{}}
}
func (m *memSink) OpenApp(ctx context.Context, appID, db string) (AppSink, error) { return m, nil }
func (m *memSink) ExistingCount(ctx context.Context, coll string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.docs[coll])), nil
}
func (m *memSink) Drop(ctx context.Context, coll string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.docs, coll)
	return nil
}
func (m *memSink) Insert(ctx context.Context, coll string, docs []any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.docs[coll] == nil {
		m.docs[coll] = map[string]bool{}
	}
	for _, d := range docs {
		m.docs[coll][d.(bson.D)[0].Value.(primitive.ObjectID).Hex()] = true
	}
	return nil
}
func (m *memSink) SyncIndexes(ctx context.Context, coll string, want []IndexSpec, dropExtra bool) ([]string, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.idx[coll] = want
	m.extra = dropExtra
	return nil, nil, nil
}
func (m *memSink) WriteManifest(ctx context.Context, mf *Manifest) error { m.mf = mf; return nil }
func (m *memSink) ReadManifest(ctx context.Context) (*Manifest, error)   { return m.mf, nil }
func (m *memSink) IndexNames(ctx context.Context, coll string) ([]string, error) {
	return nil, nil
}
func (m *memSink) Close(ctx context.Context) {}

func opts(d *defs.Defs, ids string, s Sink) Options {
	apps, _ := Select(d, ids)
	return Options{Defs: d, Apps: apps, Sink: s, Anchor: anchor, Scale: 1, AppWorkers: 1, InsertWorkers: 3, BatchSize: 97}
}

func TestSeedAndRerun(t *testing.T) {
	d := load(t)
	m := newMem()
	o := opts(d, "app-0003", m) // a small unindexed app
	mfs, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	a := d.App("app-0003")
	for _, c := range d.AppColls(a) {
		want := d.DocCount(c.Size, a.Size, 1)
		if len(m.docs[c.Name]) != want {
			t.Errorf("%s: %d documents, want %d", c.Name, len(m.docs[c.Name]), want)
		}
		if len(m.idx[c.Name]) != 0 {
			t.Errorf("%s: unindexed app must want no indexes, got %v", c.Name, m.idx[c.Name])
		}
	}
	if !m.extra {
		t.Error("unindexed app must drop extra indexes by default")
	}
	if len(mfs) != 1 || mfs[0].IndexProfil != "unindexed" {
		t.Fatal("manifest missing")
	}
	// second run: everything is already there, nothing is inserted
	mfs, err = Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range mfs[0].Collections {
		if !c.Skipped || c.Inserted != 0 {
			t.Errorf("%s: expected skip on re-run", name)
		}
	}
}

func TestIndexedAppGetsIndexes(t *testing.T) {
	d := load(t)
	m := newMem()
	if _, err := Run(context.Background(), opts(d, "app-0002..app-0002", m)); err != nil { // app-0002 is unindexed; use an indexed one
		t.Fatal(err)
	}
	var idxApp string
	for _, a := range d.Apps {
		if a.Index == "indexed" && a.Size == "XS" {
			idxApp = a.ID
			break
		}
	}
	m = newMem()
	if _, err := Run(context.Background(), opts(d, idxApp, m)); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, c := range d.AppColls(d.App(idxApp)) {
		total += len(m.idx[c.Name])
		if len(m.idx[c.Name]) != len(c.Idx) {
			t.Errorf("%s: %d indexes, want %d", c.Name, len(m.idx[c.Name]), len(c.Idx))
		}
	}
	if total == 0 {
		t.Fatal("indexed app got no indexes")
	}
}

func TestPartialCollectionNeedsResume(t *testing.T) {
	d := load(t)
	m := newMem()
	o := opts(d, "app-0003", m)
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	coll := d.AppColls(d.App("app-0003"))[1].Name
	n := 0
	for id := range m.docs[coll] {
		delete(m.docs[coll], id)
		if n++; n == 5 {
			break
		}
	}
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("partial collection must fail without --resume")
	}
	o.Resume = true
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	want := d.DocCount(d.AppColls(d.App("app-0003"))[1].Size, d.App("app-0003").Size, 1)
	if len(m.docs[coll]) != want {
		t.Fatalf("after resume %d documents, want %d", len(m.docs[coll]), want)
	}
	o.Drop, o.Resume = true, false
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func TestNDJSONOutput(t *testing.T) {
	d := load(t)
	dir := t.TempDir()
	s := &NDJSONSink{Dir: dir}
	if _, err := Run(context.Background(), opts(d, "app-0001,app-0003", s)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"app-0001", "app-0003"} {
		a := d.App(id)
		for _, c := range d.AppColls(a) {
			f, err := os.Open(filepath.Join(dir, id, c.Name+".ndjson"))
			if err != nil {
				t.Fatal(err)
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 1<<20), 1<<24)
			ids := map[string]bool{}
			for sc.Scan() {
				var doc map[string]any
				if err := json.Unmarshal(sc.Bytes(), &doc); err != nil {
					t.Fatalf("%s.%s: bad JSON line: %v", id, c.Name, err)
				}
				ids[doc["_id"].(map[string]any)["$oid"].(string)] = true
				if len(doc) != len(c.Fields)+1 {
					t.Fatalf("%s.%s: document has %d keys, want %d", id, c.Name, len(doc), len(c.Fields)+1)
				}
			}
			f.Close()
			if want := d.DocCount(c.Size, a.Size, 1); len(ids) != want {
				t.Errorf("%s.%s: %d unique ids, want %d", id, c.Name, len(ids), want)
			}
		}
	}
}

func TestPlan(t *testing.T) {
	d := load(t)
	apps, _ := Select(d, "default")
	rows, err := Plan(d, apps, 1, anchor)
	if err != nil {
		t.Fatal(err)
	}
	docs := 0
	for _, r := range rows {
		docs += r.Docs
	}
	if len(rows) != 100 || docs < 4000000 || docs > 6000000 {
		t.Fatalf("%d apps, %d documents", len(rows), docs)
	}
}

// An app that changed from unindexed to indexed gets its indexes without any document being written, even when the collections hold
// a different number of documents than the definitions (earlier load runs inserted and deleted documents).
func TestIndexesOnlyLeavesDocuments(t *testing.T) {
	d := load(t)
	a := d.App("app-0014") // unindexed before the index share was raised to 60%, indexed now
	if a.Index != "indexed" {
		t.Fatalf("app-0014 is %s, want indexed", a.Index)
	}
	m := newMem()
	coll := d.AppColls(a)[0].Name
	m.docs[coll] = map[string]bool{"1": true, "2": true} // far fewer than the definitions say
	o := opts(d, "app-0014", m)
	o.IndexesOnly = true
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(m.docs[coll]) != 2 {
		t.Fatalf("documents changed: %d, want 2", len(m.docs[coll]))
	}
	for _, c := range d.AppColls(a) {
		if len(m.idx[c.Name]) != len(c.Idx) {
			t.Errorf("%s: %d indexes, want %d", c.Name, len(m.idx[c.Name]), len(c.Idx))
		}
	}
	// without the flag the same state is refused
	o.IndexesOnly = false
	if _, err := Run(context.Background(), o); err == nil {
		t.Fatal("a partly filled collection must still fail without --resume")
	}
}
