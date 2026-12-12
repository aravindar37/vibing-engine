package gen

import (
	"sort"
	"strings"
)

const (
	consonants = "bcdfghjklmnprstvwz"
	vowels     = "aeiou"
)

// makeWords builds n distinct pronounceable words: syllable count 2 + Intn(2), each syllable
// consonants[Intn(18)] + vowels[Intn(5)]. Sorted, so the pool does not depend on insertion order.
func makeWords(n int, seed uint64) []string {
	r := NewSplitMix64(seed)
	set := map[string]bool{}
	for len(set) < n {
		syl := 2 + r.Intn(2)
		var sb strings.Builder
		for i := 0; i < syl; i++ {
			sb.WriteByte(consonants[r.Intn(len(consonants))])
			sb.WriteByte(vowels[r.Intn(len(vowels))])
		}
		set[sb.String()] = true
	}
	out := make([]string, 0, n)
	for w := range set {
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

func capitalise(ws []string, suffix string) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = strings.ToUpper(w[:1]) + w[1:] + suffix
	}
	return out
}

var (
	Words     = makeWords(500, 1)
	First     = capitalise(makeWords(200, 2), "")
	Last      = capitalise(makeWords(200, 3), "")
	Cities    = capitalise(makeWords(100, 4), "")
	Countries = capitalise(makeWords(60, 5), "land")
	CoA       = capitalise(makeWords(100, 6), "")
	CoB       = repeat([]string{"Labs", "Systems", "Group", "Works", "Partners", "Foods", "Media", "Logistics", "Health", "Studio"}, 6)
	Domains   = []string{"example.com", "mail.test", "corp.example", "demo.example", "school.example"}
)

func repeat(s []string, n int) []string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return out
}
