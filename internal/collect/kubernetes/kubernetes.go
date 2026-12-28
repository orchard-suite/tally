// Package kubernetes reads what each workload's containers ask for, may
// use, and did use from Prometheus, and says where a request is wrong or a
// container is in trouble. It turns on with PROMETHEUS_URL.
package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/azure"
	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// Workload is one deployment, statefulset, daemonset, CronJob, runner set,
// or static pod set that runs now: its pods now and each container's
// sizing. Sizes are one pod's, the size a person writes in the manifest.
type Workload struct {
	Namespace string `json:"namespace"`
	Workload  string `json:"workload"`
	Kind      string `json:"kind"`
	// Pods is how many of its pods are running or pending now; a CronJob
	// or a runner set between runs has none.
	Pods int `json:"pods"`
	// Managed says the platform, not a person, sets its sizes: a static
	// pod, or a namespace K8S_MANAGED names.
	Managed bool `json:"managed,omitempty"`
	// Unsized says why the round could not size it, when it could not:
	// its containers then carry their sizes but no use and no verdict.
	Unsized string `json:"unsized,omitempty"`
	// Pools are the node pools its pods may land in, by their taints, with
	// how many of its pods run in each now.
	Pools []Placement `json:"pools,omitempty"`
	// Autoscalers are the autoscalers that add its pods at a part of a
	// request, and what the advice does to each.
	Autoscalers []Autoscaler `json:"autoscalers,omitempty"`
	Containers  []Container  `json:"containers"`
}

// Unsized is a workload a round could not size, and why.
type Unsized struct {
	Member
	Reason string `json:"reason"`
}

// Container is one container of a workload's pods.
type Container struct {
	Name string `json:"name"`
	// Init marks a startup container: an init container that runs to its
	// end before the others start. A sidecar, an init container that runs
	// beside them (restartPolicy Always), is not one.
	Init   bool    `json:"init,omitempty"`
	CPU    Measure `json:"cpu"`
	Memory Measure `json:"memory"`
}

// Requests is what the workload's pods ask for now, together, as the
// scheduler counts each pod (PodSize).
func (w Workload) Requests() (cpu, memory float64) {
	cpu = w.PodSize(func(c Container) float64 { return c.CPU.Request })
	memory = w.PodSize(func(c Container) float64 { return c.Memory.Request })
	return cpu * float64(w.Pods), memory * float64(w.Pods)
}

// PodSize is one pod's size of a value of its containers as the scheduler
// counts it: the larger of its largest startup container alone, and its
// other containers (sidecars with them) together. A startup container
// ends before the others start, so the two never hold at once.
func (w Workload) PodSize(value func(Container) float64) float64 {
	var run, start float64
	for _, c := range w.Containers {
		if c.Init {
			start = math.Max(start, value(c))
		} else {
			run += value(c)
		}
	}
	return math.Max(run, start)
}

// Advised is a container resource's size once the advice is taken: the
// advised request where it has a verdict, its request where it fits.
func Advised(m Measure) float64 {
	if m.Verdict != "" {
		return m.Recommended
	}
	return m.Request
}

// Measure is one resource of one container, in cores or bytes, for the
// busiest of its pods.
type Measure struct {
	Request float64 `json:"request"`
	Limit   float64 `json:"limit"`
	P95     float64 `json:"p95"`
	Peak    float64 `json:"peak"`
	// Steady says P95 is read from the pods that ran SteadyLife or more,
	// leaving out the startup of pods that lived only minutes (CPU only).
	Steady bool `json:"steady,omitempty"`
	// Lookback is the use over the lookback, longer than the window: CPU
	// at p95, memory at its peak. A request is never shrunk under it, so a
	// quiet week does not shrink what a busy one needs. Read only for a
	// container the window alone would shrink.
	Lookback float64 `json:"lookback,omitempty"`
	// Kills is how many times the container restarted after the kernel
	// killed it for its memory, over the window (memory only).
	Kills float64 `json:"kills,omitempty"`
	// KillLimit is the largest memory limit a killed pod had, 0 when it
	// had none; absent when it was not read. Kills under a limit smaller
	// than the one in force now are already answered (memory only).
	KillLimit *float64 `json:"kill_limit,omitempty"`
	// Throttled is the part of its CPU periods the limit held it back in,
	// over the window (CPU only).
	Throttled float64 `json:"throttled,omitempty"`
	// Recommended is the request that fits; 0 when nothing was used.
	Recommended float64 `json:"recommended"`
	// RecommendedLimit is the limit that stops the trouble; 0 keeps the
	// limit as it is.
	RecommendedLimit float64 `json:"recommended_limit,omitempty"`
	// Verdict is risk, under, unset, over, or empty when it fits.
	Verdict string `json:"verdict,omitempty"`
	// Reason says why a risk is one.
	Reason string `json:"reason,omitempty"`
	// Note says what the verdict already weighed, such as kills a raised
	// limit answered.
	Note string `json:"note,omitempty"`
}

// Verdicts, the most urgent first.
const (
	// Risk is a container in trouble now: killed for memory, near its
	// memory limit, or held back by its CPU limit.
	Risk = "risk"
	// Under is a request below what the container uses.
	Under = "under"
	// Unset is a container that uses the resource with no request at all.
	Unset = "unset"
	// Over is a request well above what the container uses.
	Over = "over"
)

// Verdicts are the verdicts, the most urgent first.
var Verdicts = []string{Risk, Under, Unset, Over}

// Rank orders verdicts: lower is more urgent; a fit is last.
func Rank(verdict string) int {
	for i, v := range Verdicts {
		if v == verdict {
			return i
		}
	}
	return len(Verdicts)
}

// Rule is the right-sizing rule. CPU is sized to its p95: a busy moment
// past it only slows the container. Memory is sized to its peak: past its
// limit the container is killed.
type Rule struct {
	// Headroom above the use the recommended request keeps, as a fraction.
	Headroom float64
	// OverAt and UnderAt are request-to-use ratios past which a request is
	// flagged.
	OverAt, UnderAt float64
}

// DefaultRule flags a request past 2x or under 0.8x of its use and
// recommends the use plus 30 percent.
var DefaultRule = Rule{Headroom: 0.3, OverAt: 2, UnderAt: 0.8}

// The sizes a person writes: no less than the floor, rounded up to the step.
const (
	CPUFloor    = 0.01
	CPUStep     = 0.005
	MemoryFloor = 32 << 20
	MemoryStep  = 16 << 20
)

// Trouble thresholds. A CPU limit that holds a container back in a quarter
// of its periods slows it; a memory peak at 90% of the limit is one spike
// from a kill. A limit raised for trouble gets LimitHeadroom above the
// larger of the limit and the use. ThrottleMinPeriods keeps a container
// that barely ran from reading as throttled.
const (
	ThrottledAt        = 0.25
	LimitAt            = 0.9
	LimitHeadroom      = 0.5
	ThrottleMinPeriods = 600
)

