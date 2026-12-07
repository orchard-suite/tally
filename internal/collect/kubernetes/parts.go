package kubernetes

import (
	"strings"
)

// A Part is a share of the pods (or jobs), picked by the last characters
// of their names. A window query a Prometheus refuses as too large is
// asked again in parts: each pod falls in exactly one part of a split, and
// its series stay whole in it, so each pod's use over the window is the
// same as in the whole, and the parts' answers merge by the same max and
// sum that fold a workload's pods.
//
// A part is an alternation of patterns. The whole has none and matches
// every name.
type Part struct {
	patterns []pattern
}

// pattern is a name that ends in the classes of tail, in order; exact
// says the name is no longer than tail.
type pattern struct {
	tail  []string
	exact bool
}

// Fanout is how many parts a refused part splits into, and MaxDepth how
// many characters from the end a split may look at: Fanout^MaxDepth parts
// at most.
const (
	Fanout   = 4
	MaxDepth = 5
)

// groups split the characters of a name into Fanout classes. Kubernetes
// generates a name's random suffix from consonants and the digits 2 and
// 4 to 9, so those are dealt round first to keep the parts even. The last
// class is every character the others leave out.
var groups = func() []string {
	order := "bcdfghjklmnpqrstvwxz2456789aeiouy013"
	sets := make([]string, Fanout)
	for i, r := range order {
		sets[i%Fanout] += string(r)
	}
	out := make([]string, Fanout)
	var rest string
	for i := 0; i < Fanout-1; i++ {
		out[i] = "[" + sets[i] + "]"
		rest += sets[i]
	}
	out[Fanout-1] = "[^" + rest + "]"
	return out
}()

// Whole is every name.
var Whole = Part{}

// Depth is how many characters from the end the part looks at.
func (p Part) Depth() int {
	d := 0
	for _, q := range p.patterns {
		d = max(d, len(q.tail))
	}
	return d
}

// Split cuts the part into Fanout parts by one more character from the
// end. A name no longer than what the part already looks at goes to the
// first.
func (p Part) Split() []Part {
	pats := p.patterns
	if len(pats) == 0 {
		pats = []pattern{{}}
	}
	out := make([]Part, Fanout)
	for i, g := range groups {
		for _, q := range pats {
			if q.exact {
				continue
			}
			tail := append([]string{g}, q.tail...)
			out[i].patterns = append(out[i].patterns, pattern{tail: tail})
		}
	}
	for _, q := range pats {
		if q.exact || len(q.tail) > 0 {
			out[0].patterns = append(out[0].patterns, pattern{tail: q.tail, exact: true})
		}
	}
	return out
}

// Regexp is the part's pattern for a name, anchored as Prometheus anchors
// it; empty for the whole.
func (p Part) Regexp() string {
	alts := make([]string, len(p.patterns))
	for i, q := range p.patterns {
		prefix := ".*"
		if q.exact {
			prefix = ""
		}
		alts[i] = prefix + strings.Join(q.tail, "")
	}
	return strings.Join(alts, "|")
}

// On is the label matcher that picks the part by label, or empty for the
// whole.
func (p Part) On(label string) string {
	if len(p.patterns) == 0 {
		return ""
	}
	return label + `=~"` + p.Regexp() + `"`
}

// String names the part in a log line.
func (p Part) String() string {
	if len(p.patterns) == 0 {
		return "whole"
	}
	return p.Regexp()
}
