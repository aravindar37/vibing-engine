package seed

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"simengine/internal/defs"
)

// Select resolves an app selector into apps, in roster order.
//
// A selector is a comma-separated union of:
//
//	default            the 100 apps enabled by default (all from batch 1)
//	all                all 600 apps
//	off                the 500 apps that are off by default
//	batch:1, batch:2   the 300 apps of batch 1 (app-0001 to app-0300) or of batch 2 (app-0301 to app-0600)
//	xl | size:XL       apps of a size tier (XS S M L XL)
//	cat:<blueprint>    one category (for example cat:crm)
//	idx:indexed        index profile (indexed | unindexed)
//	app-0007           one app
//	app-0001..app-0050 a range, or 1..50
//
// Items prefixed with "-" are removed from the result, for example "default,-app-0007".
func Select(d *defs.Defs, sel string) ([]*defs.App, error) {
	in := map[string]bool{}
	for _, raw := range strings.Split(sel, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		neg := strings.HasPrefix(tok, "-")
		tok = strings.TrimPrefix(tok, "-")
		ids, err := match(d, tok)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if neg {
				delete(in, id)
			} else {
				in[id] = true
			}
		}
	}
	var out []*defs.App
	for i := range d.Apps {
		if in[d.Apps[i].ID] {
			out = append(out, &d.Apps[i])
		}
	}
	return out, nil
}

func appNum(s string) (int, bool) {
	s = strings.TrimPrefix(s, "app-")
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func match(d *defs.Defs, tok string) ([]string, error) {
	var ids []string
	add := func(f func(a *defs.App) bool) {
		for i := range d.Apps {
			if f(&d.Apps[i]) {
				ids = append(ids, d.Apps[i].ID)
			}
		}
	}
	lt := strings.ToLower(tok)
	switch {
	case lt == "default":
		add(func(a *defs.App) bool { return a.On })
	case lt == "all":
		add(func(a *defs.App) bool { return true })
	case lt == "off":
		add(func(a *defs.App) bool { return !a.On })
	case lt == "xl":
		add(func(a *defs.App) bool { return a.Size == "XL" })
	case strings.HasPrefix(lt, "batch:"):
		n, err := strconv.Atoi(lt[6:])
		if err != nil || n < 1 {
			return nil, fmt.Errorf("bad batch %q (use batch:1 or batch:2)", tok)
		}
		add(func(a *defs.App) bool { return a.Batch == n })
	case strings.HasPrefix(lt, "size:"):
		sz := strings.ToUpper(tok[5:])
		add(func(a *defs.App) bool { return a.Size == sz })
	case strings.HasPrefix(lt, "cat:"):
		c := tok[4:]
		add(func(a *defs.App) bool { return a.BP == c })
	case strings.HasPrefix(lt, "idx:"):
		v := lt[4:]
		add(func(a *defs.App) bool { return a.Index == v })
	case strings.Contains(tok, ".."):
		p := strings.SplitN(tok, "..", 2)
		lo, ok1 := appNum(p[0])
		hi, ok2 := appNum(p[1])
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("bad range %q", tok)
		}
		add(func(a *defs.App) bool { n, _ := appNum(a.ID); return n >= lo && n <= hi })
	default:
		if d.App(tok) == nil {
			if n, ok := appNum(tok); ok {
				tok = fmt.Sprintf("app-%04d", n)
			}
		}
		if d.App(tok) == nil {
			return nil, fmt.Errorf("unknown app or selector %q", tok)
		}
		ids = append(ids, tok)
	}
	sort.Strings(ids)
	return ids, nil
}
