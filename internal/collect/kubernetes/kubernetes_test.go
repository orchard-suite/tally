package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

const mi = 1 << 20

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func answers(t *testing.T) map[string][]promapi.Sample {
	t.Helper()
	raw, err := os.ReadFile("testdata/answers.json")
	if err != nil {
		t.Fatal(err)
	}
	var in map[string][]promapi.Sample
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestSizeRoundsUpToWhatAPersonWrites(t *testing.T) {
	cases := []struct{ v, floor, step, want float64 }{
		{0.0009, CPUFloor, CPUStep, 0.01},
		{0.065, CPUFloor, CPUStep, 0.065},
		{0.0651, CPUFloor, CPUStep, 0.07},
		{1, MemoryFloor, MemoryStep, MemoryFloor},
		{130 * mi, MemoryFloor, MemoryStep, 144 * mi},
		{144 * mi, MemoryFloor, MemoryStep, 144 * mi},
	}
	for _, c := range cases {
		if got := Size(c.v, c.floor, c.step); !near(got, c.want) {
			t.Errorf("Size(%v) = %v, want %v", c.v, got, c.want)
		}
	}
}

func TestCPUIsSizedToItsP95(t *testing.T) {
	r := DefaultRule
	cases := []struct {
		request, p95 float64
		verdict      string
		recommended  float64
	}{
		{0.5, 0.05, Over, 0.065},
		{0.1, 0.5, Under, 0.65},
		{0, 0.2, Unset, 0.26},
		{1, 1, "", 1.3},
		{2.1, 1, Over, 1.3},
		{0.79, 1, Under, 1.3},
		{0.25, 0, "", 0},
		// Over twice its use, but the floor is no smaller: nothing to free.
		{0.01, 0.001, "", 0.01},
	}
	for _, c := range cases {
		m := r.JudgeCPU(Measure{Request: c.request, P95: c.p95}, 0)
		if m.Verdict != c.verdict || !near(m.Recommended, c.recommended) {
			t.Errorf("request %v p95 %v: %q %v, want %q %v", c.request, c.p95, m.Verdict, m.Recommended, c.verdict, c.recommended)
		}
	}
}

// Memory past its limit is a kill, so it is sized to its peak: a p95 far
// below the peak must not shrink the request under it.
func TestMemoryIsSizedToItsPeak(t *testing.T) {
	m := DefaultRule.JudgeMemory(Measure{Request: 1792 * mi, P95: 63 * mi, Peak: 4500 * mi})
	if m.Verdict != Under || m.Recommended < 4500*mi {
		t.Fatalf("a peak over the request is under, never over: %+v", m)
	}
	m = DefaultRule.JudgeMemory(Measure{Request: 512 * mi, P95: 90 * mi, Peak: 100 * mi})
	if m.Verdict != Over || m.Recommended != 144*mi {
		t.Fatalf("%+v", m)
	}
}

// An advised request over the limit raises the limit with it.
func TestAdviceStaysWithinTheLimit(t *testing.T) {
	c := DefaultRule.JudgeCPU(Measure{Request: 0.05, Limit: 1, P95: 1.36}, 0)
	if c.Verdict != Under || !near(c.Recommended, 1.77) || !near(c.RecommendedLimit, 2.655) {
		t.Errorf("cpu %+v", c)
	}
	// A peak of 400 MiB fits under its 512 MiB limit, but the advised
	// 528 MiB request does not.
	m := DefaultRule.JudgeMemory(Measure{Request: 128 * mi, Limit: 512 * mi, Peak: 400 * mi})
	if m.Verdict != Under || m.Recommended != 528*mi || m.RecommendedLimit != 800*mi {
		t.Errorf("memory %+v", m)
	}
	if m := DefaultRule.JudgeMemory(Measure{Request: 512 * mi, Limit: 1024 * mi, Peak: 100 * mi}); m.RecommendedLimit != 0 {
		t.Errorf("a request under its limit keeps the limit: %+v", m)
	}
}

func TestTroubleIsARisk(t *testing.T) {
	r := DefaultRule
	m := r.JudgeMemory(Measure{Request: 128 * mi, Limit: 512 * mi, Peak: 300 * mi, Kills: 149.3})
	if m.Verdict != Risk || m.Reason != "killed for memory 149 times in the window" || m.RecommendedLimit != 768*mi {
		t.Errorf("killed: %+v", m)
	}
	m = r.JudgeMemory(Measure{Request: 128 * mi, Limit: 256 * mi, Peak: 240 * mi})
	if m.Verdict != Risk || !strings.Contains(m.Reason, "94% of its limit") {
		t.Errorf("near the limit: %+v", m)
	}
	// A risk never shrinks the request.
	m = r.JudgeMemory(Measure{Request: 1024 * mi, Limit: 1024 * mi, Peak: 100 * mi, Kills: 1})
	if m.Verdict != Risk || m.Recommended != 1024*mi || m.Reason != "killed for memory once in the window" {
		t.Errorf("risk keeps the request: %+v", m)
	}
	c := r.JudgeCPU(Measure{Request: 0.05, Limit: 0.5, P95: 0.04, Peak: 0.5, Throttled: 0.6}, 10000)
	if c.Verdict != Risk || c.RecommendedLimit != 0.75 || c.Recommended != 0.055 {
		t.Errorf("throttled: %+v", c)
	}
	// A container that barely ran is not throttled.
	if c := r.JudgeCPU(Measure{Request: 0.05, Limit: 0.5, P95: 0.04, Throttled: 0.9}, 100); c.Verdict == Risk {
		t.Errorf("few periods: %+v", c)
	}
}

func TestShapeKeepsTheWorkloadsThatRunNow(t *testing.T) {
	got, room := Shape(answers(t), DefaultRule, []string{"kube-system"}, nil)
	if room.Allocatable.CPU != 16 || room.Allocatable.Memory != 64*1024*mi {
		t.Errorf("allocatable %+v", room)
	}
	by := map[string]Workload{}
	var names []string
	for _, w := range got {
		by[w.Namespace+"/"+w.Workload] = w
		names = append(names, w.Namespace+"/"+w.Workload)
	}
	want := []string{"batch/nightly", "ci/repo-a-runner", "idle/nothing", "kube-system/coredns", "kube-system/kube-proxy-node1", "web/api", "web/portal"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("workloads %v, want %v (a gone deployment, a retired CronJob's run, and a one-off Job are left out)", names, want)
	}

	portal := by["web/portal"]
	if portal.Pods != 2 || len(portal.Containers) != 1 {
		t.Fatalf("portal %+v", portal)
	}
	app := portal.Containers[0]
	if app.Name != "app" || app.CPU.Verdict != Over || app.Memory.Verdict != Over || app.Memory.Recommended != 144*mi {
		t.Errorf("portal app %+v", app)
	}
	if cpu, mem := portal.Requests(); !near(cpu, 1) || mem != 1024*mi {
		t.Errorf("portal requests %v %v", cpu, mem)
	}

	api := by["web/api"].Containers[0]
	if api.Memory.Verdict != Risk || api.Memory.Kills != 3 || api.CPU.Verdict != Risk || !near(api.CPU.Throttled, 0.5) {
		t.Errorf("api %+v", api)
	}

	nightly := by["batch/nightly"]
	if nightly.Kind != CronJob || nightly.Pods != 0 || nightly.Containers[0].CPU.Verdict != Unset {
		t.Errorf("a CronJob's runs fold into it: %+v", nightly)
	}

	runner := by["ci/repo-a-runner"]
	if runner.Kind != RunnerSet || runner.Pods != 1 || len(runner.Containers) != 1 {
		t.Fatalf("runners fold into their set, and an init container with nothing measured is dropped: %+v", runner)
	}
	if r := runner.Containers[0]; r.CPU.P95 != 1.2 || r.CPU.Peak != 2.5 || r.Memory.Peak != 700*mi || r.Memory.Verdict != Unset {
		t.Errorf("the set takes its busiest run: %+v", r)
	}

	if !by["kube-system/kube-proxy-node1"].Managed || !by["kube-system/coredns"].Managed || portal.Managed {
		t.Errorf("managed: static pods and the patterns' namespaces")
	}
	if c := by["idle/nothing"].Containers[0]; c.CPU.Verdict != "" || c.Memory.Verdict != "" {
		t.Errorf("a container that used nothing gets no verdict: %+v", c)
	}
}

func TestRankPutsRiskFirst(t *testing.T) {
	if !(Rank(Risk) < Rank(Under) && Rank(Under) < Rank(Unset) && Rank(Unset) < Rank(Over) && Rank(Over) < Rank("")) {
		t.Fatal("rank order")
	}
}

func TestQueriesTakeTheBusiestPodOfEachWorkload(t *testing.T) {
	q := Parted("7d", 0, nil, Whole)
	want := `max by (namespace, workload, workload_type, container) (quantile_over_time(0.95, node_namespace_pod_container:container_cpu_usage_seconds_total:sum_irate[7d]) * on (namespace, pod) group_left (workload, workload_type) max_over_time(namespace_workload_pod:kube_pod_owner:relabel[7d]))`
	if q["cpu_p95"] != want {
		t.Errorf("cpu_p95 =\n%s\nwant\n%s", q["cpu_p95"], want)
	}
	// A pod a rollout replaced still counts its kills toward its workload.
	if !strings.Contains(q["memory_kills"], `max_over_time(namespace_workload_pod:kube_pod_owner:relabel[7d])`) {
		t.Errorf("memory_kills joins the window's owners: %s", q["memory_kills"])
	}
	// The last size is its own question, apart from now's and the window's,
	// asked over a slice of the window.
	last := Last(Slice{Ago: 3, Span: 4}, nil, Whole)
	if !strings.Contains(last["memory_request_last"], `last_over_time(kube_pod_container_resource_requests{resource="memory"}[4h] offset 3h)`) {
		t.Errorf("memory_request_last: %s", last["memory_request_last"])
	}
	for name := range last {
		if _, ok := q[name]; ok {
			t.Errorf("%s is asked over the whole window", name)
		}
	}
	now := Queries("7d")
	if want := `max by (namespace, workload, workload_type, container) ((kube_pod_container_resource_requests{resource="memory"} or kube_pod_init_container_resource_requests{resource="memory"}) * on (namespace, pod) group_left (workload, workload_type) namespace_workload_pod:kube_pod_owner:relabel)`; now["memory_request"] != want {
		t.Errorf("memory_request =\n%s\nwant\n%s", now["memory_request"], want)
	}
	// Questions about now read one instant: none has a range, so none is
	// ever too large to ask whole.
	for name, expr := range now {
		if strings.Contains(expr, "[") && !strings.Contains(expr, "~") {
			t.Errorf("%s reads a range: %s", name, expr)
		}
	}
	for name := range now {
		if _, ok := q[name]; ok {
			t.Errorf("%s is asked both whole and in parts", name)
		}
	}
}

// In a part, every selector of a pod's series takes the part, so a pod's
// use and its owner stay together; a Job's owner takes it by its name.
func TestAPartPicksEverySeriesOfItsPods(t *testing.T) {
	scope := ScopeOf(answers(t))
	p := Whole.Split(nil)[1]
	for _, s := range []*Scope{nil, scope} {
		partPicksEverySeries(t, s, p)
	}
	for _, q := range Whole.Split(scope) {
		if !q.Empty(scope) {
			partPicksEverySeries(t, scope, q)
		}
	}
}

func partPicksEverySeries(t *testing.T, s *Scope, p Part) {
	t.Helper()
	m := strings.Join(p.On(s, "pod"), ", ")
	var owned []string
	for _, ms := range p.Owners(s) {
		owned = append(owned, strings.Join(ms, ", "))
	}
	window := regexp.MustCompile(`(` + selectorRe.String() + `|[a-zA-Z_:]+)\[7d\]`)
	infos := regexp.MustCompile(`kube_pod_init_container_info` + selectorRe.String()[len(`([a-zA-Z_:][a-zA-Z0-9_:]*)`):])
	for name, expr := range Parted("7d", 60, s, p) {
		uses := window.FindAllStringSubmatch(expr, -1)
		if len(uses) == 0 {
			t.Errorf("%s reads no window: %s", name, expr)
		}
		label := m
		if name == "job_owners" {
			label = strings.Join(p.On(s, "job_name"), ", ")
		}
		for _, u := range uses {
			if u[2] == owner {
				// The owner map takes the part by its pods and their owners.
				found := false
				for _, o := range owned {
					found = found || u[3] == o
				}
				if !found {
					t.Errorf("%s: %s is none of the part's owners %v", name, u[0], owned)
				}
				continue
			}
			if !strings.Contains(u[3], label) {
				t.Errorf("%s: %s lacks %s", name, u[0], label)
			}
		}
		for _, info := range infos.FindAllString(expr, -1) {
			if !strings.Contains(info, m) {
				t.Errorf("%s: %s lacks %s", name, info, m)
			}
		}
	}
}

// Every name, of any length or character, falls in exactly one part of a
// split, at every depth.
func TestPartsCoverEveryNameOnce(t *testing.T) {
	names := []string{"a", "z", "0", "ab", "a-", "a.b", "-", "web-7d9f8c6b5-x2k4q", "runner-abc123-project-42-concurrent-0-zz9xk", "postgres-0", "postgres-1", "kube-proxy-node1", "nightly-29900000-8hq7m", "UPPER", "x_y"}
	for c := 0; c < 200; c++ {
		const gen = "bcdfghjklmnpqrstvwxz2456789"
		var b strings.Builder
		b.WriteString("job-")
		for i := 0; i < 5; i++ {
			b.WriteByte(gen[(c*7+i*13+c*i)%len(gen)])
		}
		names = append(names, b.String())
	}
	leaves := []Part{Whole}
	for depth := 1; depth <= 3; depth++ {
		var next []Part
		for _, p := range leaves {
			next = append(next, p.Split(nil)...)
		}
		leaves = next
		if len(leaves) != pow(Fanout, depth) {
			t.Fatalf("depth %d: %d parts", depth, len(leaves))
		}
		res := make([]*regexp.Regexp, len(leaves))
		for i, p := range leaves {
			if p.Depth() != depth {
				t.Fatalf("part %s has depth %d, want %d", p, p.Depth(), depth)
			}
			res[i] = regexp.MustCompile(`^(?:` + p.Regexp() + `)$`)
		}
		counts := make([]int, len(leaves))
		for _, n := range names {
			hit := 0
			for i, re := range res {
				if re.MatchString(n) {
					hit++
					counts[i]++
				}
			}
			if hit != 1 {
				t.Errorf("depth %d: %q is in %d parts", depth, n, hit)
			}
		}
		if depth == 1 {
			for i, n := range counts {
				if n < 30 {
					t.Errorf("part %s holds %d of %d names; generated names should spread", leaves[i], n, len(names))
				}
			}
		}
	}
	if len(Whole.On(nil, "pod")) != 0 || Whole.String() != "whole" {
		t.Error("the whole picks nothing")
	}
}

func costRefusal() error {
	return &promapi.Error{Path: "/api/v1/query", Status: 429, Text: "429 Too Many Requests", Message: "Request failed because Query cost=172153 exceeds max limit=15000"}
}

// A refused part is asked again in its split, and the parts that answered
// are the next round's plan, so it asks nothing refused again.
func TestAskSplitsARefusedPartAndKeepsThePlan(t *testing.T) {
	var asked, refused int
	ask := func(_ context.Context, p Part) ([]promapi.Sample, error) {
		asked++
		if p.Depth() < 2 {
			refused++
			return nil, costRefusal()
		}
		return []promapi.Sample{{Labels: map[string]string{"part": p.String()}, Value: 1}}, nil
	}
	samples, plan, _, err := Ask(context.Background(), nil, ask, []Part{Whole})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != Fanout*Fanout || len(samples) != Fanout*Fanout || refused != 1+Fanout {
		t.Fatalf("plan %d, samples %d, refused %d", len(plan), len(samples), refused)
	}
	asked, refused = 0, 0
	if _, again, _, err := Ask(context.Background(), nil, ask, plan); err != nil || refused != 0 || asked != len(plan) || len(again) != len(plan) {
		t.Fatalf("the kept plan: asked %d, refused %d, err %v", asked, refused, err)
	}
	// Any other failure fails the round, and so does a part too deep to
	// split with no scope to name its workloads by.
	if _, _, _, err := Ask(context.Background(), nil, func(context.Context, Part) ([]promapi.Sample, error) {
		return nil, &promapi.Error{Status: 429, Message: "Too many requests"}
	}, []Part{Whole}); err == nil {
		t.Error("a rate limit is no reason to split")
	}
	asked = 0
	if _, _, _, err := Ask(context.Background(), nil, func(context.Context, Part) ([]promapi.Sample, error) {
		asked++
		return nil, costRefusal()
	}, []Part{Whole}); err == nil || !promapi.TooLarge(err) || asked > 1+Fanout*MaxDepth {
		t.Errorf("past MaxDepth: asked %d, err %v", asked, err)
	}
}

// The parts' answers merge as the whole's would: a workload takes its
// busiest pod's use and size in any part, adds its periods across parts,
// and a size its running pods have wins over a larger last one.
func TestShapeMergesTheParts(t *testing.T) {
	w := func(ns, wl, kind, ct string, v float64) promapi.Sample {
		return promapi.Sample{Labels: map[string]string{"namespace": ns, "workload": wl, "workload_type": kind, "container": ct}, Value: v}
	}
	answers := map[string][]promapi.Sample{
		"pods": {{Labels: map[string]string{"namespace": "web", "workload": "shop", "workload_type": "deployment"}, Value: 1}},
		// Two parts, each with one run of a runner set and the shop.
		"cpu_p95":       {w("ci", "repo-a-runner-b4k7q", "EphemeralRunner", "runner", 0.4), w("web", "shop", "deployment", "app", 0.2), w("ci", "repo-a-runner-x9z2m", "EphemeralRunner", "runner", 1.1), w("web", "shop", "deployment", "app", 0.3)},
		"memory_peak":   {w("ci", "repo-a-runner-b4k7q", "EphemeralRunner", "runner", 900*mi), w("ci", "repo-a-runner-x9z2m", "EphemeralRunner", "runner", 300*mi)},
		"cpu_periods":   {w("web", "shop", "deployment", "app", 600), w("web", "shop", "deployment", "app", 400)},
		"cpu_throttled": {w("web", "shop", "deployment", "app", 300), w("web", "shop", "deployment", "app", 200)},
		// The shop runs at 0.25 now; an old pod asked for 1.
		"cpu_request":      {w("web", "shop", "deployment", "app", 0.25)},
		"cpu_request_last": {w("web", "shop", "deployment", "app", 1), w("web", "shop", "deployment", "app", 0.25), w("ci", "repo-a-runner-b4k7q", "EphemeralRunner", "runner", 2), w("ci", "repo-a-runner-x9z2m", "EphemeralRunner", "runner", 3)},
		"cpu_limit_last":   {w("web", "shop", "deployment", "app", 2)},
	}
	got, _ := Shape(answers, DefaultRule, nil, nil)
	by := map[string]Container{}
	for _, wl := range got {
		by[wl.Workload] = wl.Containers[0]
	}
	if r := by["repo-a-runner"]; r.CPU.P95 != 1.1 || r.Memory.Peak != 900*mi || r.CPU.Request != 3 {
		t.Errorf("runner set: %+v", r)
	}
	shop := by["shop"]
	if shop.CPU.P95 != 0.3 || shop.CPU.Request != 0.25 || !near(shop.CPU.Throttled, 0.5) {
		t.Errorf("shop: %+v", shop)
	}
	if shop.CPU.Limit != 2 {
		t.Errorf("a size with none now takes the last one: %+v", shop.CPU)
	}
}

// A sidecar's requests are under the init container metrics and hold for
// the pod's life, so they count; an init container that finishes first
// does not.
func TestResourcesCountSidecars(t *testing.T) {
	q := Resources("requests", `namespace="ci"`, "cpu")
	for _, want := range []string{
		`kube_pod_container_resource_requests{namespace="ci", resource="cpu"}`,
		`kube_pod_init_container_resource_requests{namespace="ci", resource="cpu"}`,
		`kube_pod_init_container_info{restart_policy="Always"}`,
	} {
		if !strings.Contains(q, want) {
			t.Errorf("%s lacks %s", q, want)
		}
	}
	if q := Resources("limits", "", "memory"); !strings.Contains(q, `kube_pod_container_resource_limits{resource="memory"}`) {
		t.Errorf("no selector: %s", q)
	}
}

func sample(labels ...string) promapi.Sample {
	s := promapi.Sample{Labels: map[string]string{}, Value: 1}
	for i := 0; i+1 < len(labels); i += 2 {
		s.Labels[labels[i]] = labels[i+1]
	}
	return s
}

// pick reads a matcher's regexp as Prometheus does, anchored.
func pick(t *testing.T, matcher string) *regexp.Regexp {
	t.Helper()
	_, quoted, ok := strings.Cut(matcher, "=~")
	if !ok {
		_, quoted, _ = strings.Cut(matcher, "=")
		v, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(`^(?:` + regexp.QuoteMeta(v) + `)$`)
	}
	v, err := strconv.Unquote(quoted)
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`^(?:` + v + `)$`)
}

