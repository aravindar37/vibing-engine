package model

import (
	"encoding/json"
	"net/url"
	"strings"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// pathVal extracts a {name} value from a concrete path by matching it against the API's template.
func pathVal(api *API, path, app, name string) string {
	tpl := strings.Split("/apps/"+app+api.Path, "/")
	got := strings.Split(path, "/")
	for i := range tpl {
		if tpl[i] == "{"+name+"}" && i < len(got) {
			s, _ := url.PathUnescape(got[i])
			return s
		}
	}
	return ""
}
