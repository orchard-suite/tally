package kubernetes

import (
	"hash/fnv"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// A Scope is the pods the window questions read: those of the workloads
// that run now, picked by namespace and the start of their names. A pod's
// name starts with its owner's: a Deployment's, a DaemonSet's, a
// StatefulSet's, a Job's (and so its CronJob's), and a runner's, each cut
// to the length Kubernetes keeps of a generated name's base. A pod no
// workload that runs now owns, such as a CI job's own pod or a one-off
// Job's, is never read, however many a week starts.
//
// Every selector a store can use picks it: an equal namespace and a
// literal start of a name. So a store that prices a query by the series
// it reads, before it runs it, prices only these.
type Scope struct {
	entries []entry
}

// entry is one start of a name and the namespaces its workloads run in.
// No entry's prefix starts another's, so a pod's name has at most one.
type entry struct {
	prefix     string
	namespaces []string
	hash       uint32
}

// baseLimit is how much of a generated name's base Kubernetes keeps: 63
// characters less the 5 of its random suffix.
const baseLimit = 58

// ScopeOf reads the scope from the round's questions about now (pods,
// cronjobs) and the runner sets the window saw (runner_sets). A workload
// with nothing to size, a one-off Job or a pod no controller owns, adds
// nothing; a CronJob and a runner set count between runs.
func ScopeOf(answers map[string][]promapi.Sample) *Scope {
	byPrefix := map[string]map[string]bool{}
	add := func(namespace, name string) {
		if namespace == "" || name == "" {
			return
		}
		if len(name) > baseLimit {
			name = name[:baseLimit]
		}
		if byPrefix[name] == nil {
			byPrefix[name] = map[string]bool{}
		}
		byPrefix[name][namespace] = true
	}
	for _, name := range []string{"pods", "runner_sets"} {
		for _, s := range answers[name] {
			kind := strings.ToLower(s.Labels["workload_type"])
			if kind == "job" {
				continue
			}
			if _, wl, ok := owned(kind, s.Labels["workload"], nil, s.Labels["namespace"]); ok {
				add(s.Labels["namespace"], wl)
			}
		}
	}
	for _, s := range answers["cronjobs"] {
		add(s.Labels["namespace"], s.Labels["cronjob"])
	}
	prefixes := make([]string, 0, len(byPrefix))
	for p := range byPrefix {
		prefixes = append(prefixes, p)
	}
	// Sorted, a prefix comes before every name it starts, so one pass
	// folds each such name into it.
	sort.Strings(prefixes)
	sc := &Scope{}
	for _, p := range prefixes {
		if n := len(sc.entries); n > 0 && strings.HasPrefix(p, sc.entries[n-1].prefix) {
			for ns := range byPrefix[p] {
				byPrefix[sc.entries[n-1].prefix][ns] = true
			}
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(p))
		sc.entries = append(sc.entries, entry{prefix: p, hash: h.Sum32()})
	}
	for i := range sc.entries {
		for ns := range byPrefix[sc.entries[i].prefix] {
			sc.entries[i].namespaces = append(sc.entries[i].namespaces, ns)
		}
		sort.Strings(sc.entries[i].namespaces)
	}
	return sc
}

// Len is how many name starts the scope holds.
func (s *Scope) Len() int { return len(s.entries) }

// share is the scope's entries in a part's share.
func (s *Scope) share(p Part) []entry {
	if p.Level == 0 {
		return s.entries
	}
	n := uint32(1)
	for i := 0; i < p.Level; i++ {
		n *= Fanout
	}
	var out []entry
	for _, e := range s.entries {
		if e.hash%n == uint32(p.Index) {
			out = append(out, e)
		}
	}
	return out
}

// matchers are the label matchers that pick the share's pods (or Jobs,
// by label): their namespaces and the starts of their names.
func (s *Scope) matchers(p Part, label string) []string {
	share := s.share(p)
	if len(share) == 0 {
		return []string{label + `=""`}
	}
	seen := map[string]bool{}
	var nss, starts []string
	for _, e := range share {
		starts = append(starts, regexp.QuoteMeta(e.prefix)+".*")
		for _, ns := range e.namespaces {
			if !seen[ns] {
				seen[ns] = true
				nss = append(nss, ns)
			}
		}
	}
	sort.Strings(nss)
	ns := `namespace=` + strconv.Quote(nss[0])
	if len(nss) > 1 {
		quoted := make([]string, len(nss))
		for i, n := range nss {
			quoted[i] = regexp.QuoteMeta(n)
		}
		ns = `namespace=~` + strconv.Quote(strings.Join(quoted, "|"))
	}
	return []string{ns, label + `=~` + strconv.Quote(strings.Join(starts, "|"))}
}