// The window questions read the pods of the workloads that run now, a
// CronJob and a runner set between runs included, and never a CI job's
// own pod or a one-off Job's.
func TestScopeReadsOnlyWhatRunsNow(t *testing.T) {
	long := strings.Repeat("a", 70)
	scope := ScopeOf(map[string][]promapi.Sample{
		"pods": {
			sample("namespace", "web", "workload", "shop", "workload_type", "deployment"),
			sample("namespace", "web2", "workload", "shop-worker", "workload_type", "deployment"),
			sample("namespace", "web", "workload", long, "workload_type", "deployment"),
			sample("namespace", "db", "workload", "pg.main", "workload_type", "statefulset"),
			sample("namespace", "ci", "workload", "runner-ab12cd-project-42-concurrent-0-zz9xk", "workload_type", BarePod),
			sample("namespace", "ci", "workload", "migrate-once", "workload_type", "job"),
			sample("namespace", "batch", "workload", "nightly-29900000", "workload_type", "job"),
			sample("namespace", "arc", "workload", "repo-a-runner-b4k7q", "workload_type", "EphemeralRunner"),
		},
		"cronjobs":    {sample("namespace", "batch", "cronjob", "nightly"), sample("namespace", "batch", "cronjob", "weekly")},
		"runner_sets": {sample("namespace", "arc", "workload", "repo-b-runner-x9z2m", "workload_type", "EphemeralRunner")},
	})
	if scope.Len() != 8 {
		t.Errorf("scope holds %d workloads, want 8", scope.Len())
	}
	ms := Whole.On(scope, "pod")
	if len(ms) != 2 {
		t.Fatalf("matchers %v", ms)
	}
	ns, pods := pick(t, ms[0]), pick(t, ms[1])
	for _, n := range []string{"web", "web2", "db", "batch", "arc"} {
		if !ns.MatchString(n) {
			t.Errorf("namespace %s is left out: %s", n, ms[0])
		}
	}
	if ns.MatchString("ci") {
		t.Errorf("the CI namespace runs nothing to size: %s", ms[0])
	}
	for _, p := range []string{"shop-7d9f8c6b5-x2k4q", "shop-worker-55f7c-bcdfg", long[:58] + "x2k4q", "pg.main-0", "nightly-29900000-8hq7m", "weekly-29899000-q2w4x", "repo-a-runner-b4k7q", "repo-b-runner-x9z2m"} {
		if !pods.MatchString(p) {
			t.Errorf("pod %s is left out", p)
		}
	}
	for _, p := range []string{"runner-ab12cd-project-42-concurrent-0-zz9xk", "migrate-once-8hq7m", "pgxmain-0", "shop-x2k4q", "pg.main-backup-0"} {
		if pods.MatchString(p) {
			t.Errorf("pod %s is read", p)
		}
	}
	if q := RunnerSets("7d", Whole); !strings.Contains(q, `workload_type=~"(?i)ephemeralrunner"`) {
		t.Errorf("runner sets: %s", q)
	}
}

