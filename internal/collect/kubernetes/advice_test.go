package kubernetes

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// row is one answer's sample with its labels.
func row(v float64, kv ...string) promapi.Sample {
	s := sample(kv...)
	s.Value = v
	return s
}

// shop is the labels of one container of the web/shop deployment.
func shop(container string) []string {
	return []string{"namespace", "web", "workload", "shop", "workload_type", "deployment", "container", container}
}

func workload(t *testing.T, ws []Workload, name string) Workload {
	t.Helper()
	for _, w := range ws {
		if w.Workload == name {
			return w
		}
	}
	t.Fatalf("no workload %s in %+v", name, ws)
	return Workload{}
}

func container(t *testing.T, w Workload, name string) Container {
	t.Helper()
	for _, c := range w.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %s in %+v", name, w)
	return Container{}
}

// A startup container's request is read like any other's: the size
// questions read every init container, not only sidecars, and the
// window's init question marks it as one that runs to its end.
func TestAStartupContainerKeepsItsRequest(t *testing.T) {
	now := Queries("7d")
	for _, name := range []string{"cpu_request", "memory_request", "cpu_limit", "memory_limit"} {
		if q := now[name]; !strings.Contains(q, "kube_pod_init_container_resource_") || strings.Contains(q, `restart_policy="Always"`) {
			t.Errorf("%s reads only the sidecars of the init containers: %s", name, q)
		}
	}
	for name, q := range Last(Slice{0, 1}, nil, Whole) {
		if strings.Contains(q, `restart_policy="Always"`) {
			t.Errorf("%s reads only the sidecars of the init containers: %s", name, q)
		}
	}
	if q := Parted("7d", 0, nil, Whole)["init"]; !strings.Contains(q, `kube_pod_init_container_info{restart_policy!="Always"}`) {
		t.Errorf("init: %s", q)
	}

	got, _ := Shape(map[string][]promapi.Sample{
		"pods":           {row(1, "namespace", "web", "workload", "shop", "workload_type", "deployment")},
		"cpu_request":    {row(0.5, shop("app")...), row(0.25, shop("migrate")...)},
		"memory_request": {row(256<<20, shop("app")...), row(64<<20, shop("migrate")...)},
		"cpu_p95":        {row(0.4, shop("app")...), row(0.2, shop("migrate")...)},
		"memory_peak":    {row(200<<20, shop("app")...), row(40<<20, shop("migrate")...)},
		"init":           {row(1, shop("migrate")...)},
	}, DefaultRule, nil, nil)
	m := container(t, workload(t, got, "shop"), "migrate")
	if !m.Init || m.CPU.Request != 0.25 || m.CPU.Verdict == Unset {
		t.Errorf("the startup container asks for what it set: %+v", m)
	}
}

// A pod's size is the larger of its largest startup container alone and
// its other containers together: a startup container ends before they
// start. A sidecar is one of the others.
func TestAPodIsSizedAsTheSchedulerCountsIt(t *testing.T) {
	w := Workload{Pods: 2, Containers: []Container{
		{Name: "app", CPU: Measure{Request: 1}},
		{Name: "proxy", CPU: Measure{Request: 0.5}},
		{Name: "migrate", Init: true, CPU: Measure{Request: 1.2}},
		{Name: "seed", Init: true, CPU: Measure{Request: 0.3}},
	}}
	if cpu, _ := w.Requests(); cpu != 3 {
		t.Errorf("two pods of 1.5 cores, the startup containers inside it: %v", cpu)
	}
	w.Containers[2].CPU.Request = 2
	if cpu, _ := w.Requests(); cpu != 4 {
		t.Errorf("two pods held at the 2-core startup container: %v", cpu)
	}
}

