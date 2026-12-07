package azure

import (
	"math"
	"os"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/ledger"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const sub = "/subscriptions/11111111-1111-1111-1111-111111111111"

func TestShapeDetailsMapsAMonthToFocusRows(t *testing.T) {
	oct, _ := ledger.ParseMonth("2026-10")
	got, err := ShapeDetails([][]byte{read(t, "final-actual.csv")}, [][]byte{read(t, "final-amortized.csv")}, oct, time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Final {
		t.Fatal("every line names its invoice and the month ended, so it is final")
	}
	if len(got.Rows) != 3 {
		t.Fatalf("rows: %d, want the two storage lines folded, the covered VM, and the purchase: %+v", len(got.Rows), got.Rows)
	}
	st := got.Rows[0]
	if st.ResourceID != sub+"/resourcegroups/rg-shared/providers/microsoft.storage/storageaccounts/stshared" || st.GroupID != sub+"/resourcegroups/rg-shared" || st.SubAccountID != sub {
		t.Fatalf("storage ids: %+v", st)
	}
	if st.ServiceName != "Storage" || st.SkuMeter != "Tiered Block Blob LRS Data Stored" || st.PricingUnit != "1 GB/Month" || st.ChargeFrequency != "Usage-Based" || st.ResourceName != "stshared" {
		t.Fatalf("storage meter: %+v", st)
	}
	if st.ConsumedQuantity != 15 || math.Abs(st.BilledCost-0.3) > 1e-9 || math.Abs(st.EffectiveCost-0.3) > 1e-9 || st.ContractedUnitPrice != 0.02 {
		t.Fatalf("storage amounts: %+v", st)
	}
	var vm, purchase ledger.Row
	for _, r := range got.Rows[1:] {
		if r.ChargeCategory == "Purchase" {
			purchase = r
		} else {
			vm = r
		}
	}
	if vm.BilledCost != 0 || vm.EffectiveCost != 1 || vm.ConsumedQuantity != 24 || vm.CommitmentDiscountType != "Reservation" || vm.CommitmentDiscountID == "" {
		t.Fatalf("a covered VM bills nothing and carries its amortized share: %+v", vm)
	}
	if purchase.BilledCost != 30 || purchase.EffectiveCost != 0 || purchase.ResourceID != sub || purchase.GroupID != "" || purchase.ChargeFrequency != "Recurring" {
		t.Fatalf("a reservation's purchase bills the account and is not amortized again: %+v", purchase)
	}
}

func TestShapeDetailsKeepsAMonthOpenUntilItsInvoice(t *testing.T) {
	nov, _ := ledger.ParseMonth("2026-11")
	got, err := ShapeDetails([][]byte{read(t, "open-actual.csv")}, nil, nov, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if got.Final || len(got.Rows) != 1 {
		t.Fatalf("a line with no invoice keeps the month open: %+v", got)
	}
	oct, _ := ledger.ParseMonth("2026-10")
	got, _ = ShapeDetails([][]byte{read(t, "final-actual.csv")}, nil, oct, time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC))
	if got.Final {
		t.Fatal("a month that has not ended is never final")
	}
	got, _ = ShapeDetails(nil, nil, oct, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if got.Final {
		t.Fatal("an empty month names no invoice, so it is not final")
	}
}

func TestParseDetailsRefusesAReportWithoutItsColumns(t *testing.T) {
	if _, err := parseDetails([]byte("a,b\n1,2\n")); err == nil {
		t.Fatal("a report with no date or cost column was read")
	}
}
