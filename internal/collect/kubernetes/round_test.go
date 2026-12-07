package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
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
		case strings.Contains(q, "(?i)ephemeralrunner"):
			rows = []row{l(1, runner[:6]...)}
		case strings.Contains(q, "kube_job_owner"):
			rows = []row{l(1, "namespace", "batch", "job_name", "nightly-29900000", "owner_name", "nightly")}
		case strings.HasPrefix(q, "group by (namespace, workload, workload_type) (max_over_time("):
			// The runner ran in the last hour; the CronJob's Job four hours ago.
			if strings.HasSuffix(q, "[1h]))") {
				rows = []row{l(1, runner[:6]...)}
			}
			if strings.HasSuffix(q, "[4h] offset 3h))") {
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
	c := &Collector{prom: promapi.New(prom.URL), window: "7d", hours: 168, interval: time.Minute, rule: DefaultRule, log: slog.New(slog.NewJSONHandler(&logs, nil)), inst: inst}
	if err := c.round(context.Background()); err != nil {
		t.Fatalf("round: %v", err)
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
		if strings.HasPrefix(q, "group by (namespace, workload, workload_type) (max_over_time(namespace_workload_pod") && !strings.Contains(q, "(?i)ephemeralrunner") {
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
