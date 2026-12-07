package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/orchard-suite/platformkit/v3/faro"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/estate"
	"github.com/orchard-suite/tally/internal/explain"
	"github.com/orchard-suite/tally/internal/ledger"
	"github.com/orchard-suite/tally/internal/ledger/ledgertest"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

const costAcct = "/subscriptions/11111111-1111-1111-1111-111111111111"

func costServer(t *testing.T) (*Server, string) {
	t.Helper()
	store := ledgertest.Open(t)
	ctx := context.Background()
	for _, m := range []string{"2026-10", "2026-11"} {
		month, _ := ledger.ParseMonth(m)
		cost := 10.0
		if m == "2026-11" {
			cost = 15
		}
		r := ledger.Row{Provider: "azure", SubAccountID: costAcct, Day: month.Time, GroupID: costAcct + "/resourcegroups/rg-app", ResourceID: costAcct + "/resourcegroups/rg-app/x",
			ServiceName: "Compute", SkuID: "m1", SkuMeter: "D2s", ChargeCategory: "Usage", ChargeFrequency: "Usage-Based", PricingUnit: "Hour",
			ConsumedQuantity: 100, BilledCost: cost, EffectiveCost: cost, BillingCurrency: "USD"}
		if _, err := store.ReplaceMonth(ctx, "azure", costAcct, month, []ledger.Row{r}, m == "2026-10", time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.Resolve(ctx, map[string]string{costAcct: "azure_subscription:sub-prod"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	relay, _ := faro.NewRelay(faro.Config{Service: "tally", Version: "test"}, log)
	sum := sha256.Sum256([]byte("test-token"))
	answers := &ledger.Answers{Store: store, Catalog: budgets{"azure_subscription:sub-prod": 12}, Now: func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) }}
	s, err := New(Config{Version: "test", Ledger: answers, CostTokens: map[string]string{hex.EncodeToString(sum[:]): "budget-agent"}}, estate.Sources{}, inst, relay, log)
	if err != nil {
		t.Fatal(err)
	}
	return s, "test-token"
}

func TestCostOnTheAPIPortNeedsACostToken(t *testing.T) {
	s, token := costServer(t)
	api := httptest.NewServer(s.API())
	defer api.Close()
	res, _ := http.Get(api.URL + "/v1/cost/days?scope=" + costAcct)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", res.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/v1/cost/diff?scope="+costAcct+"/resourceGroups/rg-app&by=service", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("with a token: %v %v", res.StatusCode, err)
	}
	var d ledger.Difference
	if err := json.NewDecoder(res.Body).Decode(&d); err != nil {
		t.Fatal(err)
	}
	if d.Before.String() != "2026-10" || d.After.String() != "2026-11" || d.Change != 5 || d.PriceEffect != 5 || !d.Final["2026-10"] || d.Final["2026-11"] {
		t.Fatalf("last month against the one before, by default: %+v", d)
	}
	req, _ = http.NewRequest(http.MethodGet, api.URL+"/v1/cost/days?scope=azure_subscription:nothing", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != http.StatusNotFound {
		t.Fatalf("an entity the ledger cannot place: %d", res.StatusCode)
	}
}

func TestCostToolsAnswerOverMCP(t *testing.T) {
	s, token := costServer(t)
	api := httptest.NewServer(s.API())
	defer api.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{Endpoint: api.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}}
	session, err := client.Connect(t.Context(), transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "cost_days", Arguments: map[string]any{"scope": costAcct, "month": "last", "by": "service"}})
	if err != nil || res.IsError {
		t.Fatalf("cost_days: %v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var days ledger.Days
	if err := json.Unmarshal(raw, &days); err != nil || days.Month != "2026-11" || days.Effective != 15 || len(days.Lines) != 1 {
		t.Fatalf("days: %s", raw)
	}
}

func TestCostForecastSetsTheCatalogsBudgetBeside(t *testing.T) {
	s, token := costServer(t)
	api := httptest.NewServer(s.API())
	defer api.Close()
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/v1/cost/forecast?scope="+costAcct+"&month=last", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("forecast: %v %v", res.StatusCode, err)
	}
	var f ledger.Forecast
	if err := json.NewDecoder(res.Body).Decode(&f); err != nil {
		t.Fatal(err)
	}
	if f.Month != "2026-11" || !f.Ended || f.Forecast != 15 || f.By != "service" || f.Budget == nil || f.Budget.Amount != 12 || f.Budget.Forecast != 3 || f.Budget.Entity != "azure_subscription:sub-prod" {
		t.Fatalf("last month's forecast is its actual, beside its budget: %+v %+v", f, f.Budget)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: api.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "cost_forecast", Arguments: map[string]any{"scope": "azure_subscription:sub-prod"}})
	if err != nil || call.IsError {
		t.Fatalf("cost_forecast: %v %+v", err, call)
	}
	raw, _ := json.Marshal(call.StructuredContent)
	if err := json.Unmarshal(raw, &f); err != nil || f.Month != "2026-12" || f.Ended || f.DaysLeft != 31 || f.Forecast != 15*31 || f.High <= f.Forecast {
		t.Fatalf("this month, before any of its cost is in, at the last known rate: %s", raw)
	}
}

func TestCostExplainAnswersByRouteAndTool(t *testing.T) {
	s, token := costServer(t)
	api := httptest.NewServer(s.API())
	defer api.Close()
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/v1/cost/explain?scope="+costAcct, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("explain: %v %v", res.StatusCode, err)
	}
	var x explain.Explanation
	if err := json.NewDecoder(res.Body).Decode(&x); err != nil {
		t.Fatal(err)
	}
	if len(x.Lines) != 1 || x.Lines[0].Explained != explain.Priced || x.ChangesRead || x.States[explain.Priced] != 1 {
		t.Fatalf("last month's one line moved by price alone: %+v", x)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: api.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "cost_explain", Arguments: map[string]any{"scope": "azure_subscription:sub-prod", "limit": 0}})
	if err != nil || call.IsError {
		t.Fatalf("cost_explain: %v %+v", err, call)
	}
	raw, _ := json.Marshal(call.StructuredContent)
	if err := json.Unmarshal(raw, &x); err != nil || x.Scope != "azure_subscription:sub-prod" || len(x.Lines) != 1 {
		t.Fatalf("explanation: %s", raw)
	}
}

// budgets is a catalog that holds a budget on some entities.
type budgets map[string]float64

func (budgets) IDs(context.Context) (map[string]string, error)    { return nil, nil }
func (budgets) Program(context.Context, string) ([]string, error) { return nil, nil }
func (b budgets) Budget(_ context.Context, e string) (string, float64, bool, error) {
	v, ok := b[e]
	return "budget_month_cents", v, ok, nil
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}