// Size rounds a size up to what a person writes.
func Size(v, floor, step float64) float64 {
	return math.Max(floor, math.Ceil(v/step-1e-9)*step)
}

// JudgeCPU fills a CPU measure's recommendation and verdict.
func (r Rule) JudgeCPU(m Measure, periods float64) Measure {
	m.Recommended, m.RecommendedLimit, m.Verdict, m.Reason, m.Note = 0, 0, "", "", ""
	if m.P95 > 0 {
		m.Recommended = Size(m.P95*(1+r.Headroom), CPUFloor, CPUStep)
	}
	if m.Throttled >= ThrottledAt && periods >= ThrottleMinPeriods && m.Limit > 0 {
		m.Verdict = Risk
		m.Reason = fmt.Sprintf("its limit held it back in %.0f%% of its CPU periods", m.Throttled*100)
		m.RecommendedLimit = Size(math.Max(m.Limit, m.Peak)*(1+LimitHeadroom), CPUFloor, CPUStep)
		m.Recommended = math.Max(m.Recommended, m.Request)
		return m
	}
	m = r.judge(m, m.P95, CPUFloor, CPUStep)
	return withinLimit(m, CPUFloor, CPUStep)
}

// JudgeMemory fills a memory measure's recommendation and verdict.
func (r Rule) JudgeMemory(m Measure) Measure {
	m.Recommended, m.RecommendedLimit, m.Verdict, m.Reason, m.Note = 0, 0, "", "", ""
	if m.Peak > 0 {
		m.Recommended = Size(m.Peak*(1+r.Headroom), MemoryFloor, MemoryStep)
	}
	// A kill under a smaller limit than the one in force now was answered
	// when the limit was raised: it is noted, and the peak against the
	// limit now judges the rest.
	answered := m.Kills >= 1 && m.KillLimit != nil && m.Limit > *m.KillLimit
	if answered {
		was := "no limit"
		if *m.KillLimit > 0 {
			was = "a limit of " + Quantity(*m.KillLimit)
		}
		m.Note = fmt.Sprintf("killed for memory %s in the window under %s; its limit is %s now", times(m.Kills), was, Quantity(m.Limit))
	}
	switch {
	case m.Kills >= 1 && !answered:
		m.Reason = fmt.Sprintf("killed for memory %s in the window", times(m.Kills))
	case m.Limit > 0 && m.Peak >= LimitAt*m.Limit:
		m.Reason = fmt.Sprintf("peaked at %.0f%% of its limit", m.Peak/m.Limit*100)
	}
	if m.Reason != "" {
		m.Verdict = Risk
		if m.Limit > 0 {
			m.RecommendedLimit = Size(math.Max(m.Limit, m.Peak)*(1+LimitHeadroom), MemoryFloor, MemoryStep)
		}
		m.Recommended = math.Max(m.Recommended, m.Request)
		return withinLimit(m, MemoryFloor, MemoryStep)
	}
	m = r.judge(m, m.Peak, MemoryFloor, MemoryStep)
	return withinLimit(m, MemoryFloor, MemoryStep)
}

// judge gives a measure without trouble its verdict against its use. A
// shrink also holds against the lookback's use: the request that fits is
// never under it, and a request that fits the lookback is no over.
func (r Rule) judge(m Measure, use, floor, step float64) Measure {
	m.Verdict = r.verdict(m, use)
	if m.Verdict == Over && m.Lookback > use {
		m.Recommended = Size(m.Lookback*(1+r.Headroom), floor, step)
		m.Verdict = r.verdict(m, m.Lookback)
		said := "fits the use over the lookback, above the window's"
		if m.Verdict == Over {
			said = "sized to the use over the lookback, above the window's"
		}
		m.Note = strings.TrimPrefix(m.Note+"; "+said, "; ")
	}
	return m
}

// Quantity is a size in bytes as a manifest writes it: Mi, or Gi when whole.
func Quantity(b float64) string {
	mi := math.Round(b / (1 << 20))
	if mi >= 1024 && math.Mod(mi, 1024) == 0 {
		return strconv.FormatFloat(mi/1024, 'f', -1, 64) + "Gi"
	}
	return strconv.FormatFloat(mi, 'f', -1, 64) + "Mi"
}

// withinLimit raises the limit an advised request would pass: a request
// over its limit is not a pod Kubernetes admits.
func withinLimit(m Measure, floor, step float64) Measure {
	limit := m.Limit
	if m.RecommendedLimit > 0 {
		limit = m.RecommendedLimit
	}
	if m.Verdict != "" && limit > 0 && m.Recommended > limit {
		m.RecommendedLimit = Size(m.Recommended*(1+LimitHeadroom), floor, step)
	}
	return m
}

func (r Rule) verdict(m Measure, use float64) string {
	switch {
	case use <= 0:
		return ""
	case m.Request <= 0:
		return Unset
	case m.Request < r.UnderAt*use:
		return Under
	case m.Request > r.OverAt*use && m.Recommended < m.Request:
		return Over
	}
	return ""
}

func times(n float64) string {
	if k := int(math.Round(n)); k != 1 {
		return strconv.Itoa(k) + " times"
	}
	return "once"
}

// Snapshot is one round's workloads and the cluster's room.
type Snapshot struct {
	At     time.Time `json:"at"`
	Window string    `json:"window"`
	// Lookback is the longer stretch a shrink is checked against.
	Lookback  string     `json:"lookback,omitempty"`
	Workloads []Workload `json:"workloads"`
	// Allocatable is what the schedulable nodes offer pods: cores and bytes.
	Allocatable Capacity `json:"allocatable"`
	// Pools are the schedulable nodes by their taints, each with what it
	// offers and what every pod on it asks for now.
	Pools []Pool `json:"pools,omitempty"`
}

// Capacity is an amount of CPU, in cores, and memory, in bytes.
type Capacity struct {
	CPU    float64 `json:"cpu"`
	Memory float64 `json:"memory"`
}

// The pod-to-owner map of kube-prometheus-stack's recording rules joins a
// pod's series to its workload. Over the window it keeps every pod the
// window saw, so a pod a rollout replaced still counts toward its
// workload.
const (
	owner = `namespace_workload_pod:kube_pod_owner:relabel`
	keys  = `namespace, workload, workload_type, container`
	join  = ` * on (namespace, pod) group_left (workload, workload_type) `
	// cpuUse and memoryUse are each container's use, from the same rules.
	cpuUse    = `node_namespace_pod_container:container_cpu_usage_seconds_total:sum_irate`
	memoryUse = `node_namespace_pod_container:container_memory_working_set_bytes`
)

