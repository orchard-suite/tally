package explain_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/annals"

	"github.com/orchard-suite/tally/internal/explain"
	"github.com/orchard-suite/tally/internal/ledger"
	"github.com/orchard-suite/tally/internal/ledger/ledgertest"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

const (
	sub    = "/subscriptions/11111111-1111-1111-1111-111111111111"
	rgApp  = sub + "/resourcegroups/rg-app"
	rgData = sub + "/resourcegroups/rg-shared"
	vm     = rgApp + "/providers/microsoft.compute/virtualmachines/web-01"
	api    = rgApp + "/providers/microsoft.web/sites/api-01"
	cache  = rgApp + "/providers/microsoft.cache/redis/cache-01"
	st     = rgData + "/providers/microsoft.storage/storageaccounts/stshared"
	db     = rgData + "/providers/microsoft.sql/servers/db-01"
)

func row(d, group, resource, service, meter, commitment string, qty, price float64) ledger.Row {
	day, _ := time.Parse(time.DateOnly, d)
	return ledger.Row{Provider: "azure", SubAccountID: sub, Day: day, GroupID: group, ResourceID: resource, ServiceName: service, SkuID: meter, SkuMeter: meter,
		ChargeCategory: "Usage", ChargeFrequency: "Usage-Based", PricingUnit: "Hour", ConsumedQuantity: qty, BilledCost: qty * price, EffectiveCost: qty * price,
		CommitmentDiscountID: commitment, BillingCurrency: "USD"}
}

type record []annals.Event

func (r record) Changes(context.Context, []string, ledger.Period) ([]annals.Event, error) {
	return r, nil
}

type watch map[string]time.Time

func (w watch) Logs(_ context.Context, entity string) ([]explain.Log, error) {
	if at, ok := w[entity]; ok {
		return []explain.Log{{Source: "cloud-activity", LastRead: &at}}, nil
	}
	return nil, nil
}

