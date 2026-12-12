package gen

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Ctx carries what a generator needs to know about one app.
type Ctx struct {
	App    string
	Counts map[string]int // seeded documents per collection
	Anchor time.Time      // all dates are relative to this instant

	vocabColl, vocabField string
	vocab                 []string

	mu   sync.Mutex
	cdfs map[int][]float64
}

func NewCtx(app string, counts map[string]int, anchor time.Time) *Ctx {
	return &Ctx{App: app, Counts: counts, Anchor: anchor.UTC(), cdfs: map[int][]float64{}}
}

// SetVocab replaces the values of an enum field (app-specific vocabulary).
func (c *Ctx) SetVocab(coll, field string, values []string) {
	c.vocabColl, c.vocabField, c.vocab = coll, field, values
}

func (c *Ctx) anchorMs() int64 { return c.Anchor.UnixMilli() }

// Zipf returns a row index in [0, n) with weight 1/(i+1) (exported for the load generator).
func (c *Ctx) Zipf(r *SplitMix64, n int) int { return c.zipf(r, n) }

// zipf returns a row index in [0, n) with weight 1/(i+1).
func (c *Ctx) zipf(r *SplitMix64, n int) int {
	if n <= 1 {
		return 0
	}
	c.mu.Lock()
	cdf, ok := c.cdfs[n]
	if !ok {
		total := 0.0
		for i := 0; i < n; i++ {
			total += 1.0 / float64(i+1)
		}
		cdf = make([]float64, n)
		acc := 0.0
		for i := 0; i < n; i++ {
			acc += (1.0 / float64(i+1)) / total
			cdf[i] = acc
		}
		c.cdfs[n] = cdf
	}
	c.mu.Unlock()
	u := r.Float()
	i := sort.Search(n, func(i int) bool { return cdf[i] >= u })
	if i >= n {
		i = n - 1
	}
	return i
}

// Gen is a compiled field generator.
type Gen struct {
	Kind   string
	A, B   float64
	IA, IB int
	Names  []string  // enum values
	W      []float64 // enum weights (nil = uniform)
	TotalW float64
	Ref    string
	Inner  *Gen
	K      int
}