// A workload whose name starts another's takes only its own pods, by the
// names each controller gives them: a Deployment app beside a Deployment
// app-worker, a CronJob app-pusher, and a StatefulSet app-db. A pod one
// workload's names happen to match, a DaemonSet app-bcd's beside the
// Deployment app's, joins only to its own owner, so no pod counts under two
// workloads in any split.
func TestANamesakeKeepsItsOwnPods(t *testing.T) {
	type pod struct{ name, owner, kind, workload string }
	pods := []pod{
		{"app-7c9f8b6d4-x2k9z", "app", "deployment", "app"},
		{"app-7c9f8b6d4-q8w2n", "app", "deployment", "app"},
		{"app-worker-5d8f7c9b6-q2w4r", "app-worker", "deployment", "app-worker"},
		{"app-pusher-29900000-b7k2m", "app-pusher-29900000", "job", "app-pusher"},
		{"app-pusher-29900005-c4n8p", "app-pusher-29900005", "job", "app-pusher"},
		{"app-db-0", "app-db", "statefulset", "app-db"},
		{"app-db-1", "app-db", "statefulset", "app-db"},
		{"app-bcd-x2k9z", "app-bcd", "daemonset", "app-bcd"},
	}
	scope := ScopeOf(map[string][]promapi.Sample{
		"pods": {
			sample("namespace", "shop", "workload", "app", "workload_type", "deployment"),
			sample("namespace", "shop", "workload", "app-worker", "workload_type", "deployment"),
			sample("namespace", "shop", "workload", "app-db", "workload_type", "statefulset"),
			sample("namespace", "shop", "workload", "app-bcd", "workload_type", "daemonset"),
		},
		"cronjobs": {sample("namespace", "shop", "cronjob", "app-pusher")},
	})
	if scope.Len() != 5 {
		t.Fatalf("scope holds %d workloads, want 5", scope.Len())
	}
	// Alone, each workload's pattern reads only its own pods, but the
	// Deployment app's, which also reads the DaemonSet app-bcd's.
	for _, e := range scope.entries {
		re := regexp.MustCompile(`^(?:` + podPattern(e.kind, e.name) + `)$`)
		for _, p := range pods {
			own := p.workload == e.name
			if re.MatchString(p.name) != own && !(e.name == "app" && p.workload == "app-bcd") {
				t.Errorf("%s %s reads %s: %v", e.kind, e.name, p.name, !own)
			}
		}
	}
	// In every split, each pod joins to its own workload in exactly one
	// part.
	leaves := []Part{Whole}
	for level := 0; level <= 3; level++ {
		for _, p := range pods {
			joined := 0
			for _, part := range leaves {
				if part.Empty(scope) {
					continue
				}
				for _, sel := range part.Owners(scope) {
					s := selector{metric: owner}
					for _, m := range sel {
						s.matchers = append(s.matchers, selectors(t, "x{"+m+"}")[0].matchers...)
					}
					if s.picks(t, map[string]string{"namespace": "shop", "pod": p.name, "workload": p.owner, "workload_type": p.kind}, "namespace", "pod", "workload", "workload_type") {
						joined++
					}
				}
			}
			if joined != 1 {
				t.Errorf("level %d: %s joins in %d parts", level, p.name, joined)
			}
		}
		var next []Part
		for _, p := range leaves {
			if p.Empty(scope) {
				continue
			}
			next = append(next, p.Split(scope)...)
		}
		leaves = next
	}
	// A member holds only its own owners.
	app := Member{Namespace: "shop", Workload: "app", Kind: "deployment"}
	pusher := Member{Namespace: "shop", Workload: "app-pusher", Kind: CronJob}
	for _, c := range []struct {
		m          Member
		kind, name string
		want       bool
	}{
		{app, "deployment", "app", true},
		{app, "deployment", "app-worker", false},
		{app, "daemonset", "app", false},
		{pusher, "job", "app-pusher-29900000", true},
		{pusher, "job", "app-pusher-k8s-29900000", false},
		{pusher, "job", "app-pusher-", false},
	} {
		if got := c.m.Holds("shop", c.kind, c.name); got != c.want {
			t.Errorf("%s holds %s %s: %v", c.m, c.kind, c.name, got)
		}
	}
}