// Resources is what a pod's containers ask for (kind requests) or may use
// (kind limits) of one resource, over the pods sel picks, one series per
// container. A sidecar, an init container that runs beside the others
// (restartPolicy Always), holds its share for the pod's whole life, so it
// counts; kube-state-metrics reports it under the init container metrics.
// An init container that runs to completion first does not.
func Resources(kind, sel, resource string) string {
	return running(kind, with(sel, `resource="`+resource+`"`))
}

// running is the containers and sidecars of Resources, over a selector.
func running(kind, sel string) string {
	return fmt.Sprintf(`(kube_pod_container_resource_%[1]s{%[2]s} or (kube_pod_init_container_resource_%[1]s{%[2]s} and on (namespace, pod, container) kube_pod_init_container_info{restart_policy="Always"}))`, kind, sel)
}

// sized is every container's size of one resource, startup containers
// included: each container is judged on its own, and PodSize adds them
// up as the scheduler does.
func sized(kind, resource string) string {
	sel := `resource="` + resource + `"`
	return fmt.Sprintf(`(kube_pod_container_resource_%[1]s{%[2]s} or kube_pod_init_container_resource_%[1]s{%[2]s})`, kind, sel)
}

// with joins label matchers.
func with(sel, more string) string {
	if sel == "" {
		return more
	}
	return sel + ", " + more
}

// startup picks the startup containers: init containers that are not
// sidecars. A kube-state-metrics that does not say a restart policy leaves
// the label out, which this reads as one that runs to its end.
const startup = `restart_policy!="Always"`

// PodRequests is each running or pending pod's CPU and memory requests as
// the scheduler counts them, by namespace, pod, node, and resource: the
// larger of its largest startup container alone, and its containers and
// sidecars together. A startup container is weighed alone, since which
// sidecars start before it is not in the metrics.
func PodRequests() string {
	r := `resource=~"cpu|memory"`
	run := `sum by (namespace, pod, node, resource) ` + running("requests", r)
	start := `max by (namespace, pod, node, resource) (kube_pod_init_container_resource_requests{` + r + `} and on (namespace, pod, container) kube_pod_init_container_info{` + startup + `})`
	return `(max by (namespace, pod, node, resource) (label_replace(` + run + `, "part", "run", "", "") or label_replace(` + start + `, "part", "start", "", "")) and on (namespace, pod) (max by (namespace, pod) (kube_pod_status_phase{phase=~"Running|Pending"}) == 1))`
}

// Queries are the round's questions about now: they read each series at
// one instant, so they are always asked whole. A size here is the one the
// running pods have; Parted asks the last one a workload's pods had.
func Queries(window string) map[string]string {
	now := func(kind, resource string) string {
		return `max by (` + keys + `) (` + sized(kind, resource) + join + owner + `)`
	}
	byOwner := func(expr, by string) string {
		return `group by (namespace, workload, workload_type` + by + `) (` + expr + join + owner + `)`
	}
	return map[string]string{
		"cpu_request":    now("requests", "cpu"),
		"memory_request": now("requests", "memory"),
		"cpu_limit":      now("limits", "cpu"),
		"memory_limit":   now("limits", "memory"),
		"pods":           `count by (namespace, workload, workload_type) (` + owner + ` * on (namespace, pod) group_left () (max by (namespace, pod) (kube_pod_status_phase{phase=~"Running|Pending"}) == 1))`,
		"cronjobs":       `group by (namespace, cronjob) (kube_cronjob_info)`,
		// The nodes, their pools, and what every pod on them asks for.
		"node_allocatable":   `max by (node, resource) (kube_node_status_allocatable{resource=~"cpu|memory"})`,
		"node_taints":        `group by (node, key, value, effect) (kube_node_spec_taint{effect=~"NoSchedule|NoExecute"})`,
		"node_unschedulable": `max by (node) (kube_node_spec_unschedulable) == 1`,
		"node_requested":     `sum by (node, resource) (` + PodRequests() + `)`,
		// Where each workload's pods are, finished ones included, and what
		// lets them land: tolerations and node selectors, when
		// kube-state-metrics exports them.
		"placed":         `count by (namespace, workload, workload_type, node) (kube_pod_info{node!=""}` + join + owner + `)`,
		"tolerations":    byOwner(`kube_pod_tolerations`, `, key, operator, value, effect`),
		"node_selectors": `max without (pod, uid, instance, job, endpoint, service, container) (kube_pod_nodeselectors` + join + owner + `)`,
		// The autoscalers whose target is a part of a request.
		"autoscalers": `max by (namespace, horizontalpodautoscaler, metric_name, container, scaletargetref_kind, scaletargetref_name) (kube_horizontalpodautoscaler_spec_target_metric{metric_target_type="utilization"} * on (namespace, horizontalpodautoscaler) group_left (scaletargetref_kind, scaletargetref_name) kube_horizontalpodautoscaler_info)`,
	}
}

// SteadyLife is how long a pod runs before its CPU counts as steady: the
// p95 of a pod that lived only minutes is its startup.
const SteadyLife = time.Hour

// Samples is the question for how many samples of the CPU rule a
// container that ran all of the last hour has, read in the namespace every
// cluster runs: a pod that lived SteadyLife has about that many.
const Samples = `max(count_over_time(` + cpuUse + `{namespace="kube-system"}[1h]))`

