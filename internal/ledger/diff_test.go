package ledger

import (
	"math"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestDiffSplitsPriceFromQuantity(t *testing.T) {
	before := []Line{
		{Service: "Storage", Group: "/s/1/resourcegroups/rg-shared", Resource: "/r/st", Meter: "LRS", Unit: "GB", Currency: "USD", Quantity: 100, Effective: 2},
		{Service: "Compute", Group: "/s/1/resourcegroups/rg-app", Resource: "/r/vm", Meter: "D2s", Unit: "Hour", Currency: "USD", Quantity: 720, Effective: 72},
		{Service: "Support", Resource: "/s/1", Meter: "Plan", Currency: "USD", Effective: 29},
	}
	after := []Line{
		// Twice the data at the same price: all quantity.
		{Service: "Storage", Group: "/s/1/resourcegroups/rg-shared", Resource: "/r/st", Meter: "LRS", Unit: "GB", Currency: "USD", Quantity: 200, Effective: 4},
		// The same hours at a higher price: all price.
		{Service: "Compute", Group: "/s/1/resourcegroups/rg-app", Resource: "/r/vm", Meter: "D2s", Unit: "Hour", Currency: "USD", Quantity: 720, Effective: 108},
		// A fee with no quantity that went up: price.
		{Service: "Support", Resource: "/s/1", Meter: "Plan", Currency: "USD", Effective: 49},
		// A new resource: quantity, marked new.
		{Service: "Compute", Group: "/s/1/resourcegroups/rg-app", Resource: "/r/vm2", Meter: "D2s", Unit: "Hour", Currency: "USD", Quantity: 10, Effective: 1},
	}
	d := Diff(before, after, ByMeter, Effective)
	if !near(d.BeforeTotal, 103) || !near(d.AfterTotal, 162) || !near(d.Change, 59) || !near(d.PriceEffect+d.QuantityEffect, d.Change) {
		t.Fatalf("totals: %+v", d)
	}
	if !near(d.PriceEffect, 56) || !near(d.QuantityEffect, 3) {
		t.Fatalf("price %v quantity %v, want 56 and 3", d.PriceEffect, d.QuantityEffect)
	}
	if d.Lines[0].Resource != "/r/vm" || d.Lines[0].State != LineMoved || !near(d.Lines[0].PriceEffect, 36) || *d.Lines[0].BeforePrice != 0.1 || !near(*d.Lines[0].AfterPrice, 0.15) {
		t.Fatalf("largest first, by price: %+v", d.Lines[0])
	}
	var vm2 Change
	for _, l := range d.Lines {
		if l.Resource == "/r/vm2" {
			vm2 = l
		}
	}
	if vm2.State != LineNew || !near(vm2.QuantityEffect, 1) || vm2.PriceEffect != 0 {
		t.Fatalf("new line: %+v", vm2)
	}
}

func TestDiffRollsMetersUpToTheLevelAsked(t *testing.T) {
	before := []Line{
		{Service: "Compute", Group: "g1", Resource: "/r/a", Meter: "m", Unit: "Hour", Currency: "USD", Quantity: 10, Effective: 10},
		{Service: "Compute", Group: "g1", Resource: "/r/b", Meter: "m", Unit: "Hour", Currency: "USD", Quantity: 10, Effective: 10},
	}
	after := []Line{
		{Service: "Compute", Group: "g1", Resource: "/r/a", Meter: "m", Unit: "Hour", Currency: "USD", Quantity: 20, Effective: 20},
	}
	d := Diff(before, after, ByService, Effective)
	if len(d.Lines) != 0 || !near(d.Change, 0) {
		t.Fatalf("a service whose meters net out has no line: %+v", d.Lines)
	}
	after[0].Effective = 30
	d = Diff(before, after, ByService, Effective)
	if len(d.Lines) != 1 || d.Lines[0].Service != "Compute" || d.Lines[0].Resource != "" || !near(d.Lines[0].Change, 10) || d.Lines[0].BeforeQuantity != nil {
		t.Fatalf("one service, rolled up, with no quantity: %+v", d.Lines)
	}
	after[0].Effective = 20
	d = Diff(before, after, ByResource, Effective)
	if len(d.Lines) != 2 || d.Lines[0].State == d.Lines[1].State {
		t.Fatalf("one moved, one gone: %+v", d.Lines)
	}
}

func TestParseScopeTellsIdsApartByShape(t *testing.T) {
	for in, want := range map[string]Scope{
		"/subscriptions/ABC":                                   {ScopeAccount, "/subscriptions/abc"},
		"/subscriptions/abc/resourceGroups/RG-App/":            {ScopeGroup, "/subscriptions/abc/resourcegroups/rg-app"},
		"/subscriptions/abc/resourceGroups/rg/providers/x/y/z": {ScopeResource, "/subscriptions/abc/resourcegroups/rg/providers/x/y/z"},
		"azure_subscription:abc":                               {ScopeEntity, "azure_subscription:abc"},
		"program:comet":                                        {ScopeProgram, "comet"},
	} {
		got, err := ParseScope(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "comet", ":x"} {
		if _, err := ParseScope(bad); err == nil {
			t.Errorf("%q was read as a scope", bad)
		}
	}
}

func TestParsePeriodReadsMonthsAndRanges(t *testing.T) {
	p, err := ParsePeriod("2026-02")
	if err != nil || p.From.Day() != 1 || p.To.Month() != 3 || p.String() != "2026-02" {
		t.Fatalf("month: %+v %v", p, err)
	}
	p, err = ParsePeriod("2026-02-03..2026-02-09")
	if err != nil || p.To.Day() != 10 || p.String() != "2026-02-03..2026-02-09" {
		t.Fatalf("range: %+v %v", p, err)
	}
	if _, err := ParsePeriod("2026-02-09..2026-02-03"); err == nil {
		t.Fatal("a range that ends before it starts was read")
	}
}

func TestSummariesAverageWholeMonthsOfTheLastYear(t *testing.T) {
	cur, _ := ParseMonth("2026-12")
	var months []AccountMonth
	for i := 1; i <= 14; i++ {
		months = append(months, AccountMonth{Account: "a", Month: Month{cur.AddDate(0, -i, 0)}, Effective: float64(i), Currency: "USD", Final: true})
	}
	months = append(months, AccountMonth{Account: "a", Month: cur, Effective: 3.5, Currency: "USD"})
	s := Summaries(months, cur)
	if len(s) != 1 || s[0].LastMonth != 1 || !s[0].LastMonthFinal || s[0].MonthToDate != 3.5 || s[0].Months != 12 || !near(s[0].MonthlyAverage, 6.5) {
		t.Fatalf("summary: %+v", s)
	}
	if Cents(12.345) != 1235 || Cents(-0.015) != -2 {
		t.Fatal("cents round half away from zero")
	}
}
