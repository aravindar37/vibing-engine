package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"

	"go.mongodb.org/mongo-driver/bson"
)

// ParseOrdered parses JSON into bson.D / bson.A / scalars, keeping object key order (sort keys and
// pipeline stages depend on it). Integral numbers become int32 (or int64), others float64.
func ParseOrdered(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data in spec")
	}
	return v, nil
}

func parseValue(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch x := t.(type) {
	case json.Delim:
		switch x {
		case '{':
			d := bson.D{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				d = append(d, bson.E{Key: kt.(string), Value: v})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return d, nil
		case '[':
			a := bson.A{}
			for dec.More() {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return a, nil
		}
	case json.Number:
		s := x.String()
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			if i >= math.MinInt32 && i <= math.MaxInt32 {
				return int32(i), nil
			}
			return i, nil
		}
		f, err := x.Float64()
		return f, err
	case string, bool, nil:
		return x, nil
	}
	return nil, fmt.Errorf("unexpected JSON token %v", t)
}

var rePH = regexp.MustCompile(`@(\w+)`)
var reWhole = regexp.MustCompile(`^@(\w+)(\??)$`)

// Subst copies a spec tree replacing "@name" placeholders by typed values. An entry whose whole value is
// "@name?" is dropped when the optional parameter is absent. A placeholder inside a longer string is
// replaced by the value's text (used for regular expressions such as "^@q").
func Subst(v any, vals map[string]any) any {
	switch x := v.(type) {
	case bson.D:
		out := make(bson.D, 0, len(x))
		for _, e := range x {
			if s, ok := e.Value.(string); ok {
				if m := reWhole.FindStringSubmatch(s); m != nil && m[2] == "?" {
					if _, have := vals[m[1]]; !have {
						continue
					}
				}
			}
			out = append(out, bson.E{Key: e.Key, Value: Subst(e.Value, vals)})
		}
		return out
	case bson.A:
		out := make(bson.A, len(x))
		for i, y := range x {
			out[i] = Subst(y, vals)
		}
		return out
	case string:
		if m := reWhole.FindStringSubmatch(x); m != nil {
			if val, ok := vals[m[1]]; ok {
				return val
			}
			return nil
		}
		if len(x) > 1 && containsAt(x) {
			return rePH.ReplaceAllStringFunc(x, func(s string) string {
				if val, ok := vals[s[1:]]; ok {
					return fmt.Sprint(val)
				}
				return s
			})
		}
	}
	return v
}

func containsAt(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '@' {
			return true
		}
	}
	return false
}

// Get returns the value of a key of a bson.D, or nil.
func Get(d bson.D, key string) any {
	for _, e := range d {
		if e.Key == key {
			return e.Value
		}
	}
	return nil
}

func asInt(v any) int {
	switch x := v.(type) {
	case int32:
		return int(x)
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return 0
}