// Parted are the round's questions over the window, about the pods (or
// Jobs) of a Scope the window saw, in one part of them. Asked in the whole
// they are the plain questions over the scope; a Prometheus with a query
// cost limit or a timeout may refuse a large scope, and they are asked in
// parts (Part). Every selector of a pod's series takes the part, so a
// pod's use and its owner stay together.
//
// Use is each pod's own over the window, and a workload takes its busiest
// pod's, so a size is one pod's. A workload with no pod running now takes
// its last size from Last. With steady, the samples a pod that lived
// SteadyLife has, CPU's p95 is also read from those pods alone.
func Parted(window string, steady int, s *Scope, p Part) map[string]string {
	pod := p.On(s, "pod")
	owners := owners(s, p, "["+window+"]")
	use := uses(window, steady, pod, owners)
	// sum drops an init container that runs to completion before the
	// others; a sidecar stays. Use needs no such filter: the shaping drops
	// a container with no use or size of its own.
	sum := func(metric string) string {
		return fmt.Sprintf(`sum by (`+keys+`) (((%s) unless on (namespace, pod, container) %s)`+join+`%s)`, metric, series("kube_pod_init_container_info", append([]string{`restart_policy!="Always"`}, pod...)...), owners)
	}
	killed := fmt.Sprintf(`(increase(%[1]s[%[3]s]) > 0 and on (namespace, pod, container) (max_over_time(%[2]s[%[3]s]) == 1))`, series("kube_pod_container_status_restarts_total", pod...), series("kube_pod_container_status_last_terminated_reason", append([]string{`reason="OOMKilled"`}, pod...)...), window)
	q := map[string]string{
		"cpu_p95":      use("quantile_over_time(0.95, ", cpuUse),
		"cpu_peak":     use("max_over_time(", cpuUse),
		"memory_p95":   use("quantile_over_time(0.95, ", memoryUse),
		"memory_peak":  use("max_over_time(", memoryUse),
		"memory_kills": sum(fmt.Sprintf(`increase(%[1]s[%[3]s]) and on (namespace, pod, container) (max_over_time(%[2]s[%[3]s]) == 1)`, series("kube_pod_container_status_restarts_total", pod...), series("kube_pod_container_status_last_terminated_reason", append([]string{`reason="OOMKilled"`}, pod...)...), window)),
		// The largest memory limit a killed pod had; 0 for a pod with none.
		"memory_kill_limit": fmt.Sprintf(`max by (`+keys+`) (((max_over_time(%s[%s]) or %s * 0) and on (namespace, pod, container) %s)`+join+`%s)`, series("kube_pod_container_resource_limits", append([]string{`resource="memory"`}, pod...)...), window, killed, killed, owners),
		"cpu_periods":       sum(fmt.Sprintf(`increase(%s[%s])`, series("container_cpu_cfs_periods_total", append([]string{`container!=""`}, pod...)...), window)),
		"cpu_throttled":     sum(fmt.Sprintf(`increase(%s[%s])`, series("container_cpu_cfs_throttled_periods_total", append([]string{`container!=""`}, pod...)...), window)),
		"job_owners":        fmt.Sprintf(`group by (namespace, job_name, owner_name) (max_over_time(%s[%s]))`, series("kube_job_owner", append([]string{`owner_kind="CronJob"`}, p.On(s, "job_name")...)...), window),
		// The startup containers: init containers that are not sidecars.
		"init": fmt.Sprintf(`group by (`+keys+`) (max_over_time(%s[%s])`+join+`%s)`, series("kube_pod_init_container_info", append([]string{startup}, pod...)...), window, owners),
	}
	if steady > 0 {
		q["cpu_p95_steady"] = use(steadyP95(steady), cpuUse)
	}
	return q
}

// Lookback are the questions over the lookback, a stretch longer than the
// window, for the use a shrink is checked against: CPU at p95, steady too,
// and memory at its peak. They are asked only about the workloads the
// window alone would shrink.
func Lookback(lookback string, steady int, s *Scope, p Part) map[string]string {
	use := uses(lookback, steady, p.On(s, "pod"), owners(s, p, "["+lookback+"]"))
	q := map[string]string{
		"cpu_p95_lookback":     use("quantile_over_time(0.95, ", cpuUse),
		"memory_peak_lookback": use("max_over_time(", memoryUse),
	}
	if steady > 0 {
		q["cpu_p95_steady_lookback"] = use(steadyP95(steady), cpuUse)
	}
	return q
}

// steadyMark stands in a use question's function for the steady p95.
const steadyMark = "steady:"

func steadyP95(steady int) string { return steadyMark + strconv.Itoa(steady) }

// uses builds a use question: fn, such as max_over_time(, applied to each
// pod's series over a range, the busiest pod of each workload taken. The
// steady p95 keeps only the pods with the samples of SteadyLife.
func uses(rng string, steady int, pod []string, owners string) func(fn, metric string) string {
	return func(fn, metric string) string {
		sel := series(metric, pod...)
		if n, ok := strings.CutPrefix(fn, steadyMark); ok {
			return fmt.Sprintf(`max by (`+keys+`) ((quantile_over_time(0.95, %[1]s[%[2]s]) and on (namespace, pod, container) (count_over_time(%[1]s[%[2]s]) >= %[3]s))`+join+`%[4]s)`, sel, rng, n, owners)
		}
		return fmt.Sprintf(`max by (`+keys+`) (%s%s[%s])`+join+`%s)`, fn, sel, rng, owners)
	}
}

// A Slice is a stretch of the window: Span hours that end Ago hours
// before now.
type Slice struct{ Ago, Span int }

// Range is the slice as a range selector's tail: [2h] offset 1h.
func (sl Slice) Range() string {
	r := fmt.Sprintf("[%dh]", sl.Span)
	if sl.Ago > 0 {
		r += fmt.Sprintf(" offset %dh", sl.Ago)
	}
	return r
}

// Slices cut a window of hours into slices, newest first, each twice the
// one before: 1h, 2h, 4h, and so on, the last cut to the window's end. A
// workload whose pods come and go fast is found in the first short slice,
// where its pods are few; a slice that reaches far back is asked only for
// the workloads that ran seldom, whose pods are few over any stretch.
func Slices(hours int) []Slice {
	var out []Slice
	for ago, span := 0, 1; ago < hours; ago, span = ago+span, span*2 {
		out = append(out, Slice{Ago: ago, Span: min(span, hours-ago)})
	}
	return out
}

// Seen is the question for which of a scope's workloads had a pod in a
// slice of the window, in one part of them.
func Seen(sl Slice, s *Scope, p Part) string {
	return `group by (namespace, workload, workload_type) (` + owners(s, p, sl.Range()) + `)`
}

// Last are the questions for the last size a workload with no pod running
// now had: what its containers, startup ones included, asked for
// (requests) and may use (limits), in a
// slice of the window, in one part of a scope. A size comes from the pod
// template, so the newest slice a workload's pods were seen in (Seen)
// holds the size it has now; a workload takes the largest of its pods'
// there.
func Last(sl Slice, s *Scope, p Part) map[string]string {
	pod := p.On(s, "pod")
	rng := sl.Range()
	owners := owners(s, p, rng)
	last := func(kind, resource string) string {
		r := `resource="` + resource + `"`
		return fmt.Sprintf(`max by (`+keys+`) ((last_over_time(%[1]s%[3]s) or last_over_time(%[2]s%[3]s))`+join+`%[4]s)`,
			series("kube_pod_container_resource_"+kind, append([]string{r}, pod...)...),
			series("kube_pod_init_container_resource_"+kind, append([]string{r}, pod...)...),
			rng, owners)
	}
	return map[string]string{
		"cpu_request_last":    last("requests", "cpu"),
		"memory_request_last": last("requests", "memory"),
		"cpu_limit_last":      last("limits", "cpu"),
		"memory_limit_last":   last("limits", "memory"),
	}
}

// RunnerSets is the round's question for the runner sets that ran in the
// window, which a Scope keeps between their runs, in one part of every
// pod. It reads only runners' owners, so a cluster without them answers
// it from nothing.
func RunnerSets(window string, p Part) string {
	sel := append([]string{`workload_type=~"(?i)ephemeralrunner"`}, p.On(nil, "pod")...)
	return fmt.Sprintf(`group by (namespace, workload, workload_type) (max_over_time(%s[%s]))`, series(owner, sel...), window)
}

