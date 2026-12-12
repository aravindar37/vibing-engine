package metrics

import (
	"math"
	"testing"
)

func TestQuantiles(t *testing.T) {
	var h Hist
	for i := 1; i <= 10000; i++ {
		h.Record(float64(i) * 100) // 0.1 ms .. 1000 ms
	}
	q := h.Quantiles(0.5, 0.99)
	if math.Abs(q[0]-500000)/500000 > 0.05 || math.Abs(q[1]-990000)/990000 > 0.05 {
		t.Fatalf("p50 %v p99 %v", q[0], q[1])
	}
	if h.Count() != 10000 {
		t.Fatal(h.Count())
	}
}

func TestStats(t *testing.T) {
	s := NewStats()
	s.Record(&Event{Status: 200, ClientUS: 2000, DBUS: 1000, Docs: 3, Bytes: 100})
	s.Record(&Event{Status: 500, Class: "db", ClientUS: 9000, DBUS: -1})
	s.Record(&Event{Status: 404, Skipped: true})
	s.Record(&Event{Dropped: true})
	sm := s.Cum().Summary()
	if sm.Req != 3 || sm.Err != 1 || sm.Skipped != 1 || sm.Dropped != 1 || sm.Docs != 3 {
		t.Fatalf("%+v", sm)
	}
	w := s.Rotate()
	if w.Req.Load() != 3 || s.Window().Req.Load() != 0 {
		t.Fatal("rotate")
	}
	if s.Classes()["db"] != 1 {
		t.Fatal("classes")
	}
}
