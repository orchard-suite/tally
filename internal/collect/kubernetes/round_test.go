package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// A store that refuses every last-size question about one runner set,
// however small the part, still sizes the rest: a running deployment from
// its pods now, and an idle CronJob from the newest slice it ran in. The
// runner set is listed unsized and named in the log.
func TestARoundSizesTheRestAroundARefusedWorkload(t *testing.T) {
	type row struct {
		labels map[string]string
		value  float64
	}
	l := func(v float64, kv ...string) row {
		r := row{labels: map[string]string{}, value: v}
		for i := 0; i+1 < len(kv); i += 2 {
			r.labels[kv[i]] = kv[i+1]
		}
		return r
	}
	var mu sync.Mutex
	var asked []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		mu.Lock()
		asked = append(asked, q)
		mu.Unlock()
		if strings.Contains(q, "last_over_time") && strings.Contains(q, "repo-a-runner") {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte("Request failed because Query cost=172153 exceeds max limit=15000"))
			return
		}
		var rows []row
		job := []string{"namespace", "batch", "workload", "nightly-29900000", "workload_type", "job", "container", "task"}
		runner := []string{"namespace", "arc", "workload", "repo-a-runner-b4k7q", "workload_type", "EphemeralRunner", "container", "runner"}
		shop := []string{"namespace", "web", "workload", "shop", "workload_type", "deployment", "container", "app"}
		switch {
		case strings.Contains(q, "kube_pod_status_phase"):
			rows = []row{l(2, "namespace", "web", "workload", "shop", "workload_type", "deployment")}
		case strings.Contains(q, "kube_cronjob_info"):
			rows = []row{l(1, "namespace", "batch", "cronjob", "nightly")}
		case strings.Contains(q, "kube_node_status_allocatable"):
			rows = []row{l(8, "resource", "cpu"), l(32<<30, "resource", "memory")}
		case strings.Contains(q, `relabel{workload_type=~"(?i)ephemeralrunner"`):
			rows = []row{l(1, runner[:6]...)}
		case strings.Contains(q, "kube_job_owner"):
			rows = []row{l(1, "namespace", "batch", "job_name", "nightly-29900000", "owner_name", "nightly")}
		case strings.HasPrefix(q, "group by (namespace, workload, workload_type) ("):
			// The runner ran in the last hour; the CronJob's Job four hours ago.
			if strings.Contains(q, "[1h])") {
				rows = []row{l(1, runner[:6]...)}
			}
			if strings.Contains(q, "[4h] offset 3h)") {
				rows = []row{l(1, job[:6]...)}
			}
		case strings.Contains(q, "last_over_time(kube_pod_container_resource_requests{resource=\"cpu\""):
			rows = []row{l(0.25, job...)}
		case !strings.Contains(q, "[") && strings.Contains(q, "kube_pod_container_resource_requests{resource=\"cpu\""):
			rows = []row{l(4, shop...)}
		case strings.Contains(q, "quantile_over_time(0.95, node_namespace_pod_container:container_cpu"):
			rows = []row{l(0.1, shop...), l(0.2, job...), l(1, runner...)}
		}
		type sample struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		out := []sample{}
		for _, r := range rows {
			out = append(out, sample{Metric: r.labels, Value: [2]any{1, strconvF(r.value)}})
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": out}})
	}))
	defer prom.Close()

	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	c := &Collector{prom: promapi.New(prom.URL), window: "7d", hours: 168, lookback: "28d", lookHrs: 672, interval: time.Minute, rule: DefaultRule, log: slog.New(slog.NewJSONHandler(&logs, nil)), inst: inst}
	if err := c.round(context.Background()); err != nil {
		t.Fatalf("round: %v", err)
	}
	// Only the workload the window would shrink is read over the lookback.
	var looked int
	for _, q := range asked {
		if strings.Contains(q, "[28d]") {
			looked++
			if !strings.Contains(q, "shop") || strings.Contains(q, "nightly") || strings.Contains(q, "repo-a-runner") {
				t.Errorf("the lookback reads only the shrinking workload: %s", q)
			}
		}
	}
	if looked != 2 {
		t.Errorf("asked %d lookback questions, want 2 with no steady count", looked)
	}
	if c.Latest().Lookback != "28d" {
		t.Errorf("snapshot lookback %q", c.Latest().Lookback)
	}
	by := map[string]Workload{}
	for _, w := range c.Latest().Workloads {
		by[w.Workload] = w
	}
	if shop := by["shop"]; shop.Unsized != "" || len(shop.Containers) != 1 || shop.Containers[0].CPU.Verdict != Over {
		t.Errorf("shop: %+v", shop)
	}
	if n := by["nightly"]; n.Unsized != "" || len(n.Containers) != 1 || n.Containers[0].CPU.Request != 0.25 {
		t.Errorf("nightly takes its size from the slice it ran in: %+v", n)
	}
	r := by["repo-a-runner"]
	if !strings.Contains(r.Unsized, "cpu_request_last") || r.Kind != RunnerSet || len(r.Containers) != 0 {
		t.Errorf("the runner set is unsized and judged on nothing: %+v", r)
	}
	if !strings.Contains(logs.String(), `"msg":"workload not sized"`) || !strings.Contains(logs.String(), `"workload":"arc/repo-a-runner"`) {
		t.Errorf("the log names the unsized workload:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"workloads":["arc/repo-a-runner"]`) {
		t.Errorf("a refused part's log line names its workload:\n%s", logs.String())
	}
	var lasts, seen int
	for _, q := range asked {
		if strings.Contains(q, "last_over_time") {
			lasts++
			if strings.Contains(q, "shop") {
				t.Errorf("a workload that runs now has its sizes; its last one is asked: %s", q)
			}
			if strings.Contains(q, "nightly") && !strings.Contains(q, "[4h] offset 3h") {
				t.Errorf("the CronJob's last size is asked outside the slice it ran in: %s", q)
			}
		}
		if strings.HasPrefix(q, "group by (namespace, workload, workload_type) (") && !strings.Contains(q, `relabel{workload_type=~"(?i)ephemeralrunner"`) {
			seen++
		}
	}
	// The runner set's four questions each go one branch down, then stop;
	// the CronJob's are asked once each; seen stops once nothing is left.
	if lasts > 4*(1+Fanout*MaxDepth)+4 {
		t.Errorf("asked %d last-size questions", lasts)
	}
	if seen != 3 {
		t.Errorf("asked seen %d times, want 3 slices", seen)
	}
}