// owners is the pod-to-owner map over a range for the part's pods, each
// joined to its own workload only (Part.Owners).
func owners(s *Scope, p Part, rng string) string {
	sels := p.Owners(s)
	terms := make([]string, len(sels))
	for i, ms := range sels {
		terms[i] = fmt.Sprintf(`max_over_time(%s%s)`, series(owner, ms...), rng)
	}
	if len(terms) == 1 {
		return terms[0]
	}
	return "(" + strings.Join(terms, " or ") + ")"
}

// series is a metric's selector with the matchers that are not empty.
func series(metric string, matchers ...string) string {
	var ms []string
	for _, m := range matchers {
		if m != "" {
			ms = append(ms, m)
		}
	}
	if len(ms) == 0 {
		return metric
	}
	return metric + "{" + strings.Join(ms, ", ") + "}"
}

// Kinds of owner the shaping names itself.
const (
	CronJob   = "CronJob"
	RunnerSet = "RunnerSet"
	StaticPod = "staticpod"
)

// runner is an Actions Runner Controller runner's name: its runner set's
// and a suffix of its own.
var runner = regexp.MustCompile(`^(.+-runner)-[a-z0-9]+$`)

// BarePod is the kind of a pod no controller owns, such as a CI job's own
// pod.
const BarePod = "barepod"

// owned names the owner a person sizes: a Job's CronJob, a runner's
// runner set. A Job no CronJob owns and a pod no controller owns have
// nothing to size, so ok is false.
func owned(kind, name string, cron map[string]string, namespace string) (string, string, bool) {
	switch strings.ToLower(kind) {
	case BarePod:
		return kind, name, false
	case "job":
		c, ok := cron[namespace+"/"+name]
		return CronJob, c, ok
	case "ephemeralrunner":
		if m := runner.FindStringSubmatch(name); m != nil {
			return RunnerSet, m[1], true
		}
		return RunnerSet, name, true
	}
	return kind, name, true
}

// Shape joins the answers into the workloads that run now and judges each
// container. A runner set is kept while it ran in the window: its runners
// come and go. managed are the namespace patterns the platform sizes.
// An unsized workload keeps its sizes but no use and no verdict, since a
// window question it lacks would judge it on part of its pods; one the
// answers name nowhere is listed with no containers.
func Shape(answers map[string][]promapi.Sample, rule Rule, managed []string, unsized []Unsized) ([]Workload, Room) {
	cron := map[string]string{}
	for _, s := range answers["job_owners"] {
		cron[s.Labels["namespace"]+"/"+s.Labels["job_name"]] = s.Labels["owner_name"]
	}
	cronjobs := map[string]bool{}
	for _, s := range answers["cronjobs"] {
		cronjobs[s.Labels["namespace"]+"/"+s.Labels["cronjob"]] = true
	}
	type key = wkey
	pods := map[key]int{}
	for _, s := range answers["pods"] {
		kind, name, ok := owned(s.Labels["workload_type"], s.Labels["workload"], cron, s.Labels["namespace"])
		if ok {
			pods[key{s.Labels["namespace"], kind, name}] += int(s.Value)
		}
	}
	// A cell keeps a size the running pods have apart from the last one
	// the window saw: the running pods' wins. It keeps the steady p95 and
	// the lookback's use apart until the container is judged.
	type cell struct {
		Measure
		periods                float64
		nowRequest, nowLimit   bool
		lastRequest, lastLimit float64
		steady, lookAll        float64
		lookSteady             float64
		hasSteady, hasLook     bool
		killLimit              float64
		hasKillLimit           bool
	}
	type ctr struct {
		cells [2]cell
		init  bool
	}
	byKey := map[key]map[string]*ctr{}
	for name, samples := range answers {
		for _, s := range samples {
			if s.Labels["workload"] == "" || s.Labels["container"] == "" {
				continue
			}
			kind, wl, ok := owned(s.Labels["workload_type"], s.Labels["workload"], cron, s.Labels["namespace"])
			if !ok {
				continue
			}
			k := key{s.Labels["namespace"], kind, wl}
			cs, ok := byKey[k]
			if !ok {
				cs = map[string]*ctr{}
				byKey[k] = cs
			}
			c, ok := cs[s.Labels["container"]]
			if !ok {
				c = &ctr{}
				cs[s.Labels["container"]] = c
			}
			cpu, mem := &c.cells[0], &c.cells[1]
			// Runs of one owner fold together: the largest size and use,
			// every kill, every throttled period.
			switch name {
			case "init":
				c.init = true
			case "cpu_p95":
				cpu.P95 = math.Max(cpu.P95, s.Value)
			case "cpu_p95_steady":
				cpu.steady, cpu.hasSteady = math.Max(cpu.steady, s.Value), true
			case "cpu_p95_lookback":
				cpu.lookAll, cpu.hasLook = math.Max(cpu.lookAll, s.Value), true
			case "cpu_p95_steady_lookback":
				cpu.lookSteady = math.Max(cpu.lookSteady, s.Value)
			case "cpu_peak":
				cpu.Peak = math.Max(cpu.Peak, s.Value)
			case "cpu_request":
				cpu.Request, cpu.nowRequest = math.Max(cpu.Request, s.Value), true
			case "cpu_limit":
				cpu.Limit, cpu.nowLimit = math.Max(cpu.Limit, s.Value), true
			case "cpu_request_last":
				cpu.lastRequest = math.Max(cpu.lastRequest, s.Value)
			case "cpu_limit_last":
				cpu.lastLimit = math.Max(cpu.lastLimit, s.Value)
			case "cpu_periods":
				cpu.periods += s.Value
			case "cpu_throttled":
				cpu.Throttled += s.Value
			case "memory_p95":
				mem.P95 = math.Max(mem.P95, s.Value)
			case "memory_peak":
				mem.Peak = math.Max(mem.Peak, s.Value)
			case "memory_peak_lookback":
				mem.lookAll, mem.hasLook = math.Max(mem.lookAll, s.Value), true
			case "memory_request":
				mem.Request, mem.nowRequest = math.Max(mem.Request, s.Value), true
			case "memory_limit":
				mem.Limit, mem.nowLimit = math.Max(mem.Limit, s.Value), true
			case "memory_request_last":
				mem.lastRequest = math.Max(mem.lastRequest, s.Value)
			case "memory_limit_last":
				mem.lastLimit = math.Max(mem.lastLimit, s.Value)
			case "memory_kills":
				mem.Kills += s.Value
			case "memory_kill_limit":
				mem.killLimit, mem.hasKillLimit = math.Max(mem.killLimit, s.Value), true
			}
		}
	}
	listed := make([]bool, len(unsized))
	reason := func(k key) string {
		for i, u := range unsized {
			if u.Is(k.ns, k.kind, k.name) {
				listed[i] = true
				return u.Reason
			}
		}
		return ""
	}
	ps, node := pools(answers)
	lands := newLanding(answers, ps, node, cron)
	scalers := autoscalers(answers)
	out := make([]Workload, 0, len(byKey))
	for k, cs := range byKey {
		n := pods[k]
		live := n > 0 || k.kind == RunnerSet || (k.kind == CronJob && cronjobs[k.ns+"/"+k.name])
		if !live {
			continue
		}
		w := Workload{Namespace: k.ns, Workload: k.name, Kind: k.kind, Pods: n, Managed: k.kind == StaticPod || matches(managed, k.ns), Unsized: reason(k), Pools: lands.of(k)}
		w.Autoscalers = append(w.Autoscalers, scalers[wkey{k.ns, strings.ToLower(k.kind), k.name}]...)
		for name, ct := range cs {
			c := &ct.cells
			for i := range c {
				if !c[i].nowRequest {
					c[i].Request = c[i].lastRequest
				}
				if !c[i].nowLimit {
					c[i].Limit = c[i].lastLimit
				}
			}
			if w.Unsized != "" {
				if c[0].Request > 0 || c[0].Limit > 0 || c[1].Request > 0 || c[1].Limit > 0 {
					size := func(m Measure) Measure { return Measure{Request: m.Request, Limit: m.Limit} }
					w.Containers = append(w.Containers, Container{Name: name, Init: ct.init, CPU: size(c[0].Measure), Memory: size(c[1].Measure)})
				}
				continue
			}
			if c[0].P95 == 0 && c[0].Peak == 0 && c[0].Request == 0 && c[1].Peak == 0 && c[1].Request == 0 {
				continue
			}
			cpu := c[0]
			if cpu.periods > 0 {
				cpu.Throttled /= cpu.periods
			} else {
				cpu.Throttled = 0
			}
			// CPU is judged on the pods that ran long enough to be steady,
			// where any did; a workload whose pods all live minutes, such as
			// a CronJob's, is judged on them all.
			if cpu.hasSteady {
				cpu.P95, cpu.Steady = cpu.steady, true
			}
			if cpu.hasLook {
				cpu.Lookback = cpu.lookAll
				if cpu.Steady && cpu.lookSteady > 0 {
					cpu.Lookback = cpu.lookSteady
				}
			}
			mem := c[1]
			if mem.hasLook {
				mem.Lookback = mem.lookAll
			}
			if mem.hasKillLimit {
				v := mem.killLimit
				mem.KillLimit = &v
			}
			w.Containers = append(w.Containers, Container{Name: name, Init: ct.init, CPU: rule.JudgeCPU(cpu.Measure, cpu.periods), Memory: rule.JudgeMemory(mem.Measure)})
		}
		sort.Slice(w.Containers, func(i, j int) bool {
			if w.Containers[i].Init != w.Containers[j].Init {
				return w.Containers[j].Init
			}
			return w.Containers[i].Name < w.Containers[j].Name
		})
		advise(&w)
		out = append(out, w)
	}
	for i, u := range unsized {
		if !listed[i] {
			out = append(out, Workload{Namespace: u.Namespace, Workload: u.Workload, Kind: u.Kind, Managed: u.Kind == StaticPod || matches(managed, u.Namespace), Unsized: u.Reason, Containers: []Container{}})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Workload < out[j].Workload
	})
	return out, room(ps)
}

