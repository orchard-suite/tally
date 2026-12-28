package kubernetes

import (
	"math"
	"sort"
	"strings"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// A Pool is the schedulable nodes that share one set of taints: a pod
// lands on any of them or on none. A pool reserved for other work, such
// as CI or builders, is set apart by its taints, so only the pods that
// tolerate them count its room.
type Pool struct {
	// Name is its taints, or Untainted.
	Name   string   `json:"name"`
	Taints []Taint  `json:"taints,omitempty"`
	Nodes  []string `json:"nodes"`
	// Allocatable is what its nodes offer pods.
	Allocatable Capacity `json:"allocatable"`
	// Requested is what every running or pending pod on its nodes asks for
	// now, as the scheduler counts each pod (PodRequests): the platform's
	// own and every other workload's included.
	Requested Capacity `json:"requested"`
}

// Untainted names the pool of nodes with no taint that keeps pods off.
const Untainted = "untainted"

// A Taint keeps off a node every pod that does not tolerate it. Only the
// effects that keep a pod off count: NoSchedule and NoExecute.
type Taint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

func (t Taint) String() string {
	if t.Value == "" {
		return t.Key + ":" + t.Effect
	}
	return t.Key + "=" + t.Value + ":" + t.Effect
}

// A Placement is a pool a workload's pods may land in, and how many of
// its pods kube-state-metrics shows on its nodes now, finished ones
// included.
type Placement struct {
	Pool string `json:"pool"`
	Pods int    `json:"pods"`
}

// A toleration is one of a pod's, as kube-state-metrics says it.
type toleration struct{ key, operator, value, effect string }

// tolerates says the toleration lets a pod onto a node with the taint, by
// Kubernetes' rule: an empty key with Exists tolerates every taint, an
// empty effect every effect, Exists any value, and Equal (the default)
// the one value.
func (t toleration) tolerates(x Taint) bool {
	if t.effect != "" && t.effect != x.Effect {
		return false
	}
	if t.key == "" {
		return t.operator == "Exists"
	}
	if t.key != x.Key {
		return false
	}
	return t.operator == "Exists" || t.value == x.Value
}

// pools groups the schedulable nodes by their taints, from the round's
// node questions, and says which pool each node is in.
func pools(answers map[string][]promapi.Sample) ([]Pool, map[string]string) {
	cordoned := map[string]bool{}
	for _, s := range answers["node_unschedulable"] {
		cordoned[s.Labels["node"]] = true
	}
	nodes := map[string]bool{}
	var names []string
	for _, s := range answers["node_allocatable"] {
		n := s.Labels["node"]
		if n != "" && !cordoned[n] && !nodes[n] {
			nodes[n] = true
			names = append(names, n)
		}
	}
	taints := map[string][]Taint{}
	for _, s := range answers["node_taints"] {
		n := s.Labels["node"]
		taints[n] = append(taints[n], Taint{Key: s.Labels["key"], Value: s.Labels["value"], Effect: s.Labels["effect"]})
	}
	byName := map[string]*Pool{}
	of := map[string]string{}
	for _, n := range names {
		ts := taints[n]
		sort.Slice(ts, func(i, j int) bool { return ts[i].String() < ts[j].String() })
		name := Untainted
		if len(ts) > 0 {
			parts := make([]string, len(ts))
			for i, t := range ts {
				parts[i] = t.String()
			}
			name = strings.Join(parts, ", ")
		}
		p, ok := byName[name]
		if !ok {
			p = &Pool{Name: name, Taints: ts}
			byName[name] = p
		}
		p.Nodes = append(p.Nodes, n)
		of[n] = name
	}
	add := func(c *Capacity, s promapi.Sample) {
		switch s.Labels["resource"] {
		case "cpu":
			c.CPU += s.Value
		case "memory":
			c.Memory += s.Value
		}
	}
	for _, s := range answers["node_allocatable"] {
		if p := byName[of[s.Labels["node"]]]; p != nil {
			add(&p.Allocatable, s)
		}
	}
	for _, s := range answers["node_requested"] {
		if p := byName[of[s.Labels["node"]]]; p != nil {
			add(&p.Requested, s)
		}
	}
	out := make([]Pool, 0, len(byName))
	for _, p := range byName {
		sort.Strings(p.Nodes)
		out = append(out, *p)
	}
	// The untainted pool first, where most workloads land; then the most
	// cores first.
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Name == Untainted) != (out[j].Name == Untainted) {
			return out[i].Name == Untainted
		}
		if out[i].Allocatable.CPU != out[j].Allocatable.CPU {
			return out[i].Allocatable.CPU > out[j].Allocatable.CPU
		}
		return out[i].Name < out[j].Name
	})
	return out, of
}

// Room is the schedulable nodes' room, whole and by pool.
type Room struct {
	Allocatable Capacity
	Pools       []Pool
}

// room adds the pools up.
func room(ps []Pool) Room {
	r := Room{Pools: ps}
	for _, p := range ps {
		r.Allocatable.CPU += p.Allocatable.CPU
		r.Allocatable.Memory += p.Allocatable.Memory
	}
	return r
}

