package defs

import "testing"

const path = "../../../app-definitions.json"

func TestLoadAndCounts(t *testing.T) {
	d, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Apps) != 600 || len(d.Blueprints) != 120 {
		t.Fatalf("%d apps, %d blueprints", len(d.Apps), len(d.Blueprints))
	}
	on, xl, indexed := 0, 0, 0
	var batch [3]struct{ apps, indexed, on, xl int }
	for _, a := range d.Apps {
		if a.Batch != 1 && a.Batch != 2 {
			t.Fatalf("%s: batch %d", a.ID, a.Batch)
		}
		if (a.Batch == 1) != (a.ID <= "app-0300") {
			t.Errorf("%s is in batch %d", a.ID, a.Batch)
		}
		b := &batch[a.Batch]
		b.apps++
		if a.On {
			b.on++
		}
		if a.Size == "XL" {
			b.xl++
		}
		if a.Index == "indexed" {
			b.indexed++
		}
		if a.On {
			on++
			if a.Size == "XL" {
				t.Errorf("XL app %s is on by default", a.ID)
			}
		}
		if a.Size == "XL" {
			xl++
			if d.DocCount("main", "XL", 1) < 500000 {
				t.Error("XL main collection below 500,000")
			}
		}
		if a.Index == "indexed" {
			indexed++
		}
	}
	if on != 100 || xl != 10 || indexed != 312 {
		t.Fatalf("on=%d xl=%d indexed=%d, want 100 10 312", on, xl, indexed)
	}
	// Batch 1: 34% of the apps indexed (102), 100 on by default, 5 XL. Batch 2: 70% indexed, none on by default, 5 XL.
	if b := batch[1]; b.apps != 300 || b.indexed != 102 || b.on != 100 || b.xl != 5 {
		t.Errorf("batch 1: %+v", b)
	}
	if b := batch[2]; b.apps != 300 || b.indexed != 210 || b.on != 0 || b.xl != 5 {
		t.Errorf("batch 2: %+v", b)
	}
}

// The Go document counts must equal the counts the Python build computed.
func TestDocCountMatchesBuild(t *testing.T) {
	d, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range d.Apps {
		for _, c := range d.AppColls(&a) {
			if got, want := d.DocCount(c.Size, a.Size, 1), a.Docs[c.Name]; got != want {
				t.Fatalf("%s.%s: Go %d, build %d", a.ID, c.Name, got, want)
			}
		}
	}
}

func TestDataScale(t *testing.T) {
	d, _ := Load(path)
	if d.DocCount("main", "S", 2) != 2*d.DocCount("main", "S", 1) {
		t.Fatal("scale 2 should double a main collection")
	}
	if d.DocCount("main", "XL", 1) != 500000 || d.DocCount("x4", "XL", 1) != 600000 {
		t.Fatal("XL main must be 500,000 and a x4 collection capped at 600,000")
	}
	if d.DocCount("x0.0001", "XS", 1) != 20 {
		t.Fatal("minimum is 20 documents")
	}
}