// matches says a namespace matches one of the patterns, such as aks-*.
func matches(patterns []string, namespace string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, namespace); ok {
			return true
		}
	}
	return false
}

// DefaultLookback is how far back a shrink is checked when K8S_LOOKBACK is
// unset: four weeks, so one quiet week does not shrink what a busy one
// needs.
const DefaultLookback = "28d"

// DefaultManaged are the namespaces the platform sizes when K8S_MANAGED is
// unset: the cluster's own and a managed cluster's add-ons.
const DefaultManaged = "kube-system,aks-*"

// Collector is the kubernetes collector.
type Collector struct {
	prom     *promapi.Client
	window   string
	hours    int
	lookback string
	lookHrs  int
	interval time.Duration
	rule     Rule
	managed  []string
	log      *slog.Logger
	inst     *collect.Instruments
	latest   atomic.Pointer[Snapshot]
	// plans are the parts each window query needed in the last round.
	plans map[string][]Part
}

// FromEnv builds the collector, or nil when PROMETHEUS_URL is unset.
func FromEnv(log *slog.Logger, inst *collect.Instruments) (*Collector, error) {
	base := os.Getenv("PROMETHEUS_URL")
	if base == "" {
		return nil, nil
	}
	rule := DefaultRule
	if v := os.Getenv("K8S_HEADROOM"); v != "" {
		h, err := strconv.ParseFloat(v, 64)
		if err != nil || h < 0 {
			return nil, errors.New("K8S_HEADROOM must be a fraction such as 0.3")
		}
		rule.Headroom = h
	}
	window := os.Getenv("K8S_WINDOW")
	if window == "" {
		window = "7d"
	}
	hours, err := collect.WindowHours(window)
	if err != nil {
		return nil, fmt.Errorf("K8S_WINDOW: %w", err)
	}
	lookback := os.Getenv("K8S_LOOKBACK")
	if lookback == "" {
		lookback = DefaultLookback
	}
	lookHrs, err := collect.WindowHours(lookback)
	if err != nil {
		return nil, fmt.Errorf("K8S_LOOKBACK: %w", err)
	}
	list := os.Getenv("K8S_MANAGED")
	if list == "" {
		list = DefaultManaged
	}
	var managed []string
	for _, p := range strings.Split(list, ",") {
		if p = strings.TrimSpace(p); p != "" {
			if _, err := path.Match(p, ""); err != nil {
				return nil, fmt.Errorf("K8S_MANAGED pattern %q: %w", p, err)
			}
			managed = append(managed, p)
		}
	}
	prom, err := azure.Prometheus(base)
	if err != nil {
		return nil, err
	}
	c := &Collector{
		prom:     prom,
		window:   window,
		hours:    hours,
		lookback: lookback,
		lookHrs:  lookHrs,
		interval: collect.Interval(os.Getenv("K8S_INTERVAL"), 15*time.Minute),
		rule:     rule,
		managed:  managed,
		log:      log,
		inst:     inst,
	}
	return c, c.register()
}

func (c *Collector) Name() string { return "kubernetes" }

// Interval is how often a round runs when the last one worked.
func (c *Collector) Interval() time.Duration { return c.interval }

