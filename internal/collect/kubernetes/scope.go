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
// that run now, each picked by its namespace and the names its controller
// gives its pods (podPattern). A pod no workload that runs now owns, such
// as a CI job's own pod or a one-off Job's, is never read, however many a
// week starts; nor is a namesake's, such as app-worker's beside app's.
//
// Every selector a store can use picks it: an equal namespace and a
// pattern of a name that starts with a literal. So a store that prices a
// query by the series it reads, before it runs it, prices only these. The
// pod-to-owner map is picked the same way and also by each pod's owner
// (Part.Owners), so a pod another workload's pattern happens to match is
// joined only to its own workload, in its own part, and counted once.
type Scope struct {
	entries []entry
}

// entry is one workload, by its kind and name, and the namespaces it runs
// in.
type entry struct {
	name       string
	kind       string
	namespaces []string
	hash       uint32
}

// baseLimit is how much of a generated name's base Kubernetes keeps: 63
// characters less the 5 of its random suffix.
const baseLimit = 58

// generated is a character of the random suffix Kubernetes gives a
// generated name, and of a ReplicaSet's pod-template-hash.
const generated = "[bcdfghjklmnpqrstvwxz2456789]"

// podPattern is the names a workload's controller gives its pods, as a
// regular expression: a Deployment's <name>-<pod-template-hash>-<suffix>,
// a DaemonSet's <name>-<suffix>, a StatefulSet's <name>-<ordinal>, a
// CronJob's Jobs' <name>-<scheduled minute>-<suffix> (an indexed Job's
// with its index), a runner's and a static pod's their owner's name. A
// generated name whose base Kubernetes may cut (baseLimit) is matched by
// the cut base and the characters a name holds. A kind tally does not
// know takes its name and anything after a dash; the owner map still
// keeps a namesake's pods out of it.
func podPattern(kind, name string) string {
	var tail string
	var extra int
	switch kind {
	case "deployment":
		tail, extra = "-"+generated+"{1,10}-"+generated+"{5}", 12
	case "daemonset":
		tail, extra = "-"+generated+"{5}", 1
	case "statefulset":
		tail = "-[0-9]+"
	case CronJob:
		tail, extra = "-[0-9]+(-[0-9]+)?-"+generated+"{5}", 13
	case RunnerSet, StaticPod:
		return ownerPattern(kind, name)
	default:
		tail = "(-.+)?"
	}
	if extra > 0 && len(name)+extra > baseLimit {
		return regexp.QuoteMeta(name[:min(len(name), baseLimit)]) + "[-.a-z0-9]*"
	}
	return regexp.QuoteMeta(name) + tail
}

// ownerPattern is the names the pod-to-owner map gives the owners of a
// workload's pods, exactly those owned folds into it: a CronJob's Jobs,
// <name>-<scheduled minute>; a runner set's runners, <name>-<suffix>;
// any other its own name.
func ownerPattern(kind, name string) string {
	switch {
	case kind == CronJob:
		return regexp.QuoteMeta(name) + "-[0-9]+"
	case kind == RunnerSet && strings.HasSuffix(name, "-runner"):
		return regexp.QuoteMeta(name) + "(-[a-z0-9]+)?"
	}
	return regexp.QuoteMeta(name)
}

// ownerType is the workload_type the pod-to-owner map gives the owners of
// a workload's pods.
func ownerType(kind string) string {
	switch kind {
	case CronJob:
		return "job"
	case RunnerSet:
		return "ephemeralrunner"
	}
	return kind
}

// ScopeOf reads the scope from the round's questions about now (pods,
// cronjobs) and the runner sets the window saw (runner_sets). A workload
// with nothing to size, a one-off Job or a pod no controller owns, adds
// nothing; a CronJob and a runner set count between runs.
func ScopeOf(answers map[string][]promapi.Sample) *Scope {
	type key struct{ kind, name string }
	byKey := map[key]map[string]bool{}
	add := func(namespace, kind, name string) {
		if namespace == "" || name == "" {
			return
		}
		k := key{kind, name}
		if byKey[k] == nil {
			byKey[k] = map[string]bool{}
		}
		byKey[k][namespace] = true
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
	keys := make([]key, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].name != keys[j].name {
			return keys[i].name < keys[j].name
		}
		return keys[i].kind < keys[j].kind
	})
	sc := &Scope{}
	for _, k := range keys {
		h := fnv.New32a()
		h.Write([]byte(k.kind + "/" + k.name))
		e := entry{name: k.name, kind: k.kind, hash: h.Sum32()}
		for ns := range byKey[k] {
			e.namespaces = append(e.namespaces, ns)
		}
		sort.Strings(e.namespaces)
		sc.entries = append(sc.entries, e)
	}
	return sc
}

// Len is how many workloads the scope holds, a name in several namespaces
// once.
func (s *Scope) Len() int { return len(s.entries) }

// A Member is one workload of a scope in one namespace.
type Member struct {
	Namespace string `json:"namespace"`
	Workload  string `json:"workload"`
	Kind      string `json:"kind"`
}

// String names the member in a log line.
func (m Member) String() string { return m.Namespace + "/" + m.Workload }

// Is says the member is the workload a person sizes by its namespace,
// kind, and name, as owned names it.
func (m Member) Is(namespace, kind, workload string) bool {
	return m.Namespace == namespace && strings.EqualFold(m.Kind, kind) && m.Workload == workload
}