// A refused scope splits by its workloads first, each whole in one part
// at every level and in the same part from round to round; one workload
// left splits by its pods' names.
func TestAScopeSplitsByWorkloadsThenByPods(t *testing.T) {
	var pods []promapi.Sample
	for i := 0; i < 40; i++ {
		pods = append(pods, sample("namespace", "web", "workload", fmt.Sprintf("app%02d", i), "workload_type", "deployment"))
	}
	scope := ScopeOf(map[string][]promapi.Sample{"pods": pods})
	again := ScopeOf(map[string][]promapi.Sample{"pods": append(pods, sample("namespace", "web", "workload", "zz-new", "workload_type", "deployment"))})
	leaves := []Part{Whole}
	for level := 1; level <= 2; level++ {
		var next []Part
		for _, p := range leaves {
			next = append(next, p.Split(scope)...)
		}
		leaves = next
		if len(leaves) != pow(Fanout, level) {
			t.Fatalf("level %d: %d parts", level, len(leaves))
		}
		for i := 0; i < 40; i++ {
			name := fmt.Sprintf("app%02d-6b5f-x2k4q", i)
			hit, hitAgain := 0, 0
			for _, p := range leaves {
				if !p.Empty(scope) && pick(t, p.On(scope, "pod")[1]).MatchString(name) {
					hit++
					if !p.Empty(again) && pick(t, p.On(again, "pod")[1]).MatchString(name) {
						hitAgain++
					}
				}
			}
			if hit != 1 || hitAgain != 1 {
				t.Errorf("level %d: %s is in %d parts, %d next round", level, name, hit, hitAgain)
			}
		}
	}
	one := ScopeOf(map[string][]promapi.Sample{"cronjobs": {sample("namespace", "batch", "cronjob", "every-minute")}})
	parts := Whole.Split(one)
	if len(parts) != Fanout || parts[0].Level != 0 || len(parts[0].On(one, "pod")) != 3 {
		t.Fatalf("one workload splits by its pods' names: %+v", parts)
	}
}

