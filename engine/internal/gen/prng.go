// Package gen is the deterministic data generator shared by the seeder and (later) the load generator.
// The rules are normative in app-definitions.md section 1.4:
//
//	H(s)         = SHA-256 of the UTF-8 string s
//	_id          = ObjectID(H("app|coll|row")[:12])
//	field value  = generated with SplitMix64 seeded by uint64_be(H("app|coll|field|row")[:8])
package gen

import (
	"crypto/sha256"
	"encoding/binary"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// SplitMix64 is a tiny PRNG with a fixed, documented algorithm (so other languages can reproduce it).
type SplitMix64 struct{ s uint64 }

func NewSplitMix64(seed uint64) *SplitMix64 { return &SplitMix64{s: seed} }

func (r *SplitMix64) Next() uint64 {
	r.s += 0x9E3779B97F4A7C15
	z := r.s
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// Intn returns a value in [0, n) as Next() % n.
func (r *SplitMix64) Intn(n int) int { return int(r.Next() % uint64(n)) }

// Float returns a value in [0, 1) with 53 random bits.
func (r *SplitMix64) Float() float64 { return float64(r.Next()>>11) * (1.0 / 9007199254740992.0) }

// Range returns an integer in [a, b] inclusive: a + Intn(b-a+1).
func (r *SplitMix64) Range(a, b int) int { return a + r.Intn(b-a+1) }

func hash(parts ...string) [32]byte { return sha256.Sum256([]byte(strings.Join(parts, "|"))) }

// Seed returns uint64_be(H(parts joined by '|')[:8]).
func Seed(parts ...string) uint64 {
	h := hash(parts...)
	return binary.BigEndian.Uint64(h[:8])
}

// ObjectIDFor returns the _id of row `row` of collection coll in app.
func ObjectIDFor(app, coll string, row int) primitive.ObjectID {
	h := hash(app, coll, strconv.Itoa(row))
	var id primitive.ObjectID
	copy(id[:], h[:12])
	return id
}
