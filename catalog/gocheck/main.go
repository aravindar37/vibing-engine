// gocheck proves that app-definitions.md can be loaded by Go code as the simulation engine would:
// it parses the roster and the 120 blueprints, expands all 600 apps, checks every field/parameter token
// against the grammar, checks placeholders against params, and registers every route of every app on a
// Go 1.22 http.ServeMux (which panics on conflicting patterns).
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type Field struct{ Name, Gen string }
type Coll struct {
	Name    string
	Lvl     int
	Size    string
	Fields  []Field
	Indexes []string
}
type API map[string]any
type BP struct {
	ID    string
	Colls []Coll
	APIs  []API
}
type App struct {
	ID, Name, BP      string
	Variant           int
	Cx, Size, Idx     string
	NColl, NAPI, Docs int
	Vocab             []string
	On                bool
}

var (
	reBP     = regexp.MustCompile("^#### .* \\(`([a-z0-9-]+)`\\)$")
	reColl   = regexp.MustCompile("^- `(\\w+)` lvl (\\d), size `(\\S+)`$")
	reField  = regexp.MustCompile("`([^`:]+): ([^`]+)`")
	reIdx    = regexp.MustCompile("`\\{([^`]*)\\}`")
	rePH     = regexp.MustCompile(`@(\w+)(\??)`)
	reParam  = regexp.MustCompile(`^(pick\(\w+\)|field\(\w+\.\w+\)|existing\(\w+\.\w+\)|elem\(\w+\.\w+\)|daysago\([\d.]+\)|future\([\d.]+\)|int\(-?[\d.]+,-?[\d.]+\)|dec\(-?[\d.]+,-?[\d.]+\)|money\(-?[\d.]+,-?[\d.]+\)|prefix\(\w+\.\w+\)|substr\(\w+\.\w+\))\?? @(path|query|body)$`)
	reSimple = regexp.MustCompile(`^(name|email|phone|city|place|country|company|url|slug|uuid|ip|word|title|text|para|color)$`)
	reFn     = regexp.MustCompile(`^(int|dec|money|bool|date|future|around|grp|enum|ref|arr)\(.*\)$`)
	rePlan   = regexp.MustCompile(`^(id|substr|scan|none|w|ix:[\w,-]+)$`)
)

var ops = map[string]bool{"find": true, "findOne": true, "countDocuments": true, "distinct": true, "insertOne": true, "insertMany": true, "updateOne": true,
	"findOneAndUpdate": true, "deleteOne": true, "deleteMany": true, "aggregate": true, "bulkWrite": true, "transaction": true}
var stages = map[string]bool{"$match": true, "$group": true, "$sort": true, "$limit": true, "$skip": true, "$project": true, "$addFields": true,
	"$unwind": true, "$lookup": true, "$facet": true, "$bucket": true, "$count": true, "$sample": true, "$set": true}
var sizeDocs = map[string]int{"XS": 1000, "S": 10000, "M": 50000, "L": 100000, "XL": 500000}

var problems []string

func bad(f string, a ...any) { problems = append(problems, fmt.Sprintf(f, a...)) }

func levels(v int) map[int]bool {
	switch v {
	case 1:
		return map[int]bool{1: true}
	case 2:
		return map[int]bool{1: true, 2: true}
	case 3:
		return map[int]bool{1: true, 3: true}
	}
	return map[int]bool{1: true, 2: true, 3: true, 4: true}
}

func docs(size, tier string) int {
	m := 1.0
	if size != "main" {
		m, _ = strconv.ParseFloat(size[1:], 64)
	}
	cap := 200000.0
	if tier == "XL" {
		cap = 600000
	}
	return int(math.Min(cap, math.Max(20, math.Round(float64(sizeDocs[tier])*m))))
}

func walk(v any, f func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for _, y := range x {
			walk(y, f)
		}
	case []any:
		for _, y := range x {
			walk(y, f)
		}
	case string:
		f(x)
	}
}