// landing says which pools each workload's pods may land in. A pool its
// pods are on now is one. So is each pool whose taints its pods tolerate,
// when kube-state-metrics exports tolerations and the workload has no node
// selector: a node selector narrows to labels the metrics do not hold, so
// such a workload keeps the pools its pods are on. A workload with neither
// lands in the untainted pool. Required node affinity is not in the
// metrics; a pool it rules out still counts when its taints allow.
type landing struct {
	pools     []Pool
	node      map[string]string
	placed    map[wkey]map[string]int
	tolerated map[wkey][]toleration
	selected  map[wkey]bool
	known     bool
}

// wkey is a workload a person sizes, by namespace, kind, and name.
type wkey struct{ ns, kind, name string }

func newLanding(answers map[string][]promapi.Sample, ps []Pool, node map[string]string, cron map[string]string) *landing {
	l := &landing{pools: ps, node: node, placed: map[wkey]map[string]int{}, tolerated: map[wkey][]toleration{}, selected: map[wkey]bool{}, known: len(answers["tolerations"]) > 0}
	at := func(s promapi.Sample) (wkey, bool) {
		kind, name, ok := owned(s.Labels["workload_type"], s.Labels["workload"], cron, s.Labels["namespace"])
		return wkey{s.Labels["namespace"], kind, name}, ok
	}
	for _, s := range answers["placed"] {
		k, ok := at(s)
		pool, in := node[s.Labels["node"]]
		if !ok || !in {
			continue
		}
		if l.placed[k] == nil {
			l.placed[k] = map[string]int{}
		}
		l.placed[k][pool] += int(math.Round(s.Value))
	}
	for _, s := range answers["tolerations"] {
		if k, ok := at(s); ok {
			l.tolerated[k] = append(l.tolerated[k], toleration{s.Labels["key"], s.Labels["operator"], s.Labels["value"], s.Labels["effect"]})
		}
	}
	for _, s := range answers["node_selectors"] {
		k, ok := at(s)
		if !ok {
			continue
		}
		for label := range s.Labels {
			if strings.HasPrefix(label, "nodeselector_") {
				l.selected[k] = true
			}
		}
	}
	return l
}

// of is the pools a workload may land in, those its pods are on first,
// the most pods first.
func (l *landing) of(k wkey) []Placement {
	if len(l.pools) == 0 {
		return nil
	}
	may := map[string]int{}
	for pool, n := range l.placed[k] {
		may[pool] = n
	}
	if ts := l.tolerated[k]; l.known && len(ts) > 0 && !l.selected[k] {
		for _, p := range l.pools {
			if allows(ts, p.Taints) {
				if _, ok := may[p.Name]; !ok {
					may[p.Name] = 0
				}
			}
		}
	}
	if len(may) == 0 {
		for _, p := range l.pools {
			if p.Name == Untainted {
				may[p.Name] = 0
			}
		}
	}
	out := make([]Placement, 0, len(may))
	for pool, n := range may {
		out = append(out, Placement{Pool: pool, Pods: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pods != out[j].Pods {
			return out[i].Pods > out[j].Pods
		}
		if (out[i].Pool == Untainted) != (out[j].Pool == Untainted) {
			return out[i].Pool == Untainted
		}
		return out[i].Pool < out[j].Pool
	})
	return out
}

// allows says the tolerations let a pod past every taint.
func allows(ts []toleration, taints []Taint) bool {
	for _, x := range taints {
		ok := false
		for _, t := range ts {
			if t.tolerates(x) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// An Autoscaler adds a workload's pods when their use passes a part of
// their request. Shrinking the request lowers the use it adds pods at,
// so the advice says the target that keeps it where it is. An autoscaler
// whose target is an amount of use per pod is not moved by a request and
// is not listed.
type Autoscaler struct {
	Name string `json:"name"`
	// Resource is cpu or memory.
	Resource string `json:"resource"`
	// Container is the one container a container target reads; empty for
	// the whole pod's.
	Container string `json:"container,omitempty"`
	// Target is the percent of the request it adds pods past.
	Target float64 `json:"target"`
	// Advised is the target that keeps it adding pods at the same use
	// once the advice is taken; 0 when the advice leaves its request.
	Advised float64 `json:"advised,omitempty"`
}

// autoscalers reads the autoscalers by the workload they scale.
func autoscalers(answers map[string][]promapi.Sample) map[wkey][]Autoscaler {
	out := map[wkey][]Autoscaler{}
	for _, s := range answers["autoscalers"] {
		r := s.Labels["metric_name"]
		if r != "cpu" && r != "memory" {
			continue
		}
		k := wkey{s.Labels["namespace"], strings.ToLower(s.Labels["scaletargetref_kind"]), s.Labels["scaletargetref_name"]}
		out[k] = append(out[k], Autoscaler{Name: s.Labels["horizontalpodautoscaler"], Resource: r, Container: s.Labels["container"], Target: s.Value})
	}
	return out
}

// advise fills what the workload's advice does to each autoscaler: the
// target times the request it reads before over after, so it adds pods at
// the same use. A target reads the pod's running containers, startup ones
// never, or its one container.
func advise(w *Workload) {
	for i := range w.Autoscalers {
		a := &w.Autoscalers[i]
		var before, after float64
		for _, c := range w.Containers {
			if c.Init || (a.Container != "" && c.Name != a.Container) {
				continue
			}
			m := c.CPU
			if a.Resource == "memory" {
				m = c.Memory
			}
			before += m.Request
			after += Advised(m)
		}
		a.Advised = 0
		if before > 0 && after > 0 {
			if v := math.Round(a.Target * before / after); v != a.Target {
				a.Advised = v
			}
		}
	}
}