// A part the store cannot answer in time splits like one it refuses, and
// a part with no workload is never asked.
func TestAskSplitsATimeout(t *testing.T) {
	var pods []promapi.Sample
	for i := 0; i < 3; i++ {
		pods = append(pods, sample("namespace", "web", "workload", fmt.Sprintf("app%d", i), "workload_type", "deployment"))
	}
	scope := ScopeOf(map[string][]promapi.Sample{"pods": pods})
	var asked int
	_, plan, _, err := Ask(context.Background(), scope, func(_ context.Context, p Part) ([]promapi.Sample, error) {
		asked++
		if p.Depth() == 0 {
			return nil, &promapi.Error{Path: "/api/v1/query", Status: 504, Text: "504 Gateway Timeout", Message: `{"status":"error","errorType":"Gateway Timeout","error":"Failed to fetch response in time."}`}
		}
		return nil, nil
	}, []Part{Whole})
	if err != nil {
		t.Fatal(err)
	}
	nonEmpty := 0
	for _, p := range plan {
		if !p.Empty(scope) {
			nonEmpty++
		}
	}
	if len(plan) != Fanout || asked != 1+nonEmpty {
		t.Errorf("plan %d parts, asked %d, %d hold a workload", len(plan), asked, nonEmpty)
	}
}

