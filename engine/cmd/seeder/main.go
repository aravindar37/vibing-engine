// seeder populates the per-app MongoDB databases of the simulation engine.
//
//	seeder plan   --apps default                       show what would be seeded (documents, size, time)
//	seeder seed   --apps default --creds creds.json    seed the apps
//	seeder verify --apps default --creds creds.json    compare counts and indexes with the definitions
//	seeder list   --apps xl                            list the selected apps
//	seeder dump   --app app-0001 --coll tasks --rows 0-4   print generated documents (for cross-checks)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"simengine/internal/defs"
	"simengine/internal/gen"
	"simengine/internal/seed"
)

func usage() {
	fmt.Fprint(os.Stderr, `usage: seeder <plan|seed|verify|list|dump> [flags]

common flags:
  --defs FILE        app-definitions.json (default ../app-definitions.json)
  --apps SELECTOR    which apps: default | all | off | xl | batch:1 | batch:2 | size:M | cat:crm | idx:indexed | app-0007 | app-0001..app-0050
                     comma-separated union; prefix an item with - to remove it (default "default" = the 100 apps enabled by default)
  --scale N          data scale, multiplies every collection size and cap (default 1)
  --anchor TIME      anchor time for all dates, RFC 3339 (default: definitions' anchorDefault)

seed / verify flags:
  --creds FILE       per-app credentials JSON {"app-0001": {"uri": "..."} or {"username": "...", "password": "..."}}
  --uri-template S   for credentials with username/password, for example
                     "mongodb+srv://{user}:{pass}@cluster0.abcde.mongodb.net/?retryWrites=true&w=majority"
  --uri URI          one URI used for every app (a user that can write all the app databases); default: $SEED_URI
  --ndjson-dir DIR   write NDJSON files instead of connecting (loadable with mongoimport)
  --dry-run          generate documents and count them, write nothing
  --drop --yes       drop each collection before seeding (needs --yes)
  --resume           top up a partly filled collection (duplicate ids are ignored)
  --no-indexes       skip index creation/removal
  --indexes-only     leave the documents alone and only create the indexes of the app's profile (use after an app changed from unindexed to indexed)
  --keep-extra-indexes   do not drop indexes the profile does not want
  --app-workers N    apps seeded in parallel (default 4)
  --insert-workers N concurrent inserts per collection (default 2)
  --batch N          documents per insert (default 2000)
  --manifest-out F   write a manifest of what was seeded (default seed-manifest.json)
  --allow-growth     verify: more documents than seeded is fine
  --plan-only        seed: print the plan and stop
`)
}

type common struct {
	defsPath, apps, anchor string
	scale                  float64
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.defsPath, "defs", "../app-definitions.json", "")
	fs.StringVar(&c.apps, "apps", "default", "")
	fs.StringVar(&c.anchor, "anchor", "", "")
	fs.Float64Var(&c.scale, "scale", 1, "")
}

func (c *common) load() (*defs.Defs, []*defs.App, time.Time) {
	d, err := defs.Load(c.defsPath)
	fatal(err)
	apps, err := seed.Select(d, c.apps)
	fatal(err)
	a := c.anchor
	if a == "" {
		a = d.AnchorDefault
	}
	t, err := time.Parse(time.RFC3339, a)
	fatal(err)
	return d, apps, t
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "plan":
		cmdPlan(args)
	case "seed":
		cmdSeed(args, false)
	case "verify":
		cmdSeed(args, true)
	case "list":
		cmdList(args)
	case "dump":
		cmdDump(args)
	case "ping":
		cmdPing(args)
	default:
		usage()
		os.Exit(2)
	}
}

func cmdList(args []string) {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	d, apps, _ := c.load()
	for _, a := range apps {
		on := "-"
		if a.On {
			on = "ON"
		}
		fmt.Printf("%s %-3s %-2s %-9s %-24s %s\n", a.ID, on, a.Size, a.Index, a.BP, a.Name)
	}
	fmt.Printf("%d apps\n", len(apps))
	_ = d
}