// CPU is judged on the pods that ran long enough to be steady: a pod that
// lived minutes is only its startup. A workload with no steady pod, such
// as a CronJob whose runs are short, is judged on them all.
func TestShortLivedPodsDoNotSetTheCPU(t *testing.T) {
	q := Parted("7d", 120, nil, Whole)["cpu_p95_steady"]
	if !strings.Contains(q, `count_over_time(node_namespace_pod_container:container_cpu_usage_seconds_total:sum_irate[7d]) >= 120`) {
		t.Errorf("cpu_p95_steady keeps the pods with an hour of samples: %s", q)
	}
	if _, ok := Parted("7d", 0, nil, Whole)["cpu_p95_steady"]; ok {
		t.Errorf("with no steady count, every pod is read")
	}
	pods := []promapi.Sample{row(3, "namespace", "web", "workload", "shop", "workload_type", "deployment")}
	got, _ := Shape(map[string][]promapi.Sample{
		"pods":           pods,
		"cpu_request":    {row(1, shop("app")...)},
		"cpu_p95":        {row(2.4, shop("app")...)},
		"cpu_p95_steady": {row(1.15, shop("app")...)},
	}, DefaultRule, nil, nil)
	c := container(t, workload(t, got, "shop"), "app").CPU
	if c.P95 != 1.15 || !c.Steady || !near(c.Recommended, 1.495) {
		t.Errorf("the steady pods' p95 sizes it: %+v", c)
	}
	got, _ = Shape(map[string][]promapi.Sample{
		"pods":        pods,
		"cpu_request": {row(1, shop("app")...)},
		"cpu_p95":     {row(2.4, shop("app")...)},
	}, DefaultRule, nil, nil)
	if c := container(t, workload(t, got, "shop"), "app").CPU; c.P95 != 2.4 || c.Steady {
		t.Errorf("no steady pod, every pod judges it: %+v", c)
	}
}

// The room is the schedulable nodes by their taints, each pool with what
// every pod on it asks for. A workload lands in the pools its pods are
// on, and in each pool whose taints it tolerates when it has no node
// selector; with no toleration read, in the pools its pods are on.
func TestRoomIsByThePoolsAWorkloadMayLandIn(t *testing.T) {
	gi := float64(1 << 30)
	n := func(node, resource string, v float64) promapi.Sample {
		return row(v, "node", node, "resource", resource)
	}
	pod := func(ns, name, node string) promapi.Sample {
		return row(1, "namespace", ns, "workload", name, "workload_type", "deployment", "node", node)
	}
	tol := func(name, key, op, value, effect string) promapi.Sample {
		return row(1, "namespace", "ci", "workload", name, "workload_type", "deployment", "key", key, "operator", op, "value", value, "effect", effect)
	}
	answers := map[string][]promapi.Sample{
		"pods": {
			row(2, "namespace", "web", "workload", "shop", "workload_type", "deployment"),
			row(1, "namespace", "ci", "workload", "builder", "workload_type", "deployment"),
			row(1, "namespace", "ci", "workload", "pinned", "workload_type", "deployment"),
		},
		"cpu_request": {row(1, shop("app")...), row(1, "namespace", "ci", "workload", "builder", "workload_type", "deployment", "container", "b"), row(1, "namespace", "ci", "workload", "pinned", "workload_type", "deployment", "container", "p")},
		"node_allocatable": {
			n("node-1", "cpu", 8), n("node-1", "memory", 32*gi),
			n("node-2", "cpu", 8), n("node-2", "memory", 32*gi),
			n("ci-1", "cpu", 16), n("ci-1", "memory", 64*gi),
			n("old-1", "cpu", 8), n("old-1", "memory", 32*gi),
		},
		"node_unschedulable": {row(1, "node", "old-1")},
		"node_taints":        {row(1, "node", "ci-1", "key", "pool", "value", "ci", "effect", "NoSchedule")},
		"node_requested": {
			n("node-1", "cpu", 6), n("node-1", "memory", 20*gi),
			n("node-2", "cpu", 3.5), n("node-2", "memory", 10*gi),
			n("ci-1", "cpu", 2), n("ci-1", "memory", 4*gi),
			n("old-1", "cpu", 1),
		},
		"placed": {pod("web", "shop", "node-1"), pod("web", "shop", "node-2"), pod("ci", "builder", "ci-1"), pod("ci", "pinned", "ci-1")},
		"tolerations": {
			tol("builder", "pool", "Equal", "ci", "NoSchedule"),
			tol("pinned", "pool", "Exists", "", ""),
			tol("builder", "node.kubernetes.io/not-ready", "Exists", "", "NoExecute"),
		},
		"node_selectors": {row(1, "namespace", "ci", "workload", "pinned", "workload_type", "deployment", "nodeselector_pool", "ci")},
	}
	got, room := Shape(answers, DefaultRule, nil, nil)
	if len(room.Pools) != 2 || room.Allocatable.CPU != 32 {
		t.Fatalf("two pools, the cordoned node left out: %+v", room)
	}
	plain, ci := room.Pools[0], room.Pools[1]
	if plain.Name != Untainted || plain.Allocatable.CPU != 16 || plain.Requested.CPU != 9.5 || strings.Join(plain.Nodes, ",") != "node-1,node-2" {
		t.Errorf("untainted pool %+v", plain)
	}
	if ci.Name != "pool=ci:NoSchedule" || ci.Allocatable.CPU != 16 || ci.Requested.CPU != 2 {
		t.Errorf("ci pool %+v", ci)
	}
	want := map[string]string{"shop": "untainted:2", "builder": "pool=ci:NoSchedule:1 untainted:0", "pinned": "pool=ci:NoSchedule:1"}
	for name, w := range want {
		var s []string
		for _, p := range workload(t, got, name).Pools {
			s = append(s, p.Pool+":"+strconv.Itoa(p.Pods))
		}
		if strings.Join(s, " ") != w {
			t.Errorf("%s lands in %v, want %s", name, s, w)
		}
	}
	// With no toleration read, a workload lands where its pods are, or in
	// the untainted pool when none is placed.
	delete(answers, "tolerations")
	answers["pods"] = append(answers["pods"], row(0, "namespace", "batch", "workload", "nightly", "workload_type", "statefulset"))
	answers["cpu_request"] = append(answers["cpu_request"], row(1, "namespace", "batch", "workload", "nightly", "workload_type", "statefulset", "container", "n"))
	answers["pods"][len(answers["pods"])-1].Value = 1
	got, _ = Shape(answers, DefaultRule, nil, nil)
	if p := workload(t, got, "builder").Pools; len(p) != 1 || p[0].Pool != ci.Name {
		t.Errorf("builder without tolerations: %+v", p)
	}
	if p := workload(t, got, "nightly").Pools; len(p) != 1 || p[0].Pool != Untainted || p[0].Pods != 0 {
		t.Errorf("an unplaced workload lands in the untainted pool: %+v", p)
	}
}

