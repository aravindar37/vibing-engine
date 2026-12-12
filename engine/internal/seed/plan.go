package seed

import (
	"fmt"
	"io"
	"sort"
	"time"

	"go.mongodb.org/mongo-driver/bson"

	"simengine/internal/defs"
	"simengine/internal/gen"
)

type PlanRow struct {
	App       *defs.App
	Docs      int
	AvgBytes  int
	DataBytes int64
	IdxBytes  int64
}

// idxEntryBytes estimates one index entry: key sizes plus 12 bytes of overhead.
func idxEntryBytes(c *defs.Coll, ixs string) int {
	sz := 12
	for _, k := range ParseIndex(ixs).Keys {
		sz += 16
		for _, f := range c.Fields {
			if f.Name == k {
				sz = sz - 16 + keyBytes(f.Gen)
			}
		}
	}
	return sz
}

func keyBytes(tok string) int {
	g, err := gen.Parse(tok)
	if err != nil {
		return 16
	}
	switch g.Kind {
	case "int", "grp", "bool":
		return 5
	case "dec", "money", "date", "future", "around":
		return 9
	case "ref":
		return 13
	case "enum", "word", "city", "place", "country":
		return 12
	case "arr":
		return 40
	}
	return 32
}

// Plan estimates documents and bytes for the selected apps by sampling documents.
func Plan(d *defs.Defs, apps []*defs.App, scale float64, anchor time.Time) ([]PlanRow, error) {
	var rows []PlanRow
	for _, a := range apps {
		gctx, fields, err := NewAppCtx(d, a, scale, anchor)
		if err != nil {
			return nil, err
		}
		row := PlanRow{App: a}
		for _, c := range d.AppColls(a) {
			n := gctx.Counts[c.Name]
			sample, sum := 50, 0
			if n < sample {
				sample = n
			}
			for r := 0; r < sample; r++ {
				b, _ := bson.Marshal(gen.MakeDoc(gctx, c.Name, fields[c.Name], r))
				sum += len(b)
			}
			avg := 0
			if sample > 0 {
				avg = sum / sample
			}
			row.Docs += n
			row.DataBytes += int64(n) * int64(avg)
			if a.Index == "indexed" {
				for _, ix := range c.Idx {
					row.IdxBytes += int64(n) * int64(idxEntryBytes(c, ix))
				}
			}
		}
		if row.Docs > 0 {
			row.AvgBytes = int(row.DataBytes / int64(row.Docs))
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func PrintPlan(w io.Writer, rows []PlanRow, assumedDocsPerSec float64, top int) {
	var docs, data, idx int64
	bySize := map[string]int{}
	byIdx := map[string]int{}
	for _, r := range rows {
		docs += int64(r.Docs)
		data += r.DataBytes
		idx += r.IdxBytes
		bySize[r.App.Size]++
		byIdx[r.App.Index]++
	}
	fmt.Fprintf(w, "apps: %d (sizes", len(rows))
	for _, t := range []string{"XS", "S", "M", "L", "XL"} {
		fmt.Fprintf(w, " %s=%d", t, bySize[t])
	}
	fmt.Fprintf(w, "; indexed=%d unindexed=%d)\n", byIdx["indexed"], byIdx["unindexed"])
	fmt.Fprintf(w, "documents: %d\n", docs)
	fmt.Fprintf(w, "estimated size: data %.2f GB + indexes %.2f GB (raw BSON, before compression)\n", float64(data)/1e9, float64(idx)/1e9)
	if assumedDocsPerSec > 0 {
		fmt.Fprintf(w, "estimated load time: about %.0f minutes at an assumed %.0f documents/s overall (not measured)\n", float64(docs)/assumedDocsPerSec/60, assumedDocsPerSec)
	}
	sorted := append([]PlanRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].DataBytes > sorted[j].DataBytes })
	if top > len(sorted) {
		top = len(sorted)
	}
	fmt.Fprintf(w, "largest %d apps:\n", top)
	for _, r := range sorted[:top] {
		fmt.Fprintf(w, "  %s %-34s %-2s %-9s %9d docs  %7.1f MB (avg %d B/doc)\n", r.App.ID, r.App.Name, r.App.Size, r.App.Index, r.Docs, float64(r.DataBytes+r.IdxBytes)/1e6, r.AvgBytes)
	}
}