func strconvF(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A round over a namespace whose workloads share the start of their
// names, a Deployment app beside a Deployment app-worker, a CronJob
// app-pusher, a StatefulSet app-db, and a DaemonSet app-bcd whose pods the
// Deployment app's names also match, sizes each from its own pods only,
// under a store that refuses any question reading more than two pods'
// series. The CronJob ran every few minutes all week, more pods than any
// part can hold: it alone is left unsized, and every other workload is
// sized from its own pods, each pod's use and kills once.
func TestARoundSizesEachNamesakeFromItsOwnPods(t *testing.T) {
	type pod struct {
		name, owner, kind string
		use               float64
	}
	pods := []pod{
		{"app-7c9f8b6d4-x2k9z", "app", "deployment", 0.1},
		{"app-worker-5d8f7c9b6-q2w4r", "app-worker", "deployment", 0.5},
		{"app-db-0", "app-db", "statefulset", 0.2},
		{"app-bcd-x2k9z", "app-bcd", "daemonset", 0.7},
	}
	for i := 0; i < 3000; i++ {
		job := fmt.Sprintf("app-pusher-%d", 29900000+5*i)
		var suffix strings.Builder
		for j := 0; j < 5; j++ {
			suffix.WriteByte(generated[1+(i*7+j*13+i*j)%27])
		}
		pods = append(pods, pod{job + "-" + suffix.String(), job, "job", 0.3})
	}
	const limit = 2
	var mu sync.Mutex
	var refused int
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		labels := func(kv ...string) map[string]string {
			m := map[string]string{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i]] = kv[i+1]
			}
			return m
		}
		type row struct {
			labels map[string]string
			value  float64
		}
		var rows []row
		sels := selectors(t, q)
		running := []string{"app", "app-worker", "app-db", "app-bcd"}
		kindOf := map[string]string{"app": "deployment", "app-worker": "deployment", "app-db": "statefulset", "app-bcd": "daemonset"}
		switch {
		case strings.Contains(q, "kube_pod_status_phase"):
			for _, wl := range running {
				rows = append(rows, row{labels("namespace", "shop", "workload", wl, "workload_type", kindOf[wl]), 1})
			}
		case strings.Contains(q, "kube_cronjob_info"):
			rows = []row{{labels("namespace", "shop", "cronjob", "app-pusher"), 1}}
		case strings.Contains(q, "kube_node_status_allocatable"):
			rows = []row{{labels("resource", "cpu"), 8}, {labels("resource", "memory"), 32 << 30}}
		case !strings.Contains(q, "["):
			if strings.Contains(q, `kube_pod_container_resource_requests{resource="cpu"`) {
				for _, wl := range running {
					rows = append(rows, row{labels("namespace", "shop", "workload", wl, "workload_type", kindOf[wl], "container", "main"), 1})
				}
			}
		case strings.Contains(q, "kube_job_owner"):
			for _, p := range pods {
				l := labels("namespace", "shop", "job_name", p.owner, "owner_name", "app-pusher")
				if p.kind == "job" && sels[0].picks(t, l, "namespace", "job_name", "owner_name") {
					rows = append(rows, row{l, 1})
				}
			}
		default:
			// A window question: the pods its series selectors read, each
			// joined to the owners the owner map's selectors keep.
			read, joined := map[string]bool{}, map[string]pod{}
			for _, s := range sels {
				for _, p := range pods {
					l := labels("namespace", "shop", "pod", p.name, "workload", p.owner, "workload_type", p.kind)
					switch {
					case s.metric == owner && s.picks(t, l, "namespace", "pod", "workload", "workload_type"):
						joined[p.name] = p
					case s.metric != owner && s.picks(t, l, "namespace", "pod"):
						read[p.name] = true
					}
				}
			}
			if len(read) > limit {
				mu.Lock()
				refused++
				mu.Unlock()
				w.WriteHeader(http.StatusTooManyRequests)
				w.Write([]byte("Request failed because Query cost=172153 exceeds max limit=15000"))
				return
			}
			grouped := strings.HasPrefix(q, "group by (namespace, workload, workload_type) (")
			sum := strings.HasPrefix(q, "sum by")
			by := map[string]*row{}
			for name, p := range joined {
				if !read[name] && !grouped {
					continue
				}
				l := labels("namespace", "shop", "workload", p.owner, "workload_type", p.kind, "container", "main")
				if grouped {
					delete(l, "container")
				}
				k := p.owner
				if by[k] == nil {
					by[k] = &row{labels: l}
				}
				switch {
				case grouped:
					by[k].value = 1
				case sum:
					by[k].value += p.use
				default:
					by[k].value = max(by[k].value, p.use)
				}
			}
			for _, r := range by {
				rows = append(rows, *r)
			}
		}
		type sample struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		out := []sample{}
		for _, r := range rows {
			out = append(out, sample{Metric: r.labels, Value: [2]any{1, strconvF(r.value)}})
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": out}})
	}))
	defer prom.Close()

	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	c := &Collector{prom: promapi.New(prom.URL), window: "7d", hours: 168, interval: time.Minute, rule: DefaultRule, log: slog.New(slog.NewJSONHandler(&logs, nil)), inst: inst}
	if err := c.round(context.Background()); err != nil {
		t.Fatalf("round: %v", err)
	}
	if refused == 0 {
		t.Fatal("the whole namespace should be over the limit")
	}
	want := map[string]float64{"app": 0.1, "app-worker": 0.5, "app-db": 0.2, "app-bcd": 0.7}
	got := map[string]Workload{}
	for _, w := range c.Latest().Workloads {
		got[w.Workload] = w
	}
	if len(got) != len(want)+1 {
		t.Errorf("workloads %v", got)
	}
	if p := got["app-pusher"]; p.Unsized == "" || p.Kind != CronJob {
		t.Errorf("the CronJob no part can hold is unsized: %+v", p)
	}
	for wl, use := range want {
		w := got[wl]
		if w.Unsized != "" || len(w.Containers) != 1 {
			t.Errorf("%s: %+v\n%s", wl, w, logs.String())
			continue
		}
		if ct := w.Containers[0]; !near(ct.CPU.P95, use) || !near(ct.Memory.Kills, use) {
			t.Errorf("%s: p95 %v kills %v, want %v, its own pod once", wl, ct.CPU.P95, ct.Memory.Kills, use)
		}
	}
}
