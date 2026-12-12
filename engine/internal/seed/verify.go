package seed

import (
	"context"
	"fmt"

	"simengine/internal/defs"
)

type VerifyRow struct {
	App, Coll            string
	Want, Have           int64
	IndexWant, IndexHave int
	OK                   bool
	Note                 string
}

// Verify compares collection counts and indexes with the definitions. With allowGrowth, more documents than seeded is fine
// (a load run inserts documents).
func Verify(ctx context.Context, d *defs.Defs, apps []*defs.App, sink Sink, scale float64, allowGrowth bool) ([]VerifyRow, error) {
	var rows []VerifyRow
	for _, a := range apps {
		as, err := sink.OpenApp(ctx, a.ID, a.DB)
		if err != nil {
			return rows, err
		}
		counts := Counts(d, a, scale)
		mf, err := as.ReadManifest(ctx)
		if err != nil {
			as.Close(ctx)
			return rows, err
		}
		if mf == nil {
			rows = append(rows, VerifyRow{App: a.ID, Coll: "(manifest)", Note: "no seed manifest found"})
		} else if mf.DataScale != scale {
			rows = append(rows, VerifyRow{App: a.ID, Coll: "(manifest)", Note: fmt.Sprintf("seeded with data scale %g, checking %g", mf.DataScale, scale)})
		}
		for _, c := range d.AppColls(a) {
			have, err := as.ExistingCount(ctx, c.Name)
			if err != nil {
				as.Close(ctx)
				return rows, err
			}
			names, _ := as.IndexNames(ctx, c.Name)
			wantIdx := 0
			if a.Index == "indexed" {
				wantIdx = len(c.Idx)
			}
			haveIdx := len(names) - 1 // minus _id_
			if haveIdx < 0 {
				haveIdx = 0
			}
			r := VerifyRow{App: a.ID, Coll: c.Name, Want: int64(counts[c.Name]), Have: have, IndexWant: wantIdx, IndexHave: haveIdx}
			okCount := have == r.Want || (allowGrowth && have >= r.Want)
			r.OK = okCount && haveIdx == wantIdx
			if !okCount {
				r.Note = "document count differs"
			}
			if haveIdx != wantIdx {
				if r.Note != "" {
					r.Note += "; "
				}
				r.Note += "index count differs"
			}
			rows = append(rows, r)
		}
		as.Close(ctx)
	}
	return rows, nil
}
