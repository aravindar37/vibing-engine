package model

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"simengine/internal/gen"
)

// Kind is the wire type of a parameter. The load generator produces typed values, sends them as text (path and
// query) or JSON (body), and the app runtime converts them back using the kind of the parameter's generator.
type Kind struct {
	T    byte // s string, o ObjectID, d date, i int32, f float64, b bool, a array
	Elem *Kind
}

func KindOfGen(g *gen.Gen) Kind {
	switch g.Kind {
	case "int", "grp":
		return Kind{T: 'i'}
	case "dec", "money":
		return Kind{T: 'f'}
	case "bool":
		return Kind{T: 'b'}
	case "date", "future", "around":
		return Kind{T: 'd'}
	case "ref":
		return Kind{T: 'o'}
	case "arr":
		k := KindOfGen(g.Inner)
		return Kind{T: 'a', Elem: &k}
	}
	return Kind{T: 's'}
}

const dateLayout = "2006-01-02T15:04:05.000Z"

// ToJSON converts a generated value into a JSON-encodable value.
func (k Kind) ToJSON(v any) any {
	switch k.T {
	case 'o':
		return v.(primitive.ObjectID).Hex()
	case 'd':
		return time.UnixMilli(int64(v.(primitive.DateTime))).UTC().Format(dateLayout)
	case 'i':
		return int64(v.(int32))
	case 'a':
		in := v.(bson.A)
		out := make([]any, len(in))
		for i, e := range in {
			out[i] = k.Elem.ToJSON(e)
		}
		return out
	}
	return v
}

// FromJSON is the inverse of ToJSON for a value decoded by encoding/json.
func (k Kind) FromJSON(x any) (any, error) {
	switch k.T {
	case 's':
		if s, ok := x.(string); ok {
			return s, nil
		}
	case 'o':
		if s, ok := x.(string); ok {
			return primitive.ObjectIDFromHex(s)
		}
	case 'd':
		if s, ok := x.(string); ok {
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, err
			}
			return primitive.NewDateTimeFromTime(t), nil
		}
	case 'i':
		if f, ok := x.(float64); ok {
			return int32(f), nil
		}
	case 'f':
		if f, ok := x.(float64); ok {
			return f, nil
		}
	case 'b':
		if b, ok := x.(bool); ok {
			return b, nil
		}
	case 'a':
		if in, ok := x.([]any); ok {
			out := make(bson.A, len(in))
			for i, e := range in {
				v, err := k.Elem.FromJSON(e)
				if err != nil {
					return nil, err
				}
				out[i] = v
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("cannot read %T as kind %c", x, k.T)
}

// ToText renders a value for a URL path or query string.
func (k Kind) ToText(v any) string {
	j := k.ToJSON(v)
	switch x := j.(type) {
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	b, _ := json.Marshal(j)
	return string(b)
}

// FromText is the inverse of ToText.
func (k Kind) FromText(s string) (any, error) {
	switch k.T {
	case 's':
		return s, nil
	case 'i':
		i, err := strconv.ParseInt(s, 10, 32)
		return int32(i), err
	case 'f':
		return strconv.ParseFloat(s, 64)
	case 'b':
		return strconv.ParseBool(s)
	case 'o', 'd':
		return k.FromJSON(s)
	}
	var x any
	if err := json.Unmarshal([]byte(s), &x); err != nil {
		return nil, err
	}
	return k.FromJSON(x)
}