// Latest is the last round's workloads, or nil before the first.
func (c *Collector) Latest() *Snapshot { return c.latest.Load() }

func (c *Collector) Run(ctx context.Context, done func(ok bool)) error {
	return collect.Every(ctx, c.Name(), c.interval, c.log, done, c.round)
}

// Round reads every query once and keeps the result. The questions about
// now name the workloads that run now; the window questions read only
// their pods (ScopeOf), each in the parts the last round needed for it. A
// workload with no pod running now takes its last size from the newest
// slice of the window its pods were seen in. A workload the Prometheus
// refuses even in the smallest part is left unsized, and the rest are
// sized without it.
func (c *Collector) round(ctx context.Context) error {
	answers := map[string][]promapi.Sample{}
	for name, expr := range Queries(c.window) {
		samples, err := c.prom.Query(ctx, expr)
		if err != nil {
			c.inst.Upstream(ctx, "prometheus", collect.Failed)
			return fmt.Errorf("%s: %w", name, err)
		}
		c.inst.Upstream(ctx, "prometheus", collect.OK)
		answers[name] = samples
	}
	if c.plans == nil {
		c.plans = map[string][]Part{}
	}
	// refused are the workloads a question was refused for in its
	// smallest part, with the questions, in the order they were refused.
	var refused []Member
	why := map[Member][]string{}
	ask := func(name string, scope *Scope, expr func(Part) string) ([]promapi.Sample, error) {
		plan := c.plans[name]
		if plan == nil {
			plan = []Part{Whole}
		}
		samples, plan, skipped, err := Ask(ctx, scope, func(ctx context.Context, p Part) ([]promapi.Sample, error) {
			samples, err := c.prom.Query(ctx, expr(p))
			switch {
			case err == nil:
				c.inst.Upstream(ctx, "prometheus", collect.OK)
			case promapi.TooLarge(err):
				c.inst.Upstream(ctx, "prometheus", collect.Refused)
				attrs := []any{"query", name, "part", p.String(), "error", err.Error()}
				if scope != nil {
					attrs = append(attrs, workloadsAttr(scope.Members(p))...)
				}
				c.log.InfoContext(ctx, "query part refused", attrs...)
			default:
				c.inst.Upstream(ctx, "prometheus", collect.Failed)
			}
			return samples, err
		}, plan)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		base, _, _ := strings.Cut(name, Sliced)
		for _, p := range skipped {
			for _, m := range scope.Members(p) {
				c.log.WarnContext(ctx, "workload not sized", "workload", m.String(), "kind", m.Kind, "query", name, "part", p.String(),
					"reason", "the Prometheus refused the query even for this workload's pods alone, split as far as a part may split")
				if why[m] == nil {
					refused = append(refused, m)
				}
				if !slices.Contains(why[m], base) {
					why[m] = append(why[m], base)
				}
			}
		}
		if len(plan) != len(c.plans[name]) && len(plan) > 1 {
			c.log.InfoContext(ctx, "query asked in parts", "query", name, "parts", len(plan))
		}
		c.plans[name] = plan
		return samples, nil
	}
	// The samples a pod that lived SteadyLife has; none read, CPU is
	// judged on every pod.
	steady := 0
	samples, err := c.prom.Query(ctx, Samples)
	if err != nil {
		c.inst.Upstream(ctx, "prometheus", collect.Failed)
		return fmt.Errorf("samples: %w", err)
	}
	c.inst.Upstream(ctx, "prometheus", collect.OK)
	if len(samples) > 0 {
		steady = int(math.Round(samples[0].Value * SteadyLife.Hours()))
	}
	if steady == 0 {
		c.log.WarnContext(ctx, "cpu judged on every pod", "reason", "the Prometheus has no CPU samples in kube-system over the last hour to tell a steady pod by")
	}
	if answers["runner_sets"], err = ask("runner_sets", nil, func(p Part) string { return RunnerSets(c.window, p) }); err != nil {
		return err
	}
	scope := ScopeOf(answers)
	c.log.InfoContext(ctx, "window scope", "workloads", scope.Len())
	if scope.Len() > 0 {
		for name := range Parted(c.window, steady, scope, Whole) {
			if answers[name], err = ask(name, scope, func(p Part) string { return Parted(c.window, steady, scope, p)[name] }); err != nil {
				return err
			}
		}
		// The running pods have every size of a workload that runs now.
		_, idle := scope.Divide(answers["pods"])
		for i, sl := range Slices(c.hours) {
			idle = idle.Without(refused)
			if idle.Len() == 0 {
				break
			}
			at := Sliced + strconv.Itoa(i)
			seen, err := ask("seen"+at, idle, func(p Part) string { return Seen(sl, idle, p) })
			if err != nil {
				return err
			}
			var found *Scope
			found, idle = idle.Divide(seen)
			found = found.Without(refused)
			if found.Len() == 0 {
				continue
			}
			for name := range Last(sl, found, Whole) {
				samples, err := ask(name+at, found, func(p Part) string { return Last(sl, found, p)[name] })
				if err != nil {
					return err
				}
				answers[name] = append(answers[name], samples...)
			}
		}
	}
	shape := func() ([]Workload, Room, []Unsized) {
		unsized := make([]Unsized, len(refused))
		for i, m := range refused {
			unsized[i] = Unsized{Member: m, Reason: "the Prometheus refused " + strings.Join(why[m], ", ") + " even for its pods alone"}
		}
		w, r := Shape(answers, c.rule, c.managed, unsized)
		return w, r, unsized
	}
	workloads, room, unsized := shape()
	// A shrink the window advises is checked against the lookback: the
	// workloads it would shrink are read again over it, and judged again.
	if c.lookHrs > c.hours {
		if shrink := scope.Only(Shrinking(workloads)).Without(refused); shrink.Len() > 0 {
			for name := range Lookback(c.lookback, steady, shrink, Whole) {
				if answers[name], err = ask(name, shrink, func(p Part) string { return Lookback(c.lookback, steady, shrink, p)[name] }); err != nil {
					return err
				}
			}
			workloads, room, unsized = shape()
		}
	}
	if len(workloads) == 0 {
		return fmt.Errorf("no workload has requests or use; the Prometheus lacks the Kubernetes recording rules (%s)", owner)
	}
	snap := &Snapshot{At: time.Now().UTC(), Window: c.window, Workloads: workloads, Allocatable: room.Allocatable, Pools: room.Pools}
	if c.lookHrs > c.hours {
		snap.Lookback = c.lookback
	}
	c.latest.Store(snap)
	c.log.InfoContext(ctx, "workloads measured", "workloads", len(snap.Workloads), "unsized", len(unsized), "window", c.window, "steady_samples", steady, "pools", len(room.Pools))
	return nil
}