func main() {
	path := "../../app-definitions.md"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	fh, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	bps := map[string]*BP{}
	var order []string
	var apps []App
	var cur *BP
	inJSON := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "| app-") {
			c := strings.Split(strings.Trim(line, "| "), " | ")
			v, _ := strconv.Atoi(c[3])
			ca := strings.Split(c[8], "/")
			nc, _ := strconv.Atoi(ca[0])
			na, _ := strconv.Atoi(ca[1])
			dc, _ := strconv.Atoi(c[9])
			apps = append(apps, App{ID: c[0], Name: c[1], BP: c[2], Variant: v, Cx: c[4], Size: c[5], Idx: c[6], NColl: nc, NAPI: na, Docs: dc, Vocab: strings.Split(strings.Trim(c[10], "`"), ","), On: c[7] == "Y"})
			continue
		}
		if m := reBP.FindStringSubmatch(line); m != nil {
			cur = &BP{ID: m[1]}
			bps[m[1]] = cur
			order = append(order, m[1])
			continue
		}
		if cur == nil {
			continue
		}
		if line == "```json" {
			inJSON = true
			continue
		}
		if line == "```" {
			inJSON = false
			continue
		}
		if inJSON {
			var a API
			if err := json.Unmarshal([]byte(line), &a); err != nil {
				bad("%s: bad API JSON: %v", cur.ID, err)
				continue
			}
			cur.APIs = append(cur.APIs, a)
			continue
		}
		if m := reColl.FindStringSubmatch(line); m != nil {
			l, _ := strconv.Atoi(m[2])
			cur.Colls = append(cur.Colls, Coll{Name: m[1], Lvl: l, Size: m[3]})
			continue
		}
		if strings.HasPrefix(line, "  - fields: ") {
			c := &cur.Colls[len(cur.Colls)-1]
			for _, m := range reField.FindAllStringSubmatch(line, -1) {
				c.Fields = append(c.Fields, Field{m[1], m[2]})
			}
			continue
		}
		if strings.HasPrefix(line, "  - indexes") {
			c := &cur.Colls[len(cur.Colls)-1]
			for _, m := range reIdx.FindAllStringSubmatch(line, -1) {
				c.Indexes = append(c.Indexes, m[1])
			}
		}
	}
	fmt.Printf("parsed: %d blueprints, %d roster rows\n", len(bps), len(apps))

	// blueprint-level checks
	nAPI, nParam, nField := 0, 0, 0
	for _, id := range order {
		b := bps[id]
		cn := map[string]*Coll{}
		for i := range b.Colls {
			cn[b.Colls[i].Name] = &b.Colls[i]
			for _, f := range b.Colls[i].Fields {
				nField++
				if !reSimple.MatchString(f.Gen) && !reFn.MatchString(f.Gen) {
					bad("%s.%s.%s: unknown field generator %q", id, b.Colls[i].Name, f.Name, f.Gen)
				}
			}
		}
		for _, a := range b.APIs {
			nAPI++
			aid := fmt.Sprint(a["id"])
			op := fmt.Sprint(a["op"])
			if !ops[op] {
				bad("%s.%s: unsupported op %s", id, aid, op)
			}
			if _, ok := cn[fmt.Sprint(a["coll"])]; !ok {
				bad("%s.%s: unknown collection", id, aid)
			}
			if !rePlan.MatchString(fmt.Sprint(a["plan"])) {
				bad("%s.%s: bad plan code %v", id, aid, a["plan"])
			}
			if op == "find" {
				if _, ok := a["l"]; !ok {
					bad("%s.%s: find without limit", id, aid)
				}
			}
			if op == "aggregate" {
				for _, st := range a["pipe"].([]any) {
					for k := range st.(map[string]any) {
						if !stages[k] {
							bad("%s.%s: stage %s", id, aid, k)
						}
					}
				}
			}
			params, _ := a["params"].(map[string]any)
			names := map[string]bool{}
			for k, v := range params {
				nParam++
				names[k] = true
				if !reParam.MatchString(fmt.Sprint(v)) {
					bad("%s.%s: param %s has bad token %v", id, aid, k, v)
				}
			}
			// placeholders in the spec must all have params, and every non-path param must be used
			used := map[string]bool{}
			for _, key := range []string{"f", "u", "s", "pipe", "ops", "steps", "d"} {
				if a[key] != nil {
					walk(a[key], func(s string) {
						for _, m := range rePH.FindAllStringSubmatch(s, -1) {
							used[m[1]] = true
							if !names[m[1]] {
								bad("%s.%s: placeholder @%s has no param", id, aid, m[1])
							}
						}
					})
				}
			}
			for _, m := range regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(fmt.Sprint(a["path"]), -1) {
				if !names[m[1]] || !strings.HasSuffix(fmt.Sprint(params[m[1]]), "@path") {
					bad("%s.%s: path wildcard {%s} lacks a @path param", id, aid, m[1])
				}
				used[m[1]] = true
			}
			for k := range names {
				if !used[k] {
					bad("%s.%s: param %s is never used", id, aid, k)
				}
			}
		}
	}

	// expand apps, compare with roster, register routes
	routes, nColl, nEndp := 0, 0, 0
	for _, a := range apps {
		b := bps[a.BP]
		if b == nil {
			bad("%s: unknown blueprint %s", a.ID, a.BP)
			continue
		}
		lv := levels(a.Variant)
		nc, docsSum := 0, 0
		colls := map[string]bool{}
		for _, c := range b.Colls {
			if lv[c.Lvl] {
				nc++
				colls[c.Name] = true
				docsSum += docs(c.Size, a.Size)
			}
		}
		mux := http.NewServeMux()
		na := 0
		for _, ap := range b.APIs {
			l := int(ap["lvl"].(float64))
			if !lv[l] {
				continue
			}
			na++
			if !colls[fmt.Sprint(ap["coll"])] {
				bad("%s: api %v uses an excluded collection", a.ID, ap["id"])
			}
			pat := fmt.Sprintf("%v /apps/%s%v", ap["method"], a.ID, ap["path"])
			func() {
				defer func() {
					if r := recover(); r != nil {
						bad("%s: route %q: %v", a.ID, pat, r)
					}
				}()
				mux.HandleFunc(pat, func(http.ResponseWriter, *http.Request) {})
				routes++
			}()
		}
		nColl += nc
		nEndp += na
		if nc != a.NColl || na != a.NAPI {
			bad("%s: expanded %d collections / %d APIs but roster says %d / %d", a.ID, nc, na, a.NColl, a.NAPI)
		}
		if docsSum != a.Docs {
			bad("%s: expanded %d documents but roster says %d", a.ID, docsSum, a.Docs)
		}
	}
	on, xl := 0, 0
	for _, a := range apps {
		if a.On {
			on++
		}
		if a.Size == "XL" {
			xl++
			if a.On {
				bad("%s: XL app enabled by default", a.ID)
			}
		}
	}
	if on != 100 || xl != 10 {
		bad("default-on apps %d (want 100), XL apps %d (want 10)", on, xl)
	}
	fmt.Printf("default enabled: %d apps, XL apps: %d\n", on, xl)
	fmt.Printf("expanded: %d apps, %d collections, %d endpoints; %d routes registered on net/http ServeMux without panic\n", len(apps), nColl, nEndp, routes)
	fmt.Printf("checked: %d fields, %d blueprint APIs, %d parameters\n", nField, nAPI, nParam)
	sort.Strings(problems)
	fmt.Printf("problems: %d\n", len(problems))
	for i, p := range problems {
		if i < 40 {
			fmt.Println("  -", p)
		}
	}
	if len(problems) > 0 {
		os.Exit(1)
	}
}
