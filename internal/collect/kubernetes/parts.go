package kubernetes

import (
	"fmt"
	"strings"
)

// A Part is a share of the pods (or jobs) a window question reads. A
// window query a Prometheus refuses as too large, or cannot answer in
// time, is asked again in parts: each pod falls in exactly one part of a
// split, and its series stay whole in it, so each pod's use over the
// window is the same as in the whole, and the parts' answers merge by the
// same max and sum that fold a workload's pods.
//
// A part first splits a Scope by its workloads: Level and Index pick the
// starts of names whose hash is Index modulo Fanout^Level, so a workload
// stays in its part from round to round. A part with one workload left
// splits by the last characters of its pods' names, an alternation of
// patterns. The whole has neither.
type Part struct {
	Level, Index int
	patterns     []pattern
}

// pattern is a name that ends in the classes of tail, in order; exact
// says the name is no longer than tail.
type pattern struct {
	tail  []string
	exact bool
}

// Fanout is how many parts a refused part splits into, MaxLevel how many
// times a scope's workloads may split, and MaxDepth how many characters
// from the end a split of one workload's pods may look at.
const (
	Fanout   = 4
	MaxLevel = 8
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

// Whole is every name of the scope.
var Whole = Part{}

// Depth is how many times the part was split.
func (p Part) Depth() int { return p.Level + p.tailDepth() }

// tailDepth is how many characters from the end the part looks at.
func (p Part) tailDepth() int {
	d := 0
	for _, q := range p.patterns {
		d = max(d, len(q.tail))
	}
	return d
}

// Split cuts the part into Fanout parts: by the scope's workloads while
// its share holds more than one, else by one more character from the end
// of a name. It returns nil when the part cannot split further.
func (p Part) Split(s *Scope) []Part {
	if s != nil && len(p.patterns) == 0 && p.Level < MaxLevel && len(s.share(p)) > 1 {
		n := 1
		for i := 0; i < p.Level; i++ {
			n *= Fanout
		}
		out := make([]Part, Fanout)
		for i := range out {
			out[i] = Part{Level: p.Level + 1, Index: p.Index + i*n}
		}
		return out
	}
	if p.tailDepth() >= MaxDepth {
		return nil
	}
	return p.splitTail()
}

// splitTail cuts the part by one more character from the end. A name no
// longer than what the part already looks at goes to the first.
func (p Part) splitTail() []Part {
	pats := p.patterns
	if len(pats) == 0 {
		pats = []pattern{{}}
	}
	out := make([]Part, Fanout)
	for i := range out {
		out[i].Level, out[i].Index = p.Level, p.Index
	}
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

// On is the label matchers that pick the part of the scope's pods (or
// Jobs) by label; a nil scope is every pod. None for the whole of every
// pod.
func (p Part) On(s *Scope, label string) []string {
	var ms []string
	if s != nil {
		ms = s.matchers(p, label)
	}
	if len(p.patterns) > 0 {
		ms = append(ms, label+`=~"`+p.Regexp()+`"`)
	}
	return ms
}

// Owners are the selectors of the pod-to-owner map for the part, each a
// list of label matchers: one per kind of owner the scope's share holds,
// each picking its pods by name and by owner, so a pod joins only to its
// own workload. A nil scope is every pod's owner.
func (p Part) Owners(s *Scope) [][]string {
	var tail []string
	if len(p.patterns) > 0 {
		tail = []string{`pod=~"` + p.Regexp() + `"`}
	}
	if s == nil {
		return [][]string{tail}
	}
	sels := s.owners(p)
	if len(sels) == 0 {
		return [][]string{{`pod=""`}}
	}
	for i := range sels {
		sels[i] = append(sels[i], tail...)
	}
	return sels
}

// Empty says the part holds none of the scope's workloads, so it has
// nothing to ask.
func (p Part) Empty(s *Scope) bool { return s != nil && len(s.share(p)) == 0 }

// String names the part in a log line.
func (p Part) String() string {
	var b strings.Builder
	if p.Level > 0 {
		fmt.Fprintf(&b, "workloads %d of %d", p.Index+1, pow(Fanout, p.Level))
	}
	if len(p.patterns) > 0 {
		if b.Len() > 0 {
			b.WriteString(", ")
		}
		b.WriteString("pods " + p.Regexp())
	}
	if b.Len() == 0 {
		return "whole"
	}
	return b.String()
}

func pow(a, b int) int {
	n := 1
	for ; b > 0; b-- {
		n *= a
	}
	return n
}