// Shrinking are the sized workloads with a container resource the advice
// would shrink.
func Shrinking(ws []Workload) []Member {
	var out []Member
	for _, w := range ws {
		if w.Unsized != "" {
			continue
		}
		for _, c := range w.Containers {
			if c.CPU.Verdict == Over || c.Memory.Verdict == Over {
				out = append(out, Member{Namespace: w.Namespace, Workload: w.Workload, Kind: w.Kind})
				break
			}
		}
	}
	return out
}

// Sliced is the separator between a question's name and its slice of the
// window in a plan's name: memory_request_last/0 is the newest slice.
const Sliced = "/"

// shownMembers is how many workloads a log line names before it counts
// the rest.
const shownMembers = 8

// workloadsAttr names the workloads of a part in a log line: all of them
// when few, else the first few and how many.
func workloadsAttr(ms []Member) []any {
	names := make([]string, 0, min(len(ms), shownMembers))
	for _, m := range ms[:min(len(ms), shownMembers)] {
		names = append(names, m.String())
	}
	return []any{"workloads", names, "workload_count", len(ms)}
}

// Ask asks a question in each part of plan, and asks a part Prometheus
// refuses as too large or cannot answer in time again in its Split, until
// it cannot split. A part with none of the scope's workloads is not
// asked. It returns every part's samples, which Shape merges, the parts
// that answered or were skipped, the plan for the next round, and the
// parts skipped.
//
// A part refused when it can split no further skips its workloads: the
// rest of their pods' parts are not asked, and the plan keeps the part
// their pods' split started from, so the next round tries them whole
// again and asks at most one branch down. A skip fails the question only
// with no scope to name its workloads by. A plan only grows otherwise: a
// cluster that churns less asks a few more small queries than it needs.
func Ask(ctx context.Context, scope *Scope, ask func(context.Context, Part) ([]promapi.Sample, error), plan []Part) (samples []promapi.Sample, done, skipped []Part, err error) {
	todo := append([]Part(nil), plan...)
	for len(todo) > 0 {
		p := todo[0]
		todo = todo[1:]
		if p.Empty(scope) {
			done = append(done, p)
			continue
		}
		got, err := ask(ctx, p)
		if err != nil {
			refused := promapi.TooLarge(err) && ctx.Err() == nil
			if refused {
				if parts := p.Split(scope); parts != nil {
					todo = append(parts, todo...)
					continue
				}
			}
			if refused && scope != nil {
				root := Part{Level: p.Level, Index: p.Index}
				within := func(q Part) bool { return q.Level == root.Level && q.Index == root.Index }
				todo = slices.DeleteFunc(todo, within)
				done = append(slices.DeleteFunc(done, within), root)
				skipped = append(skipped, root)
				continue
			}
			return nil, nil, nil, fmt.Errorf("part %s: %w", p, err)
		}
		samples = append(samples, got...)
		done = append(done, p)
	}
	return samples, done, skipped, nil
}

// register exports the last round as gauges, read at each export, by
// namespace, workload, and container.
func (c *Collector) register() error {
	m := collect.Meter()
	// A use gauge reads the window; an unsized workload has no reading of
	// it, so it exports none.
	type gauge struct {
		name, unit, desc string
		use              bool
		read             func(Container) float64
	}
	gauges := []gauge{
		{"tally.k8s.cpu.request_cores", "{core}", "CPU one of the workload's pods requests for the container, in cores.", false, func(c Container) float64 { return c.CPU.Request }},
		{"tally.k8s.cpu.p95_cores", "{core}", "CPU the container used at the 95th percentile over the window, in its busiest pod of those that ran an hour or more (of every pod where none did), in cores.", true, func(c Container) float64 { return c.CPU.P95 }},
		{"tally.k8s.cpu.limit_cores", "{core}", "CPU limit on the container, in cores.", false, func(c Container) float64 { return c.CPU.Limit }},
		{"tally.k8s.memory.request_bytes", "By", "Memory one of the workload's pods requests for the container.", false, func(c Container) float64 { return c.Memory.Request }},
		{"tally.k8s.memory.p95_bytes", "By", "Memory the container held at the 95th percentile over the window, in its busiest pod.", true, func(c Container) float64 { return c.Memory.P95 }},
		{"tally.k8s.memory.peak_bytes", "By", "The most memory the container held over the window, in its busiest pod.", true, func(c Container) float64 { return c.Memory.Peak }},
		{"tally.k8s.memory.limit_bytes", "By", "Memory limit on the container.", false, func(c Container) float64 { return c.Memory.Limit }},
	}
	instruments := make([]metric.Float64ObservableGauge, len(gauges))
	observables := make([]metric.Observable, 0, len(gauges)+1)
	for i, g := range gauges {
		inst, err := m.Float64ObservableGauge(g.name, metric.WithUnit(g.unit), metric.WithDescription(g.desc))
		if err != nil {
			return err
		}
		instruments[i] = inst
		observables = append(observables, inst)
	}
	rec, err := m.Int64ObservableGauge("tally.k8s.recommendation", metric.WithDescription("1 for a container resource that does not fit, by kind: risk (killed for memory, near its memory limit, or held back by its CPU limit), under (request under 0.8x its use), unset (no request), or over (request over 2x its use). Use is CPU at p95 and memory at its peak. Workloads the platform sizes are left out."))
	if err != nil {
		return err
	}
	unsized, err := m.Int64ObservableGauge("tally.k8s.unsized", metric.WithDescription("1 for a workload the last round could not size: the Prometheus refused a window query even for its pods alone. Its sizes are still exported; its use and verdicts are not."))
	if err != nil {
		return err
	}
	observables = append(observables, rec, unsized)
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		snap := c.latest.Load()
		if snap == nil {
			return nil
		}
		for _, w := range snap.Workloads {
			if w.Unsized != "" {
				o.ObserveInt64(unsized, 1, metric.WithAttributes(attribute.String("namespace", w.Namespace), attribute.String("workload", w.Workload)))
			}
			for _, ct := range w.Containers {
				who := []attribute.KeyValue{attribute.String("namespace", w.Namespace), attribute.String("workload", w.Workload), attribute.String("container", ct.Name)}
				for i, g := range gauges {
					if g.use && w.Unsized != "" {
						continue
					}
					o.ObserveFloat64(instruments[i], g.read(ct), metric.WithAttributes(who...))
				}
				if w.Managed {
					continue
				}
				for _, r := range []struct {
					name string
					m    Measure
				}{{"cpu", ct.CPU}, {"memory", ct.Memory}} {
					if r.m.Verdict != "" {
						o.ObserveInt64(rec, 1, metric.WithAttributes(append(who, attribute.String("kind", r.m.Verdict), attribute.String("resource", r.name))...))
					}
				}
			}
		}
		return nil
	}, observables...)
	return err
}