// An autoscaler that adds pods past a percent of the CPU request adds
// them at less use once the request shrinks: the advice says the target
// that keeps the use it adds pods at. A target on one container reads
// that container alone; one on an amount of use is not asked for.
func TestTheAdviceSaysWhatItDoesToAnAutoscaler(t *testing.T) {
	if q := Queries("7d")["autoscalers"]; !strings.Contains(q, `metric_target_type="utilization"`) {
		t.Errorf("autoscalers reads only targets on a part of a request: %s", q)
	}
	got, _ := Shape(map[string][]promapi.Sample{
		"pods":           {row(2, "namespace", "web", "workload", "shop", "workload_type", "deployment")},
		"cpu_request":    {row(1, shop("app")...), row(0.1, shop("proxy")...)},
		"memory_request": {row(1<<30, shop("app")...)},
		"cpu_p95":        {row(0.2, shop("app")...), row(0.05, shop("proxy")...)},
		"memory_peak":    {row(900<<20, shop("app")...)},
		"autoscalers": {
			row(70, "namespace", "web", "horizontalpodautoscaler", "shop", "metric_name", "cpu", "scaletargetref_kind", "Deployment", "scaletargetref_name", "shop"),
			row(80, "namespace", "web", "horizontalpodautoscaler", "shop-app", "metric_name", "cpu", "container", "app", "scaletargetref_kind", "Deployment", "scaletargetref_name", "shop"),
			row(75, "namespace", "web", "horizontalpodautoscaler", "shop-mem", "metric_name", "memory", "scaletargetref_kind", "Deployment", "scaletargetref_name", "shop"),
		},
	}, DefaultRule, nil, nil)
	w := workload(t, got, "shop")
	if c := container(t, w, "app").CPU; c.Verdict != Over || c.Recommended != 0.26 {
		t.Fatalf("app cpu %+v", c)
	}
	by := map[string]Autoscaler{}
	for _, a := range w.Autoscalers {
		by[a.Name] = a
	}
	// The pod asks 1.1 cores now and 0.26 + 0.1 after: 70% of 1.1 is 0.77
	// cores, which is 214% of 0.36.
	if a := by["shop"]; a.Target != 70 || a.Advised != 214 {
		t.Errorf("pod target %+v", a)
	}
	if a := by["shop-app"]; a.Container != "app" || a.Advised != math.Round(80*1/0.26) {
		t.Errorf("container target %+v", a)
	}
	if a := by["shop-mem"]; a.Advised != 0 {
		t.Errorf("memory fits, so its target stays: %+v", a)
	}
}

