package ledger_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/ledger"
	"github.com/orchard-suite/tally/internal/ledger/ledgertest"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

const (
	sub    = "/subscriptions/11111111-1111-1111-1111-111111111111"
	rgApp  = sub + "/resourcegroups/rg-app"
	rgData = sub + "/resourcegroups/rg-shared"
	vm     = rgApp + "/providers/microsoft.compute/virtualmachines/web-01"
	st     = rgData + "/providers/microsoft.storage/storageaccounts/stshared"
)

func day(s string) time.Time { t, _ := time.Parse(time.DateOnly, s); return t }

func row(d, group, resource, service, meter string, qty, cost float64) ledger.Row {
	return ledger.Row{Provider: "azure", SubAccountID: sub, SubAccountName: "sub-prod", Day: day(d), GroupID: group, ResourceID: resource, ResourceName: "x",
		ServiceName: service, SkuID: meter, SkuMeter: meter, ChargeCategory: "Usage", ChargeFrequency: "Usage-Based", PricingUnit: "Hour",
		ConsumedQuantity: qty, BilledCost: cost, EffectiveCost: cost, BillingCurrency: "USD"}
}

func closed(st ledger.MonthState) (ledger.Closed, error) {
	b, _ := json.Marshal(map[string]string{"account": st.Account, "month": st.Month.String()})
	return ledger.Closed{Key: st.Account + "/" + st.Month.String(), Body: b}, nil
}