func cmdPlan(args []string) {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	var c common
	c.register(fs)
	rate := fs.Float64("assumed-rate", 20000, "")
	top := fs.Int("top", 8, "")
	fs.Parse(args)
	d, apps, anchor := c.load()
	rows, err := seed.Plan(d, apps, c.scale, anchor)
	fatal(err)
	seed.PrintPlan(os.Stdout, rows, *rate, *top)
}

func cmdSeed(args []string, verify bool) {
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	var c common
	c.register(fs)
	creds := fs.String("creds", "", "")
	tmpl := fs.String("uri-template", "", "")
	uri := fs.String("uri", "", "")
	ndjson := fs.String("ndjson-dir", "", "")
	dry := fs.Bool("dry-run", false, "")
	drop := fs.Bool("drop", false, "")
	yes := fs.Bool("yes", false, "")
	resume := fs.Bool("resume", false, "")
	noIdx := fs.Bool("no-indexes", false, "")
	idxOnly := fs.Bool("indexes-only", false, "")
	keep := fs.Bool("keep-extra-indexes", false, "")
	appW := fs.Int("app-workers", 4, "")
	insW := fs.Int("insert-workers", 2, "")
	batch := fs.Int("batch", 2000, "")
	mout := fs.String("manifest-out", "seed-manifest.json", "")
	growth := fs.Bool("allow-growth", false, "")
	planOnly := fs.Bool("plan-only", false, "")
	rate := fs.Float64("assumed-rate", 20000, "")
	fs.Parse(args)
	if *uri == "" && *creds == "" && !*dry && *ndjson == "" {
		*uri = os.Getenv("SEED_URI") // keeps the password out of the command line and the process list
	}
	d, apps, anchor := c.load()
	if len(apps) == 0 {
		fatal(fmt.Errorf("no apps selected by %q", c.apps))
	}
	if *drop && !*yes {
		fatal(fmt.Errorf("--drop deletes data: add --yes to confirm"))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var sink seed.Sink
	var null *seed.NDJSONSink
	switch {
	case *dry || *ndjson != "":
		null = &seed.NDJSONSink{Dir: *ndjson}
		sink = null
	default:
		cfg := seed.MongoConfig{URI: *uri, URITemplate: *tmpl, MaxPool: uint64(*insW + 2)}
		if *creds != "" {
			m, err := seed.LoadCreds(*creds)
			fatal(err)
			cfg.Creds = m
		}
		if cfg.URI == "" && cfg.Creds == nil {
			fatal(fmt.Errorf("give --creds or --uri, or set SEED_URI (or use --dry-run / --ndjson-dir)"))
		}
		if cfg.Creds != nil {
			var missing []string
			for _, a := range apps {
				if _, ok := cfg.Creds[a.ID]; !ok && cfg.URI == "" {
					missing = append(missing, a.ID)
				}
			}
			if len(missing) > 0 {
				fatal(fmt.Errorf("no credentials for %d selected apps, first: %s", len(missing), strings.Join(missing[:min(len(missing), 5)], ", ")))
			}
		}
		sink = seed.NewMongoSink(cfg)
	}

	if verify {
		rows, err := seed.Verify(ctx, d, apps, sink, c.scale, *growth)
		fatal(err)
		bad := 0
		for _, r := range rows {
			if !r.OK {
				bad++
				fmt.Printf("MISMATCH %s.%s: have %d want %d, indexes have %d want %d  %s\n", r.App, r.Coll, r.Have, r.Want, r.IndexHave, r.IndexWant, r.Note)
			}
		}
		fmt.Printf("verified %d collections in %d apps: %d mismatches\n", len(rows), len(apps), bad)
		if bad > 0 {
			os.Exit(1)
		}
		return
	}

	plan, err := seed.Plan(d, apps, c.scale, anchor)
	fatal(err)
	seed.PrintPlan(os.Stdout, plan, *rate, 5)
	if *planOnly {
		return
	}
	var total int64
	for _, r := range plan {
		total += int64(r.Docs)
	}
	fmt.Printf("connections: up to %d at once (%d apps x %d)\n", *appW**insW+*appW, *appW, *insW+1)

	var progress atomic.Int64
	done := make(chan struct{})
	start := time.Now()
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				p := progress.Load()
				el := time.Since(start).Seconds()
				fmt.Printf("progress: %d / %d documents (%.0f%%), %.0f docs/s\n", p, total, float64(p)*100/float64(total), float64(p)/el)
			case <-done:
				return
			}
		}
	}()
	mfs, err := seed.Run(ctx, seed.Options{
		Defs: d, Apps: apps, Sink: sink, Anchor: anchor, Scale: c.scale, AppWorkers: *appW, InsertWorkers: *insW, BatchSize: *batch,
		Drop: *drop, Resume: *resume, NoIndexes: *noIdx, IndexesOnly: *idxOnly, KeepExtraIndexes: *keep, Progress: &progress,
		Log: func(f string, a ...any) { fmt.Printf(f+"\n", a...) },
	})
	close(done)
	sort.Slice(mfs, func(i, j int) bool { return mfs[i].App < mfs[j].App })
	if b, e := json.MarshalIndent(map[string]any{"anchor": anchor, "dataScale": c.scale, "defsSha": d.Hash, "apps": mfs}, "", " "); e == nil && *mout != "" {
		_ = os.WriteFile(*mout, b, 0o644)
		fmt.Println("manifest written to", *mout)
	}
	el := time.Since(start).Seconds()
	fmt.Printf("finished %d of %d apps: %d documents in %.0fs (%.0f docs/s)\n", len(mfs), len(apps), progress.Load(), el, float64(progress.Load())/maxf(el, 1e-9))
	if null != nil {
		fmt.Printf("generated %d documents, %.1f MB of extended JSON written\n", null.Total.Load(), float64(null.Bytes.Load())/1e6)
	}
	fatal(err)
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// ---- dump: canonical JSON used to compare against the Python reference implementation