// A kill under a smaller limit than the one in force now was answered
// when the limit was raised; one under the limit now is a risk.
func TestAKillTheLimitAnsweredIsNoRisk(t *testing.T) {
	mi := float64(1 << 20)
	was := 512 * mi
	m := DefaultRule.JudgeMemory(Measure{Request: 768 * mi, Limit: 1024 * mi, Peak: 600 * mi, Kills: 3, KillLimit: &was})
	if m.Verdict == Risk || m.Note != "killed for memory 3 times in the window under a limit of 512Mi; its limit is 1Gi now" {
		t.Errorf("answered: %+v", m)
	}
	now := 1024 * mi
	if m := DefaultRule.JudgeMemory(Measure{Request: 768 * mi, Limit: 1024 * mi, Peak: 600 * mi, Kills: 1, KillLimit: &now}); m.Verdict != Risk {
		t.Errorf("killed under the limit now: %+v", m)
	}
	if m := DefaultRule.JudgeMemory(Measure{Request: 768 * mi, Limit: 1024 * mi, Peak: 600 * mi, Kills: 1}); m.Verdict != Risk {
		t.Errorf("no kill limit read: %+v", m)
	}
	q := Parted("7d", 0, nil, Whole)["memory_kill_limit"]
	if !strings.Contains(q, `max_over_time(kube_pod_container_resource_limits{resource="memory"}[7d])`) || !strings.Contains(q, `reason="OOMKilled"`) {
		t.Errorf("memory_kill_limit: %s", q)
	}
	got, _ := Shape(map[string][]promapi.Sample{
		"pods":              {row(1, "namespace", "web", "workload", "shop", "workload_type", "deployment")},
		"memory_request":    {row(768*mi, shop("app")...)},
		"memory_limit":      {row(1024*mi, shop("app")...)},
		"memory_peak":       {row(600*mi, shop("app")...)},
		"memory_kills":      {row(3, shop("app")...)},
		"memory_kill_limit": {row(512*mi, shop("app")...)},
	}, DefaultRule, nil, nil)
	if c := container(t, workload(t, got, "shop"), "app").Memory; c.Verdict == Risk || c.KillLimit == nil || *c.KillLimit != 512*mi {
		t.Errorf("shaped: %+v", c)
	}
}

// A quiet window never shrinks a request under what the lookback used:
// a request that fits the lookback is no over, and a shrink is sized to
// the larger use. Only the workloads the window would shrink are asked.
func TestAQuietWeekDoesNotShrinkWhatABusyOneNeeds(t *testing.T) {
	gi := float64(1 << 30)
	m := DefaultRule.JudgeMemory(Measure{Request: 4 * gi, Peak: 0.4 * gi, Lookback: 3 * gi})
	if m.Verdict != "" || !strings.Contains(m.Note, "lookback") {
		t.Errorf("fits the lookback: %+v", m)
	}
	m = DefaultRule.JudgeMemory(Measure{Request: 4 * gi, Peak: 0.4 * gi, Lookback: gi})
	if m.Verdict != Over || m.Recommended != Size(1.3*gi, MemoryFloor, MemoryStep) {
		t.Errorf("shrinks to the lookback: %+v", m)
	}
	c := DefaultRule.JudgeCPU(Measure{Request: 2, P95: 0.1, Lookback: 1.2}, 0)
	if c.Verdict != "" {
		t.Errorf("cpu fits the lookback: %+v", c)
	}
	ws := []Workload{
		{Namespace: "web", Workload: "shop", Kind: "deployment", Containers: []Container{{Name: "app", Memory: Measure{Verdict: Over}}}},
		{Namespace: "web", Workload: "api", Kind: "deployment", Containers: []Container{{Name: "app", Memory: Measure{Verdict: Under}}}},
	}
	if s := Shrinking(ws); len(s) != 1 || s[0].Workload != "shop" {
		t.Errorf("shrinking %+v", s)
	}
	scope := ScopeOf(map[string][]promapi.Sample{"pods": {
		row(1, "namespace", "web", "workload", "shop", "workload_type", "deployment"),
		row(1, "namespace", "web", "workload", "api", "workload_type", "deployment"),
	}}).Only(Shrinking(ws))
	for name, q := range Lookback("28d", 60, scope, Whole) {
		if !strings.Contains(q, "[28d]") || strings.Contains(q, "api") {
			t.Errorf("%s: %s", name, q)
		}
	}
}