// One workload the store refuses at every part size is skipped and named,
// and every other workload is still asked and answers.
func TestAskSkipsAWorkloadRefusedAtEveryPartSize(t *testing.T) {
	var pods []promapi.Sample
	for i := 0; i < 6; i++ {
		pods = append(pods, sample("namespace", "web", "workload", fmt.Sprintf("app%d", i), "workload_type", "deployment"))
	}
	pods = append(pods, sample("namespace", "ci", "workload", "churn", "workload_type", "deployment"))
	scope := ScopeOf(map[string][]promapi.Sample{"pods": pods})
	heavy := Member{Namespace: "ci", Workload: "churn", Kind: "deployment"}
	ask := func(_ context.Context, p Part) ([]promapi.Sample, error) {
		for _, m := range scope.Members(p) {
			if m == heavy {
				return nil, costRefusal()
			}
		}
		var out []promapi.Sample
		for _, m := range scope.Members(p) {
			out = append(out, sample("namespace", m.Namespace, "workload", m.Workload, "workload_type", "deployment"))
		}
		return out, nil
	}
	var asked int
	counted := func(ctx context.Context, p Part) ([]promapi.Sample, error) {
		asked++
		return ask(ctx, p)
	}
	samples, plan, skipped, err := Ask(context.Background(), scope, counted, []Part{Whole})
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 || len(scope.Members(skipped[0])) != 1 || scope.Members(skipped[0])[0] != heavy {
		t.Fatalf("skipped %v", skipped)
	}
	// Its pods split one branch down to MaxDepth, then the rest of its
	// parts are not asked, and the plan keeps the part its pods' split
	// started from.
	if skipped[0].tailDepth() != 0 || skipped[0].Level == 0 {
		t.Errorf("the plan keeps %s, want the workload's own part", skipped[0])
	}
	if heavyAsked := asked - countNonEmpty(scope, plan) + 1; heavyAsked > 1+Fanout*MaxDepth {
		t.Errorf("asked %d parts of the refused workload", heavyAsked)
	}
	got := map[string]bool{}
	for _, s := range samples {
		got[s.Labels["workload"]] = true
	}
	if len(got) != 6 || got["churn"] {
		t.Errorf("answered %v, want the six others", got)
	}
	// The next round asks the others once each and the refused workload
	// down one branch again.
	asked = 0
	_, again, skippedAgain, err := Ask(context.Background(), scope, counted, plan)
	if err != nil || len(skippedAgain) != 1 || len(again) != len(plan) {
		t.Fatalf("next round: plan %d of %d, skipped %v, err %v", len(again), len(plan), skippedAgain, err)
	}
	if others := countNonEmpty(scope, plan) - 1; asked > others+1+Fanout*MaxDepth {
		t.Errorf("next round asked %d parts", asked)
	}
}

