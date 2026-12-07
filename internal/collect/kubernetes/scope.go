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

// entry is one start of a name, the namespaces its workloads run in, and
// the kind of owner it was read from. No entry's prefix starts another's,
// so a pod's name has at most one.
type entry struct {
	prefix     string
	kind       string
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
	kinds := map[string]string{}
	add := func(namespace, kind, name string) {
		if namespace == "" || name == "" {
			return
		}
		if len(name) > baseLimit {
			name = name[:baseLimit]
		}
		if byPrefix[name] == nil {
			byPrefix[name] = map[string]bool{}
			kinds[name] = kind
		}
		byPrefix[name][namespace] = true
	}
	for _, name := range []string{"pods", "runner_sets"} {
		for _, s := range answers[name] {
			kind := strings.ToLower(s.Labels["workload_type"])
			if kind == "job" {
				continue
			}
			if k, wl, ok := owned(kind, s.Labels["workload"], nil, s.Labels["namespace"]); ok {
				add(s.Labels["namespace"], k, wl)
			}
		}
	}
	for _, s := range answers["cronjobs"] {
		add(s.Labels["namespace"], CronJob, s.Labels["cronjob"])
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
		sc.entries = append(sc.entries, entry{prefix: p, kind: kinds[p], hash: h.Sum32()})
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

// A Member is one workload of a scope in one namespace: the start of its
// pods' names, which is its name unless Kubernetes cut it.
type Member struct {
	Namespace string `json:"namespace"`
	Workload  string `json:"workload"`
	Kind      string `json:"kind"`
}

// String names the member in a log line.
func (m Member) String() string { return m.Namespace + "/" + m.Workload }

// Holds says the member is the owner a person sizes of a workload by its
// namespace and name, such as a runner set of its runner or a CronJob of
// its Job.
func (m Member) Holds(namespace, workload string) bool {
	return m.Namespace == namespace && strings.HasPrefix(workload, m.Workload)
}

// Members are the workloads in a part's share, in order.
func (s *Scope) Members(p Part) []Member {
	var out []Member
	for _, e := range s.share(p) {
		for _, ns := range e.namespaces {
			out = append(out, Member{Namespace: ns, Workload: e.prefix, Kind: e.kind})
		}
	}
	return out
}

// Divide cuts the scope in two: the members a sample names by its
// namespace and workload labels (a pod's owner, such as a ReplicaSet's
// Deployment, a Job, or a runner), and the rest.
func (s *Scope) Divide(samples []promapi.Sample) (in, out *Scope) {
	named := map[string][]string{}
	for _, x := range samples {
		ns := x.Labels["namespace"]
		named[ns] = append(named[ns], x.Labels["workload"])
	}
	return s.cut(func(m Member) bool {
		for _, wl := range named[m.Namespace] {
			if m.Holds(m.Namespace, wl) {
				return true
			}
		}
		return false
	})
}

// Without is the scope less the members drop names.
func (s *Scope) Without(drop []Member) *Scope {
	_, rest := s.cut(func(m Member) bool {
		for _, d := range drop {
			if d.Namespace == m.Namespace && d.Workload == m.Workload {
				return true
			}
		}
		return false
	})
	return rest
}

// cut splits the scope by its members. An entry keeps its hash, so a
// member stays in the same part of either side as of the whole.
func (s *Scope) cut(in func(Member) bool) (yes, no *Scope) {
	yes, no = &Scope{}, &Scope{}
	for _, e := range s.entries {
		a, b := e, e
		a.namespaces, b.namespaces = nil, nil
		for _, ns := range e.namespaces {
			if in(Member{Namespace: ns, Workload: e.prefix, Kind: e.kind}) {
				a.namespaces = append(a.namespaces, ns)
			} else {
				b.namespaces = append(b.namespaces, ns)
			}
		}
		if len(a.namespaces) > 0 {
			yes.entries = append(yes.entries, a)
		}
		if len(b.namespaces) > 0 {
			no.entries = append(no.entries, b)
		}
	}
	return yes, no
}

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
