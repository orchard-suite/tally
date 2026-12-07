package kubernetes

import (
	"regexp"
	"strconv"
	"sync"
	"testing"
)

// compiled keeps each matcher's pattern, anchored as Prometheus anchors it.
var compiled sync.Map

// selector is one series selector of a query: its metric and its label
// matchers.
type selector struct {
	metric   string
	matchers []matcher
}

type matcher struct {
	label, op, value string
}

var (
	selectorRe = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\{((?:[^}"]|"(?:[^"\\]|\\.)*")*)\}`)
	matcherRe  = regexp.MustCompile(`([a-zA-Z_]+)\s*(=~|!~|!=|=)\s*("(?:[^"\\]|\\.)*")`)
)

// selectors reads every selector with matchers in a query.
func selectors(t *testing.T, expr string) []selector {
	t.Helper()
	var out []selector
	for _, m := range selectorRe.FindAllStringSubmatch(expr, -1) {
		s := selector{metric: m[1]}
		for _, x := range matcherRe.FindAllStringSubmatch(m[2], -1) {
			v, err := strconv.Unquote(x[3])
			if err != nil {
				t.Fatalf("matcher %s: %v", x[0], err)
			}
			s.matchers = append(s.matchers, matcher{x[1], x[2], v})
		}
		out = append(out, s)
	}
	return out
}

// picks says the selector's matchers on the given labels hold for a
// series; matchers on other labels are not judged.
func (s selector) picks(t *testing.T, labels map[string]string, judged ...string) bool {
	t.Helper()
	for _, m := range s.matchers {
		judge := false
		for _, l := range judged {
			judge = judge || l == m.label
		}
		if !judge {
			continue
		}
		v := labels[m.label]
		switch m.op {
		case "=":
			if v != m.value {
				return false
			}
		case "!=":
			if v == m.value {
				return false
			}
		case "=~", "!~":
			var re *regexp.Regexp
			if v, ok := compiled.Load(m.value); ok {
				re = v.(*regexp.Regexp)
			} else {
				var err error
				if re, err = regexp.Compile(`^(?:` + m.value + `)$`); err != nil {
					t.Fatalf("matcher %s: %v", m.value, err)
				}
				compiled.Store(m.value, re)
			}
			if re.MatchString(v) != (m.op == "=~") {
				return false
			}
		}
	}
	return true
}