func TestReplaceMonthKeepsOneReadAndSavesTheCloseOnce(t *testing.T) {
	ctx := context.Background()
	s := ledgertest.Open(t)
	oct, _ := ledger.ParseMonth("2026-10")
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if _, err := s.ReplaceMonth(ctx, "azure", sub, oct, []ledger.Row{row("2026-10-01", rgApp, vm, "Compute", "D2s", 24, 2.4)}, false, at, closed); err != nil {
		t.Fatal(err)
	}
	rows := []ledger.Row{row("2026-10-01", rgApp, vm, "Compute", "D2s", 24, 2.4), row("2026-10-02", rgData, st, "Storage", "LRS", 10, 0.2)}
	if _, err := s.ReplaceMonth(ctx, "azure", sub, oct, rows, true, at.AddDate(0, 0, 4), closed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceMonth(ctx, "azure", sub, oct, rows, true, at.AddDate(0, 0, 5), closed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceMonth(ctx, "azure", sub, oct, rows, false, at.AddDate(0, 0, 6), closed); err == nil {
		t.Fatal("a final month was read back into an open one")
	}
	months, _ := s.Months(ctx, sub)
	if len(months) != 1 || !months[0].Final || months[0].Rows != 2 || !months[0].FinalAt.Equal(at.AddDate(0, 0, 4)) {
		t.Fatalf("months: %+v", months)
	}
	waiting, _ := s.Outbox(ctx, 10)
	if len(waiting) != 1 || waiting[0].Key != sub+"/2026-10" {
		t.Fatalf("one close, saved once: %+v", waiting)
	}
	if err := s.Sent(ctx, waiting[0].ID, at, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.WaitingCount(ctx); n != 0 {
		t.Fatalf("%d still waiting", n)
	}
	lines, err := s.Lines(ctx, ledger.Question{Within: ledger.Within{sub}, Period: ledger.MonthPeriod(oct), By: ledger.ByMeter})
	if err != nil || len(lines) != 2 {
		t.Fatalf("lines after the swap: %+v %v", lines, err)
	}
}

func TestLinesReadAScopeByDayAndLevel(t *testing.T) {
	ctx := context.Background()
	s := ledgertest.Open(t)
	nov, _ := ledger.ParseMonth("2026-11")
	rows := []ledger.Row{
		row("2026-11-01", rgApp, vm, "Compute", "D2s", 24, 2.4),
		row("2026-11-02", rgApp, vm, "Compute", "D2s", 24, 2.4),
		row("2026-11-02", rgData, st, "Storage", "LRS", 10, 0.2),
	}
	rows[2].ChargeFrequency = "Recurring"
	if _, err := s.ReplaceMonth(ctx, "azure", sub, nov, rows, false, time.Now(), closed); err != nil {
		t.Fatal(err)
	}
	daily, err := s.Lines(ctx, ledger.Question{Within: ledger.Within{rgApp}, Period: ledger.MonthPeriod(nov), By: ledger.ByMeter, Daily: true})
	if err != nil || len(daily) != 2 || daily[0].Day.Day() != 1 || daily[0].Quantity != 24 || daily[0].Meter != "D2s" || daily[0].Group != rgApp {
		t.Fatalf("a group's days by meter: %+v %v", daily, err)
	}
	bySvc, _ := s.Lines(ctx, ledger.Question{Within: ledger.Within{sub}, Period: ledger.MonthPeriod(nov), By: ledger.ByService})
	if len(bySvc) != 2 || bySvc[0].Service != "Compute" || bySvc[0].Effective != 4.8 || bySvc[0].Quantity != 0 || bySvc[1].Usage != 0 {
		t.Fatalf("an account by service: %+v", bySvc)
	}
	one, _ := s.Lines(ctx, ledger.Question{Within: ledger.Within{st}, Period: ledger.MonthPeriod(nov), By: ledger.ByResource})
	if len(one) != 1 || one[0].Resource != st {
		t.Fatalf("a resource: %+v", one)
	}
	final, _ := s.Finality(ctx, ledger.Within{rgApp}, ledger.MonthPeriod(nov))
	if v, ok := final["2026-11"]; !ok || v {
		t.Fatalf("finality: %+v", final)
	}
}

func TestResolveNamesEachRowsEntity(t *testing.T) {
	ctx := context.Background()
	s := ledgertest.Open(t)
	nov, _ := ledger.ParseMonth("2026-11")
	if _, err := s.ReplaceMonth(ctx, "azure", sub, nov, []ledger.Row{row("2026-11-01", rgApp, vm, "Compute", "D2s", 1, 1), row("2026-11-01", rgData, st, "Storage", "LRS", 1, 1)}, false, time.Now(), closed); err != nil {
		t.Fatal(err)
	}
	mapped, unmapped, err := s.Resolve(ctx, map[string]string{vm: "azure_resource:web-01", sub: "azure_subscription:sub-prod"}, time.Now())
	if err != nil || mapped != 1 || unmapped != 1 {
		t.Fatalf("mapped %d unmapped %d %v", mapped, unmapped, err)
	}
	if id, _ := s.IDOf(ctx, "azure_subscription:sub-prod"); id != sub {
		t.Fatalf("entity to id: %q", id)
	}
	// A month read after the catalog is known names its rows as it lands.
	dec, _ := ledger.ParseMonth("2026-12")
	if _, err := s.ReplaceMonth(ctx, "azure", sub, dec, []ledger.Row{row("2026-12-01", rgApp, vm, "Compute", "D2s", 1, 1)}, false, time.Now(), closed); err != nil {
		t.Fatal(err)
	}
	lines, _ := s.Lines(ctx, ledger.Question{Within: ledger.Within{vm}, Period: ledger.MonthPeriod(dec), By: ledger.ByResource})
	if len(lines) != 1 || lines[0].Entity != "azure_resource:web-01" {
		t.Fatalf("named on landing: %+v", lines)
	}
}

func TestLeadIsHeldByOneCopy(t *testing.T) {
	ctx := context.Background()
	url := ledgertest.URL(t)
	a, err := ledger.Open(ctx, ledger.Options{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := ledger.Open(ctx, ledger.Options{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if got, err := a.Lead(ctx); err != nil || !got {
		t.Fatalf("the first copy leads: %v %v", got, err)
	}
	if got, _ := b.Lead(ctx); got {
		t.Fatal("two copies lead")
	}
	if got, _ := a.Lead(ctx); !got {
		t.Fatal("the leader lost its lead")
	}
}
