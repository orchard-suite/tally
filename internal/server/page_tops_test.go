package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/faro"
	"github.com/orchard-suite/platformkit/v3/pagetops"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/aispend"
	"github.com/orchard-suite/tally/internal/collect/azure"
	"github.com/orchard-suite/tally/internal/collect/kubernetes"
	"github.com/orchard-suite/tally/internal/collect/power"
	"github.com/orchard-suite/tally/internal/collect/promapi"
	"github.com/orchard-suite/tally/internal/estate"
)

// What each page is for starts at its top, and stays there (ORC-4030).
// PAGE_TOPS=write saves page-tops.json, and PAGE_TOPS_SHOTS=<folder> keeps a
// picture of each page.
func TestPageTops(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("secret"))
	t.Setenv("PRICES_FILE", "../agents/testdata/estate-prices.yaml")
	t.Setenv("AGENTS_DB", filepath.Join(t.TempDir(), "agents.db"))
	t.Setenv("SHIP_TOKENS", "laptop="+hex.EncodeToString(sum[:]))
	t.Setenv("MACHINE_OWNERS", "laptop=A user")
	ag, err := agents.FromEnv(log, inst)
	if err != nil {
		t.Fatal(err)
	}
	relay, _ := faro.NewRelay(faro.Config{Service: collect.Service, Version: "test"}, log)
	one := func(cpu, memory kubernetes.Measure) []kubernetes.Container {
		return []kubernetes.Container{{Name: "app", CPU: cpu, Memory: memory}}
	}
	sources := estate.Sources{
		Power: func() *power.Snapshot {
			return &power.Snapshot{Hosts: []power.Host{{Host: "node-1", Watts: 100, CostPerHour: 0.02}, {Host: "nas", Watts: 50, CostPerHour: 0.01}}}
		},
		Workloads: func() *kubernetes.Snapshot {
			return &kubernetes.Snapshot{Window: "7d", Workloads: []kubernetes.Workload{
				{Namespace: "web", Workload: "portal", Kind: "deployment", Pods: 1, Containers: one(kubernetes.Measure{Request: 1, P95: 0.1, Verdict: kubernetes.Over, Recommended: 0.13}, kubernetes.Measure{Request: 300, Peak: 100})},
				{Namespace: "web", Workload: "search", Kind: "deployment", Pods: 1, Containers: one(kubernetes.Measure{Request: 1, P95: 0.4}, kubernetes.Measure{Request: 300, Limit: 400, Peak: 396, Verdict: kubernetes.Risk, Recommended: 520})},
				{Namespace: "db", Workload: "postgres", Kind: "statefulset", Pods: 1, Containers: one(kubernetes.Measure{Request: 2}, kubernetes.Measure{Request: 600, Peak: 1000, Verdict: kubernetes.Under, Recommended: 1300})},
			}}
		},
		Cloud: func() *azure.Snapshot {
			return &azure.Snapshot{Costs: []azure.Cost{
				{Provider: "azure", Account: "s", Group: "rg", Service: "Storage", Currency: "USD", Period: azure.Trailing, Cost: 10},
				{Provider: "azure", Account: "s", Group: "rg", Service: "Storage", Currency: "USD", Period: azure.Current, Cost: 6},
				{Provider: "azure", Account: "s", Group: "rg", Service: "Storage", Currency: "USD", Period: azure.Previous, Cost: 8},
			}}
		},
		AI: func() *aispend.Snapshot {
			return &aispend.Snapshot{Accounts: []aispend.Account{{Provider: "claude", Account: "a@example.org", CostPerMonth: 200}, {Provider: "codex", Account: "b@example.org", CostPerMonth: 20}}}
		},
		ClusterHosts: []string{"node-1"},
	}
	trend := lastDays(t, map[string]float64{"ai": 180, "cloud": 9, "power": 21})
	s, err := New(Config{Role: "Viewer", DetailRole: "Detail", AdminRole: "Admin", Agents: ag, Prometheus: trend}, sources, inst, relay, log)
	if err != nil {
		t.Fatal(err)
	}
	api, session := httptest.NewServer(s.API()), httptest.NewServer(s.Session())
	defer api.Close()
	defer session.Close()
	// Work today, so the page shows today whenever it runs, and work last
	// month, which the estate's lede sums.
	bucket := func(conversation string, minutes int) string {
		at := time.Now().UTC().Add(-time.Duration(minutes) * time.Minute).Format("2006-01-02T15:04:00Z")
		return fmt.Sprintf(`{"conversation":%q,"model":"claude-opus-5-5","minute":%q,"requests":400,"input":100000,"cache_write_5m":0,"cache_write_1h":2000000,"cache_read":400000000,"output":6000000}`, conversation, at)
	}
	body := `{"works":[{"id":"w1","title":"Polish the board","project":"tally"}],
"conversations":[{"id":"c1","work":"w1","agent":"claude","role":"lead","title":"Polish the board"},{"id":"c2","work":"w1","agent":"claude","role":"child","title":"Look"}],
"buckets":[` + bucket("c1", 5) + "," + bucket("c1", 2) + "," + bucket("c2", 1) + "," + bucket("c1", 24*60*time.Now().UTC().Day()+720) + `]}`
	req, _ := http.NewRequest(http.MethodPost, api.URL+"/v1/usage", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("post: %v %v", res, err)
	}
	pagetops.Check(t, pagetops.Config{
		Base:    session.URL,
		File:    "page-tops.json",
		Headers: map[string]string{"X-Forwarded-Email": "user@example.com", "X-Forwarded-Groups": "Admin"},
		Views:   pagetops.MustNames(t, "static/index.html", `<main id="view-(\w+)"`),
		Write:   os.Getenv("PAGE_TOPS") == "write",
		Shots:   os.Getenv("PAGE_TOPS_SHOTS"),
		Chrome:  os.Getenv("CHROME_PATH"),
	})
}

// lastDays is a Prometheus that says each category cost what it is given a
// month ago, and a little more each day since.
func lastDays(t *testing.T, was map[string]float64) *promapi.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var series []string
		for category, v := range was {
			var points []string
			for d := 30; d >= 0; d-- {
				points = append(points, fmt.Sprintf(`[%d,"%.2f"]`, time.Now().AddDate(0, 0, -d).Unix(), v*(1+0.004*float64(30-d))))
			}
			series = append(series, fmt.Sprintf(`{"metric":{"category":%q},"values":[%s]}`, category, strings.Join(points, ",")))
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, strings.Join(series, ","))
	}))
	t.Cleanup(srv.Close)
	return promapi.New(srv.URL)
}