func splitTop(s string) []string {
	var out []string
	depth := 0
	var cur strings.Builder
	for _, ch := range s {
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
		}
		if ch == ',' && depth == 0 {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		} else {
			cur.WriteRune(ch)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

// Parse compiles a generator token such as "enum(todo:50,doing:30,done:20)".
func Parse(tok string) (*Gen, error) {
	tok = strings.TrimSpace(tok)
	fn, args := tok, []string(nil)
	if i := strings.IndexByte(tok, '('); i >= 0 && strings.HasSuffix(tok, ")") {
		fn, args = tok[:i], splitTop(tok[i+1:len(tok)-1])
	}
	g := &Gen{Kind: fn}
	num := func(i int) float64 { f, _ := strconv.ParseFloat(args[i], 64); return f }
	switch fn {
	case "word", "name", "city", "place", "country", "company", "email", "phone", "url", "slug", "uuid", "ip", "title", "text", "para", "color":
	case "int":
		g.IA, g.IB = int(num(0)), int(num(1))
	case "dec", "money":
		g.A, g.B = num(0), num(1)
	case "bool":
		g.A = 0.5
		if len(args) > 0 {
			g.A = num(0)
		}
	case "date", "future", "around":
		g.A = num(0)
	case "grp":
		g.K = int(num(0))
	case "ref":
		g.Ref = args[0]
	case "enum":
		weighted := true
		for _, a := range args {
			p := strings.SplitN(a, ":", 2)
			g.Names = append(g.Names, p[0])
			if len(p) == 2 {
				w, _ := strconv.ParseFloat(p[1], 64)
				g.W = append(g.W, w)
				g.TotalW += w
			} else {
				weighted = false
			}
		}
		if !weighted {
			g.W = nil
		}
	case "arr":
		in, err := Parse(args[0])
		if err != nil {
			return nil, err
		}
		g.Inner, g.IA, g.IB = in, int(num(1)), int(num(2))
	default:
		return nil, fmt.Errorf("unknown generator %q", tok)
	}
	return g, nil
}

func round2(x float64) float64 { return math.Floor(x*100+0.5) / 100 }

// Value generates the value for (coll, field, row). r is the field's own random source.
func (g *Gen) Value(r *SplitMix64, c *Ctx, coll, field string, row int) any {
	switch g.Kind {
	case "word":
		return Words[r.Intn(len(Words))]
	case "name":
		a := First[r.Intn(len(First))]
		return a + " " + Last[r.Intn(len(Last))]
	case "city":
		return Cities[r.Intn(len(Cities))]
	case "place":
		return Cities[r.Intn(15)]
	case "country":
		return Countries[r.Intn(len(Countries))]
	case "company":
		a := CoA[r.Intn(len(CoA))]
		return a + " " + CoB[r.Intn(len(CoB))]
	case "email":
		f := First[r.Intn(len(First))]
		l := Last[r.Intn(len(Last))]
		d := Domains[r.Intn(len(Domains))]
		return strings.ToLower(f) + "." + strings.ToLower(l) + strconv.Itoa(row) + "@" + d
	case "phone":
		return fmt.Sprintf("+1%010d", r.Next()%10000000000)
	case "url":
		a := Words[r.Intn(len(Words))]
		b := Words[r.Intn(len(Words))]
		return "https://" + a + ".example/" + b + "/" + strconv.Itoa(row)
	case "slug":
		a := Words[r.Intn(len(Words))]
		b := Words[r.Intn(len(Words))]
		return a + "-" + b + "-" + strconv.Itoa(row)
	case "uuid":
		a := r.Next()
		b := r.Next()
		return fmt.Sprintf("%016x%016x", a, b)
	case "ip":
		var p [4]int
		for i := range p {
			p[i] = 1 + r.Intn(254)
		}
		return fmt.Sprintf("%d.%d.%d.%d", p[0], p[1], p[2], p[3])
	case "title":
		return words(r, 3+r.Intn(6))
	case "text":
		return words(r, 10+r.Intn(21))
	case "para":
		return words(r, 40+r.Intn(61))
	case "color":
		return fmt.Sprintf("#%06x", r.Next()%(1<<24))
	case "int":
		return int32(r.Range(g.IA, g.IB))
	case "dec", "money":
		return round2(g.A + r.Float()*(g.B-g.A))
	case "bool":
		return r.Float() < g.A
	case "date":
		return primitive.DateTime(c.anchorMs() - int64(r.Float()*g.A*86400000))
	case "future":
		return primitive.DateTime(c.anchorMs() + int64(r.Float()*g.A*86400000))
	case "around":
		return primitive.DateTime(c.anchorMs() + int64((r.Float()*2-1)*g.A*86400000))
	case "grp":
		n := c.Counts[coll] / g.K
		if n < 1 {
			n = 1
		}
		return int32(1 + r.Intn(n))
	case "ref":
		return ObjectIDFor(c.App, g.Ref, c.zipf(r, c.Counts[g.Ref]))
	case "enum":
		names, w, total := g.Names, g.W, g.TotalW
		if c.vocab != nil && coll == c.vocabColl && field == c.vocabField {
			if len(c.vocab) == len(g.Names) && g.W != nil {
				names = c.vocab
			} else {
				names, w, total = c.vocab, nil, 0
			}
		}
		if w == nil {
			return names[r.Intn(len(names))]
		}
		u := r.Float() * total
		acc := 0.0
		for i, x := range w {
			acc += x
			if u < acc {
				return names[i]
			}
		}
		return names[len(names)-1]
	case "arr":
		k := r.Range(g.IA, g.IB)
		out := make(bson.A, 0, k)
		for i := 0; i < k; i++ {
			out = append(out, g.Inner.Value(r, c, coll, field, row))
		}
		return out
	}
	panic("gen: unhandled kind " + g.Kind)
}

func words(r *SplitMix64, n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(Words[r.Intn(len(Words))])
	}
	return sb.String()
}

// CompiledField is a field with its generator ready.
type CompiledField struct {
	Name string
	G    *Gen
}

func Compile(names, toks []string) ([]CompiledField, error) {
	out := make([]CompiledField, len(names))
	for i := range names {
		g, err := Parse(toks[i])
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", names[i], err)
		}
		out[i] = CompiledField{names[i], g}
	}
	return out, nil
}

// MakeDoc builds document number `row` of collection coll.
func MakeDoc(c *Ctx, coll string, fields []CompiledField, row int) bson.D {
	d := make(bson.D, 0, len(fields)+1)
	d = append(d, bson.E{Key: "_id", Value: ObjectIDFor(c.App, coll, row)})
	rs := strconv.Itoa(row)
	for _, f := range fields {
		r := NewSplitMix64(Seed(c.App, coll, f.Name, rs))
		d = append(d, bson.E{Key: f.Name, Value: f.G.Value(r, c, coll, f.Name, row)})
	}
	return d
}
