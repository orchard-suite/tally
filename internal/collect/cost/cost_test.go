package cost

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/events"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/ledger"
	"github.com/orchard-suite/tally/internal/ledger/ledgertest"
)

func TestMain(m *testing.M) { os.Exit(ledgertest.Main(m)) }

const acct = "/subscriptions/11111111-1111-1111-1111-111111111111"

// cloud closes every month before the current one.
type cloud struct{ reads []string }

func (c *cloud) Provider() string { return "azure" }
func (c *cloud) Accounts(context.Context) ([]ledger.Account, error) {
	return []ledger.Account{{ID: acct}}, nil
}
func (c *cloud) Read(_ context.Context, _ ledger.Account, m ledger.Month, now time.Time) (ledger.Read, error) {
	c.reads = append(c.reads, m.String())
	r := ledger.Row{Provider: "azure", SubAccountID: acct, Day: m.Time, ResourceID: acct + "/resourcegroups/rg-app/x", GroupID: acct + "/resourcegroups/rg-app",
		ServiceName: "Compute", SkuID: "m1", SkuMeter: "D2s", ChargeCategory: "Usage", ChargeFrequency: "Usage-Based", PricingUnit: "Hour",
		ConsumedQuantity: 10, BilledCost: 1, EffectiveCost: 1, BillingCurrency: "USD"}
	return ledger.Read{Rows: []ledger.Row{r}, Final: m.Before(ledger.MonthOf(now).Time)}, nil
}

func TestRoundFillsMonthsAndSendsEachCloseOnce(t *testing.T) {
	ctx := context.Background()
	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := &cloud{}
	broker := &events.MemorySender{}
	c := New(ledgertest.Open(t), []ledger.Source{src}, nil, broker, log, inst)
	c.now = func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) }
	if err := c.Round(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(src.reads); got != 5 {
		t.Fatalf("the first round reads this month, last month, and three older: %v", src.reads)
	}
	c.SendWaiting(ctx)
	if len(broker.Sent) != 4 {
		t.Fatalf("four months closed, four events: %d", len(broker.Sent))
	}
	e := broker.Sent[0]
	var data PeriodClosed
	if e.Type != EventType || e.Subject != acct || e.Decode(&data) != nil || data.Month == "" || data.Account != acct || data.Billed <= 0 || data.Currency != "USD" {
		t.Fatalf("event: %+v %+v", e, data)
	}
	src.reads = nil
	if err := c.Round(ctx); err != nil {
		t.Fatal(err)
	}
	if src.reads[0] != "2026-12" || len(src.reads) != 4 {
		t.Fatalf("the second round reads this month and the next three missing ones, not the final ones: %v", src.reads)
	}
	c.SendWaiting(ctx)
	if len(broker.Sent) != 7 {
		t.Fatalf("each close is sent once: %d", len(broker.Sent))
	}
}
