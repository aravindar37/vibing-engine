package gen

import (
	"reflect"
	"testing"
	"time"
)

func TestSplitMixKnownVector(t *testing.T) {
	r := NewSplitMix64(0)
	want := []uint64{0xE220A8397B1DCDAF, 0x6E789E6AA1B965F4, 0x06C45D188009454F}
	for i, w := range want {
		if got := r.Next(); got != w {
			t.Fatalf("output %d: got %#x want %#x", i, got, w)
		}
	}
}

func TestPoolsHaveExpectedSizes(t *testing.T) {
	for name, tc := range map[string]struct {
		pool []string
		n    int
	}{"words": {Words, 500}, "first": {First, 200}, "last": {Last, 200}, "cities": {Cities, 100}, "countries": {Countries, 60}, "coA": {CoA, 100}, "coB": {CoB, 60}} {
		if len(tc.pool) != tc.n {
			t.Errorf("%s: %d values, want %d", name, len(tc.pool), tc.n)
		}
		seen := map[string]bool{}
		for _, w := range tc.pool {
			if name != "coB" && seen[w] {
				t.Errorf("%s: duplicate %q", name, w)
			}
			seen[w] = true
		}
	}
}

func TestDocsAreDeterministicAndRowSpecific(t *testing.T) {
	anchor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ctx := NewCtx("app-x", map[string]int{"users": 50, "tasks": 200}, anchor)
	fields, err := Compile(
		[]string{"user_id", "title", "status", "due", "n", "tags", "email"},
		[]string{"ref(users)", "title", "enum(todo:50,doing:30,done:20)", "around(45)", "grp(25)", "arr(word,0,3)", "email"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := MakeDoc(ctx, "tasks", fields, 7), MakeDoc(NewCtx("app-x", map[string]int{"users": 50, "tasks": 200}, anchor), "tasks", fields, 7)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("same row generated twice differs")
	}
	if reflect.DeepEqual(a, MakeDoc(ctx, "tasks", fields, 8)) {
		t.Fatal("different rows are identical")
	}
	if a[0].Value != ObjectIDFor("app-x", "tasks", 7) {
		t.Fatal("_id is not ObjectIDFor(app, coll, row)")
	}
}

func TestEnumVocabOverride(t *testing.T) {
	anchor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ctx := NewCtx("app-x", map[string]int{"c": 10}, anchor)
	ctx.SetVocab("c", "kind", []string{"a", "b", "c"})
	g, _ := Parse("enum(x:50,y:30,z:20)")
	seen := map[string]bool{}
	for row := 0; row < 300; row++ {
		v := g.Value(NewSplitMix64(Seed("app-x", "c", "kind", string(rune('0'+row%10)), string(rune(row)))), ctx, "c", "kind", row).(string)
		seen[v] = true
	}
	for k := range seen {
		if k != "a" && k != "b" && k != "c" {
			t.Fatalf("value %q is not from the vocabulary", k)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("expected all three vocabulary values, saw %v", seen)
	}
}

func TestZipfIsSkewed(t *testing.T) {
	ctx := NewCtx("a", map[string]int{}, time.Now())
	r := NewSplitMix64(1)
	hot := 0
	for i := 0; i < 10000; i++ {
		if ctx.zipf(r, 1000) < 10 {
			hot++
		}
	}
	// the first 10 of 1000 rows carry about H(10)/H(1000) = 39% of the weight
	if hot < 3200 || hot > 4600 {
		t.Fatalf("top-10 share %d of 10000, expected about 3900", hot)
	}
}

func TestParseRejectsUnknown(t *testing.T) {
	if _, err := Parse("nonsense(1)"); err == nil {
		t.Fatal("expected an error")
	}
}