func countNonEmpty(s *Scope, plan []Part) int {
	n := 0
	for _, p := range plan {
		if !p.Empty(s) {
			n++
		}
	}
	return n
}

// An unsized workload keeps its sizes but no use and no verdict, so a
// window question it lacks never judges it on part of its pods; one the
// answers name nowhere is still listed.
func TestShapeKeepsAnUnsizedWorkloadUnjudged(t *testing.T) {
	w := func(ns, wl, kind, ct string, v float64) promapi.Sample {
		return promapi.Sample{Labels: map[string]string{"namespace": ns, "workload": wl, "workload_type": kind, "container": ct}, Value: v}
	}
	answers := map[string][]promapi.Sample{
		"pods": {
			{Labels: map[string]string{"namespace": "web", "workload": "shop", "workload_type": "deployment"}, Value: 2},
			{Labels: map[string]string{"namespace": "ci", "workload": "churn", "workload_type": "deployment"}, Value: 1},
		},
		"cpu_request":    {w("web", "shop", "deployment", "app", 4), w("ci", "churn", "deployment", "job", 4)},
		"memory_request": {w("ci", "churn", "deployment", "job", 64*mi)},
		"cpu_p95":        {w("web", "shop", "deployment", "app", 0.1), w("ci", "churn", "deployment", "job", 0.1)},
		"memory_peak":    {w("ci", "churn", "deployment", "job", 900*mi)},
	}
	unsized := []Unsized{
		{Member: Member{Namespace: "ci", Workload: "churn", Kind: "deployment"}, Reason: "refused"},
		{Member: Member{Namespace: "arc", Workload: "repo-a-runner", Kind: RunnerSet}, Reason: "refused"},
	}
	got, _ := Shape(answers, DefaultRule, nil, unsized)
	by := map[string]Workload{}
	for _, wl := range got {
		by[wl.Workload] = wl
	}
	if shop := by["shop"]; shop.Unsized != "" || shop.Containers[0].CPU.Verdict != Over {
		t.Errorf("the others are still sized: %+v", shop)
	}
	churn := by["churn"]
	if churn.Unsized != "refused" || churn.Pods != 1 || len(churn.Containers) != 1 {
		t.Fatalf("churn: %+v", churn)
	}
	if c := churn.Containers[0]; c.CPU.Request != 4 || c.Memory.Request != 64*mi || c.CPU.P95 != 0 || c.Memory.Peak != 0 || c.CPU.Verdict != "" || c.Memory.Verdict != "" || c.Memory.Recommended != 0 {
		t.Errorf("an unsized workload keeps its sizes and nothing judged: %+v", c)
	}
	if cpu, _ := churn.Requests(); cpu != 4 {
		t.Errorf("its requests still count toward the cluster: %v", cpu)
	}
	if r := by["repo-a-runner"]; r.Unsized != "refused" || r.Kind != RunnerSet || r.Containers == nil {
		t.Errorf("a workload no answer names is still listed: %+v", r)
	}
}

