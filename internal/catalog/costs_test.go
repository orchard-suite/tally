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

func TestParseWritesKeepsTodaysDefault(t *testing.T) {
	cases := []struct {
		value string
		set   bool
		want  Writes
	}{
		{"", false, AllWrites},
		{"", true, Writes{}},
		{"none", true, Writes{}},
		{"forecast", true, Writes{Forecast: true}},
		{"actuals", true, Writes{Actuals: true}},
		{" Actuals , forecast ", true, AllWrites},
	}
	for _, c := range cases {
		got, err := ParseWrites(c.value, c.set)
		if err != nil || got != c.want {
			t.Fatalf("%q set %v: %+v %v", c.value, c.set, got, err)
		}
	}
	if _, err := ParseWrites("budget", true); err == nil {
		t.Fatal("an unknown group is refused")
	}
}

func TestSummaryEntitiesWriteOnlyTheGroupsNamed(t *testing.T) {
	acct := "/subscriptions/11111111-1111-1111-1111-111111111111"
	fresh := "/subscriptions/22222222-2222-2222-2222-222222222222"
	through := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	summaries := []ledger.Summary{
		{Account: acct, LastMonth: 120, MonthToDate: 149.5, MonthlyAverage: 110},
		{Account: fresh, MonthToDate: 4},
		{Account: "/subscriptions/00000000-0000-0000-0000-000000000001", LastMonth: 1},
	}
	forecasts := map[string]ledger.Forecast{acct: {Through: &through, Forecast: 335, Low: 300.004, High: 370}}
	entityOf := map[string]string{acct: "azure_subscription:sub-prod", fresh: "azure_subscription:sub-new"}
	at := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	actuals := []string{LastMonthField, MonthToDateField, MonthlyAverageField}
	forecast := []string{ForecastField, ForecastLowField, ForecastHighField}
	cases := []struct {
		name     string
		writes   Writes
		entities []string
		fields   []string
	}{
		{"default", AllWrites, []string{"sub-prod", "sub-new"}, append(append([]string{CostUpdatedField}, actuals...), forecast...)},
		{"forecast only", Writes{Forecast: true}, []string{"sub-prod"}, append([]string{CostUpdatedField}, forecast...)},
		{"actuals only", Writes{Actuals: true}, []string{"sub-prod", "sub-new"}, append([]string{CostUpdatedField}, actuals...)},
		{"none", Writes{}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := SummaryEntities(c.writes, summaries, forecasts, entityOf, at)
			if len(out) != len(c.entities) {
				t.Fatalf("entities: %+v", out)
			}
			for i, e := range out {
				if e.Key != c.entities[i] {
					t.Fatalf("entity %d: %s", i, e.Key)
				}
			}
			offered := CostFields(c.writes, "USD")
			if len(offered) != len(c.fields) {
				t.Fatalf("offered: %v", offered)
			}
			for _, k := range c.fields {
				if _, ok := offered[k]; !ok {
					t.Fatalf("%s is written and not offered", k)
				}
			}
			if len(out) == 0 {
				return
			}
			f := out[0].Fields
			if len(f) != len(c.fields) {
				t.Fatalf("fields: %+v", f)
			}
			for _, k := range c.fields {
				if _, ok := f[k]; !ok {
					t.Fatalf("%s is offered and not written", k)
				}
			}
			if f[CostUpdatedField] != "2026-11-16T00:00:00Z" {
				t.Fatalf("updated: %v", f[CostUpdatedField])
			}
			if c.writes.Actuals && f[MonthToDateField] != int64(14950) {
				t.Fatalf("actual: %+v", f)
			}
			if c.writes.Forecast && (f[ForecastField] != int64(33500) || f[ForecastLowField] != int64(30000) || f[ForecastHighField] != int64(37000)) {
				t.Fatalf("forecast: %+v", f)
			}
		})
	}
}