func TestExplainGivesEachMovedLineItsEvidenceAndState(t *testing.T) {
	ctx := context.Background()
	store := ledgertest.Open(t)
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	oct, _ := ledger.ParseMonth("2026-10")
	nov, _ := ledger.ParseMonth("2026-11")
	months := map[ledger.Month][]ledger.Row{
		oct: {
			row("2026-10-05", rgApp, vm, "Compute", "D2s", "", 24, 0.1),
			row("2026-10-05", rgApp, api, "App Service", "P1v3", "", 10, 0.2),
			row("2026-10-05", rgData, st, "Storage", "LRS", "", 10, 0.02),
			row("2026-10-05", rgData, db, "SQL Database", "vCore", "ri-1", 100, 0.01),
		},
		nov: {
			row("2026-11-05", rgApp, vm, "Compute", "D2s", "", 48, 0.1),
			row("2026-11-05", rgApp, api, "App Service", "P1v3", "", 20, 0.2),
			row("2026-11-05", rgApp, cache, "Redis Cache", "C1", "", 10, 0.1),
			row("2026-11-05", rgData, st, "Storage", "LRS", "", 10, 0.03),
			row("2026-11-05", rgData, db, "SQL Database", "vCore", "", 100, 0.012),
		},
	}
	for m, rows := range months {
		if _, err := store.ReplaceMonth(ctx, "azure", sub, m, rows, true, now, func(ledger.MonthState) (ledger.Closed, error) {
			return ledger.Closed{Key: m.String(), Body: []byte("{}")}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	entities := map[string]string{sub: "azure_subscription:sub-prod", rgApp: "azure_resource_group:rg-app", rgData: "azure_resource_group:rg-shared",
		vm: "azure_resource:web-01", api: "azure_resource:api-01", st: "azure_resource:stshared", db: "azure_resource:db-01"}
	if _, _, err := store.Resolve(ctx, entities, now); err != nil {
		t.Fatal(err)
	}
	size := int64(240)
	events := record{
		{Source: "orrery", EventKey: "run-7", At: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), Actor: annals.Actor{Kind: "agent", ID: "agent-1"},
			Action:  annals.Action{Verb: explain.Stated},
			Effects: []annals.Effect{{Kind: explain.CostsEffect, Subject: annals.Subject{Blueprint: "azure_resource", Key: "web-01"}, Path: "in-place", Size: &size}}},
		{Source: "orrery", EventKey: "write-1", At: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), Cause: "run-7", Actor: annals.Actor{Kind: "system", ID: "applier"},
			Action: annals.Action{Verb: explain.Written}, Items: []annals.Item{{System: "catalog", Kind: "azure_resource", ID: "web-01"}}},
	}
	x := &explain.Explainer{
		Answers: &ledger.Answers{Store: store, Now: func() time.Time { return now }},
		Record:  events,
		Watch:   watch{"azure_resource:web-01": now, "azure_resource:api-01": now, "azure_resource:stshared": now},
		Advice: func() []explain.Advice {
			return []explain.Advice{{Resource: vm, Kind: "Shutdown", Change: "shutdown", SavingsPerYear: 120, Currency: "USD"}}
		},
		Now: func() time.Time { return now },
	}
	out, err := x.Explain(ctx, ledger.Scope{Kind: ledger.ScopeAccount, ID: sub}, ledger.MonthPeriod(oct), ledger.MonthPeriod(nov), ledger.ByMeter, ledger.Effective, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{vm: explain.Matched, api: explain.Unexplained, cache: explain.Blind, st: explain.Priced, db: explain.Committed}
	if len(out.Lines) != len(want) || !out.ChangesRead {
		t.Fatalf("every moved line: %+v", out.Lines)
	}
	for _, l := range out.Lines {
		if l.Explained != want[l.Resource] {
			t.Errorf("%s: %s, want %s", l.Resource, l.Explained, want[l.Resource])
		}
	}
	for _, s := range explain.States {
		if out.States[s] != 1 {
			t.Errorf("%s counts %d", s, out.States[s])
		}
	}
	var web explain.Line
	for _, l := range out.Lines {
		if l.Resource == vm {
			web = l
		}
	}
	if len(web.Things) != 3 || web.Things[0] != "azure_resource:web-01" || web.Things[1] != "azure_resource_group:rg-app" || web.Things[2] != "azure_subscription:sub-prod" {
		t.Fatalf("its own thing, its group, its account: %v", web.Things)
	}
	if len(web.Changes) != 2 || web.Changes[0].Key != "run-7" || web.Changes[1].Run != "run-7" || len(web.Advice) != 1 || len(web.Watched) != 1 {
		t.Fatalf("the stated change, the write its run made, the advice, and the log: %+v", web)
	}
	o := web.Changes[0].Outcomes
	if len(o) != 1 || o[0].Stated == nil || *o[0].Stated != 240 || o[0].Measured == nil || *o[0].Measured < 4.79 || *o[0].Measured > 4.81 || !o[0].Complete ||
		o[0].Before.String() != "2026-09" || o[0].After.String() != "2026-11" {
		t.Fatalf("the stated cost beside September against November: %+v", o)
	}

	limited, err := x.Explain(ctx, ledger.Scope{Kind: ledger.ScopeAccount, ID: sub}, ledger.MonthPeriod(oct), ledger.MonthPeriod(nov), ledger.ByMeter, ledger.Effective, 2)
	if err != nil || len(limited.Lines) != 2 || limited.More != 3 {
		t.Fatalf("the two largest, and how many more: %d lines, %d more, %v", len(limited.Lines), limited.More, err)
	}
	blind := &explain.Explainer{Answers: x.Answers, Watch: x.Watch, Now: x.Now}
	none, err := blind.Explain(ctx, ledger.Scope{Kind: ledger.ScopeAccount, ID: sub}, ledger.MonthPeriod(oct), ledger.MonthPeriod(nov), ledger.ByMeter, ledger.Effective, 0)
	if err != nil || none.ChangesRead || none.States[explain.Matched] != 0 || none.States[explain.Unexplained] != 0 || none.States[explain.Blind] != 3 {
		t.Fatalf("with no change record, nothing is matched or unexplained: %+v %v", none.States, err)
	}
}