// A scope divides by the workloads a sample names, their owners folded
// in and of their own kind, and loses the members a round refused; a member keeps its part.
func TestScopeDividesByWhatAnswered(t *testing.T) {
	scope := ScopeOf(map[string][]promapi.Sample{
		"pods": {
			sample("namespace", "web", "workload", "shop", "workload_type", "deployment"),
			sample("namespace", "web2", "workload", "shop", "workload_type", "deployment"),
			sample("namespace", "web", "workload", "cart", "workload_type", "deployment"),
		},
		"cronjobs":    {sample("namespace", "batch", "cronjob", "nightly")},
		"runner_sets": {sample("namespace", "arc", "workload", "repo-a-runner-b4k7q", "workload_type", "EphemeralRunner")},
	})
	in, out := scope.Divide([]promapi.Sample{
		sample("namespace", "web", "workload", "shop", "workload_type", "deployment"),
		sample("namespace", "web", "workload", "shop", "workload_type", "statefulset"),
		sample("namespace", "batch", "workload", "nightly-29900000", "workload_type", "job"),
		sample("namespace", "arc", "workload", "repo-a-runner-x9z2m", "workload_type", "EphemeralRunner"),
	})
	names := func(s *Scope) []string {
		var out []string
		for _, m := range s.Members(Whole) {
			out = append(out, m.String()+":"+m.Kind)
		}
		return out
	}
	if got := strings.Join(names(in), " "); got != "batch/nightly:CronJob arc/repo-a-runner:RunnerSet web/shop:deployment" {
		t.Errorf("in: %s", got)
	}
	if got := strings.Join(names(out), " "); got != "web/cart:deployment web2/shop:deployment" {
		t.Errorf("out: %s", got)
	}
	if got := strings.Join(names(out.Without([]Member{{Namespace: "web", Workload: "cart", Kind: "deployment"}})), " "); got != "web2/shop:deployment" {
		t.Errorf("without: %s", got)
	}
	// Each member stays in the same part of a side as of the whole.
	for _, p := range Whole.Split(scope) {
		for _, m := range in.Members(p) {
			found := false
			for _, w := range scope.Members(p) {
				found = found || w == m
			}
			if !found {
				t.Errorf("%s moved parts", m)
			}
		}
	}
}

// The last sizes are read newest first, in slices that double, cut to the
// window; Seen reads only owners.
func TestSlicesDoubleBackToTheWindow(t *testing.T) {
	got := Slices(168)
	want := []Slice{{0, 1}, {1, 2}, {3, 4}, {7, 8}, {15, 16}, {31, 32}, {63, 64}, {127, 41}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("slices %v, want %v", got, want)
	}
	if s := Slices(1); len(s) != 1 || s[0] != (Slice{0, 1}) {
		t.Errorf("one hour: %v", s)
	}
	if r := (Slice{0, 1}).Range(); r != "[1h]" {
		t.Errorf("newest range %q", r)
	}
	scope := ScopeOf(map[string][]promapi.Sample{"cronjobs": {sample("namespace", "batch", "cronjob", "nightly")}})
	cron := `namespace="batch", pod=~"nightly-[0-9]+(-[0-9]+)?-` + generated + `{5}"`
	if q := Seen(Slice{1, 2}, scope, Whole); q != `group by (namespace, workload, workload_type) (max_over_time(namespace_workload_pod:kube_pod_owner:relabel{`+cron+`, workload=~"nightly-[0-9]+", workload_type=~"(?i)job"}[2h] offset 1h))` {
		t.Errorf("seen: %s", q)
	}
	// Every selector of a last size takes the scope and the slice.
	sel := regexp.MustCompile(`([a-zA-Z_:]+)` + selectorRe.String()[len(`([a-zA-Z_:][a-zA-Z0-9_:]*)`):] + `\[2h\] offset 1h`)
	for name, expr := range Last(Slice{1, 2}, scope, Whole) {
		uses := sel.FindAllStringSubmatch(expr, -1)
		if len(uses) != 3 {
			t.Errorf("%s reads %d slices: %s", name, len(uses), expr)
		}
		for _, u := range uses {
			if !strings.Contains(u[2], cron) {
				t.Errorf("%s: %s lacks the scope", name, u[0])
			}
		}
	}
}

// A refused part's log line names its workloads: all when few, the first
// few and the count when many.
func TestALogLineNamesTheWorkloads(t *testing.T) {
	ms := make([]Member, 12)
	for i := range ms {
		ms[i] = Member{Namespace: "web", Workload: fmt.Sprintf("app%02d", i)}
	}
	attrs := workloadsAttr(ms[:1])
	if names := attrs[1].([]string); len(names) != 1 || names[0] != "web/app00" || attrs[3] != 1 {
		t.Errorf("one: %v", attrs)
	}
	attrs = workloadsAttr(ms)
	if names := attrs[1].([]string); len(names) != shownMembers || attrs[3] != 12 {
		t.Errorf("many: %v", attrs)
	}
}