// Holds says a pod's owner, by its namespace, workload_type, and name in
// the pod-to-owner map, is the member or folds into it, such as a runner
// into its runner set or a Job into its CronJob.
func (m Member) Holds(namespace, kind, workload string) bool {
	if m.Namespace != namespace || !strings.EqualFold(kind, ownerType(m.Kind)) {
		return false
	}
	switch m.Kind {
	case CronJob:
		minute, ok := strings.CutPrefix(workload, m.Workload+"-")
		_, err := strconv.ParseUint(minute, 10, 64)
		return ok && err == nil
	case RunnerSet:
		_, set, _ := owned(kind, workload, nil, namespace)
		return set == m.Workload
	}
	return workload == m.Workload
}

// Members are the workloads in a part's share, in order.
func (s *Scope) Members(p Part) []Member {
	var out []Member
	for _, e := range s.share(p) {
		for _, ns := range e.namespaces {
			out = append(out, Member{Namespace: ns, Workload: e.name, Kind: e.kind})
		}
	}
	return out
}

// Divide cuts the scope in two: the members a sample names by its
// namespace, workload, and workload_type labels (a pod's owner, such as a
// ReplicaSet's Deployment, a Job, or a runner), and the rest.
func (s *Scope) Divide(samples []promapi.Sample) (in, out *Scope) {
	named := map[string][]promapi.Sample{}
	for _, x := range samples {
		ns := x.Labels["namespace"]
		named[ns] = append(named[ns], x)
	}
	return s.cut(func(m Member) bool {
		for _, x := range named[m.Namespace] {
			if m.Holds(m.Namespace, x.Labels["workload_type"], x.Labels["workload"]) {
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
			if d.Is(m.Namespace, m.Kind, m.Workload) {
				return true
			}
		}
		return false
	})
	return rest
}

// Only is the scope of just the members keep names.
func (s *Scope) Only(keep []Member) *Scope {
	in, _ := s.cut(func(m Member) bool {
		for _, k := range keep {
			if k.Is(m.Namespace, m.Kind, m.Workload) {
				return true
			}
		}
		return false
	})
	return in
}

// cut splits the scope by its members. An entry keeps its hash, so a
// member stays in the same part of either side as of the whole.
func (s *Scope) cut(in func(Member) bool) (yes, no *Scope) {
	yes, no = &Scope{}, &Scope{}
	for _, e := range s.entries {
		a, b := e, e
		a.namespaces, b.namespaces = nil, nil
		for _, ns := range e.namespaces {
			if in(Member{Namespace: ns, Workload: e.name, Kind: e.kind}) {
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

// matchers are the label matchers that pick the share's pods, by the pod
// label, or its CronJobs' Jobs, by job_name and owner_name: their
// namespaces and the names their controllers give them.
func (s *Scope) matchers(p Part, label string) []string {
	share := s.share(p)
	if label == "job_name" {
		var crons []entry
		for _, e := range share {
			if e.kind == CronJob {
				crons = append(crons, e)
			}
		}
		if len(crons) == 0 {
			return []string{label + `=""`}
		}
		return []string{
			namespaces(crons),
			label + `=~` + alternation(crons, func(e entry) string { return ownerPattern(e.kind, e.name) }),
			`owner_name=~` + alternation(crons, func(e entry) string { return regexp.QuoteMeta(e.name) }),
		}
	}
	if len(share) == 0 {
		return []string{label + `=""`}
	}
	return []string{namespaces(share), label + `=~` + alternation(share, func(e entry) string { return podPattern(e.kind, e.name) })}
}

// owners are the selectors of the pod-to-owner map for the share, one per
// kind of owner: the share's pods (matchers), whose owner is one of the
// share's own workloads of that kind.
func (s *Scope) owners(p Part) [][]string {
	byType := map[string][]entry{}
	var types []string
	for _, e := range s.share(p) {
		t := ownerType(e.kind)
		if byType[t] == nil {
			types = append(types, t)
		}
		byType[t] = append(byType[t], e)
	}
	sort.Strings(types)
	out := make([][]string, 0, len(types))
	for _, t := range types {
		es := byType[t]
		out = append(out, []string{
			namespaces(es),
			`pod=~` + alternation(es, func(e entry) string { return podPattern(e.kind, e.name) }),
			`workload=~` + alternation(es, func(e entry) string { return ownerPattern(e.kind, e.name) }),
			`workload_type=~` + strconv.Quote("(?i)"+regexp.QuoteMeta(t)),
		})
	}
	return out
}

// namespaces is the matcher of the entries' namespaces.
func namespaces(es []entry) string {
	seen := map[string]bool{}
	var nss []string
	for _, e := range es {
		for _, ns := range e.namespaces {
			if !seen[ns] {
				seen[ns] = true
				nss = append(nss, ns)
			}
		}
	}
	sort.Strings(nss)
	if len(nss) == 1 {
		return `namespace=` + strconv.Quote(nss[0])
	}
	quoted := make([]string, len(nss))
	for i, n := range nss {
		quoted[i] = regexp.QuoteMeta(n)
	}
	return `namespace=~` + strconv.Quote(strings.Join(quoted, "|"))
}

// alternation is the quoted alternation of a pattern of each entry, each
// once.
func alternation(es []entry, pattern func(entry) string) string {
	seen := map[string]bool{}
	var alts []string
	for _, e := range es {
		if a := pattern(e); !seen[a] {
			seen[a] = true
			alts = append(alts, a)
		}
	}
	return strconv.Quote(strings.Join(alts, "|"))
}