func canon(v any) string {
	switch x := v.(type) {
	case string:
		b, _ := json.Marshal(x)
		return string(b)
	case int32:
		return strconv.Itoa(int(x))
	case float64:
		return fmt.Sprintf("%.2f", x)
	case bool:
		return strconv.FormatBool(x)
	case primitive.DateTime:
		return fmt.Sprintf(`{"$ms":%d}`, int64(x))
	case primitive.ObjectID:
		return fmt.Sprintf(`{"$oid":"%s"}`, x.Hex())
	case bson.A:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = canon(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	return fmt.Sprintf("%v", v)
}

func cmdDump(args []string) {
	fs := flag.NewFlagSet("dump", flag.ExitOnError)
	var c common
	c.register(fs)
	app := fs.String("app", "", "")
	coll := fs.String("coll", "", "")
	rows := fs.String("rows", "0-4", "")
	fs.Parse(args)
	d, _, anchor := c.load()
	a := d.App(*app)
	if a == nil {
		fatal(fmt.Errorf("unknown app %q", *app))
	}
	gctx, fields, err := seed.NewAppCtx(d, a, c.scale, anchor)
	fatal(err)
	cf, ok := fields[*coll]
	if !ok {
		fatal(fmt.Errorf("app %s has no collection %q", *app, *coll))
	}
	fmt.Printf("# %s.%s count=%d\n", *app, *coll, gctx.Counts[*coll])
	for _, span := range strings.Split(*rows, ",") {
		p := strings.SplitN(span, "-", 2)
		lo, _ := strconv.Atoi(p[0])
		hi := lo
		if len(p) == 2 {
			hi, _ = strconv.Atoi(p[1])
		}
		for r := lo; r <= hi; r++ {
			doc := gen.MakeDoc(gctx, *coll, cf, r)
			parts := make([]string, len(doc))
			for i, e := range doc {
				parts[i] = fmt.Sprintf("%q:%s", e.Key, canon(e.Value))
			}
			fmt.Println("{" + strings.Join(parts, ",") + "}")
		}
	}
}
