package catalog

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/orrery"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/ledger"
)

func TestBudgetReadsTheEntitysOwnField(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/entities/azure_subscription/sub-prod":
			_, _ = w.Write([]byte(`{"blueprint":"azure_subscription","key":"sub-prod","status":{"state":"green"},"fields":{"budget_month_cents":30000}}`))
		case "/v1/entities/azure_resource_group/rg-app":
			_, _ = w.Write([]byte(`{"blueprint":"azure_resource_group","key":"rg-app","fields":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Unknown entity"}`))
		}
	}))
	defer hub.Close()
	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	c := &Costs{reader: orrery.New(hub.URL, "read", orrery.WithLogger(log)), budget: "budget_month_cents", inst: inst, log: log}
	ctx := context.Background()
	field, amount, ok, err := c.Budget(ctx, "azure_subscription:sub-prod")
	if err != nil || !ok || amount != 300 || field != "budget_month_cents" {
		t.Fatalf("budget in cents, read in dollars: %v %v %v %v", field, amount, ok, err)
	}
	for _, e := range []string{"azure_resource_group:rg-app", "azure_resource_group:rg-shared"} {
		if _, _, ok, err := c.Budget(ctx, e); ok || err != nil {
			t.Fatalf("%s holds no budget: %v %v", e, ok, err)
		}
	}
}

func TestSummaryEntitiesSetTheForecastBesideTheActual(t *testing.T) {
	acct := "/subscriptions/11111111-1111-1111-1111-111111111111"
	through := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	summaries := []ledger.Summary{{Account: acct, LastMonth: 120, MonthToDate: 149.5, MonthlyAverage: 110}, {Account: "/subscriptions/00000000-0000-0000-0000-000000000001", LastMonth: 1}}
	forecasts := map[string]ledger.Forecast{acct: {Through: &through, Forecast: 335, Low: 300.004, High: 370}}
	at := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	out := SummaryEntities(summaries, forecasts, map[string]string{acct: "azure_subscription:sub-prod"}, at)
	if len(out) != 1 || out[0].Key != "sub-prod" {
		t.Fatalf("only the account the catalog holds: %+v", out)
	}
	f := out[0].Fields
	if f[MonthToDateField] != int64(14950) || f[ForecastField] != int64(33500) || f[ForecastLowField] != int64(30000) || f[ForecastHighField] != int64(37000) {
		t.Fatalf("fields: %+v", f)
	}
	for k := range CostFields("USD") {
		if _, ok := f[k]; !ok {
			t.Fatalf("%s is offered and not written", k)
		}
	}
}
