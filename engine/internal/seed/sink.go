package seed

import (
	"context"
	"time"
)

// IndexSpec is one index: keys in order, descending flags, from the definition string "a,-b".
type IndexSpec struct {
	Keys []string
	Desc []bool
}

func ParseIndex(s string) IndexSpec {
	var ix IndexSpec
	for _, k := range splitComma(s) {
		desc := len(k) > 0 && k[0] == '-'
		if desc {
			k = k[1:]
		}
		ix.Keys = append(ix.Keys, k)
		ix.Desc = append(ix.Desc, desc)
	}
	return ix
}

// Name is the MongoDB default index name, for example "user_id_1_created_at_-1".
func (ix IndexSpec) Name() string {
	n := ""
	for i, k := range ix.Keys {
		if i > 0 {
			n += "_"
		}
		d := "1"
		if ix.Desc[i] {
			d = "-1"
		}
		n += k + "_" + d
	}
	return n
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, ch := range s {
		if ch == ',' {
			out = append(out, cur)
			cur = ""
		} else {
			cur += string(ch)
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// Manifest is stored in each app database (collection _sim_seed, _id "seed") and aggregated locally.
type Manifest struct {
	App         string                `bson:"app" json:"app"`
	DB          string                `bson:"db" json:"db"`
	Anchor      time.Time             `bson:"anchor" json:"anchor"`
	DataScale   float64               `bson:"dataScale" json:"dataScale"`
	DefsSHA     string                `bson:"defsSha" json:"defsSha"`
	Tool        string                `bson:"tool" json:"tool"`
	IndexProfil string                `bson:"indexProfile" json:"indexProfile"`
	SeededAt    time.Time             `bson:"seededAt" json:"seededAt"`
	Collections map[string]CollResult `bson:"collections" json:"collections"`
}

type CollResult struct {
	Docs     int      `bson:"docs" json:"docs"`
	Inserted int      `bson:"inserted" json:"inserted"`
	Skipped  bool     `bson:"skipped" json:"skipped"`
	Indexes  []string `bson:"indexes" json:"indexes"`
	AvgBytes int      `bson:"avgBytes" json:"avgBytes"`
	Seconds  float64  `bson:"seconds" json:"seconds"`
}

// Sink is where documents go. Implementations: MongoDB, NDJSON files, and a counting null sink.
type Sink interface {
	// OpenApp prepares a connection or directory for one app. The returned AppSink is used by one goroutine at a time per call,
	// but Insert may be called concurrently.
	OpenApp(ctx context.Context, appID, db string) (AppSink, error)
}

type AppSink interface {
	ExistingCount(ctx context.Context, coll string) (int64, error)
	Drop(ctx context.Context, coll string) error
	// Insert adds documents unordered; duplicate-key errors are ignored (so a re-run is safe).
	Insert(ctx context.Context, coll string, docs []any) error
	// SyncIndexes creates the wanted indexes and, if dropExtra, removes every other index except _id. Returns names created / dropped.
	SyncIndexes(ctx context.Context, coll string, want []IndexSpec, dropExtra bool) (created, dropped []string, err error)
	WriteManifest(ctx context.Context, m *Manifest) error
	ReadManifest(ctx context.Context) (*Manifest, error)
	IndexNames(ctx context.Context, coll string) ([]string, error)
	Close(ctx context.Context)
}
