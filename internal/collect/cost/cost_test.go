package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/events"
	"github.com/orchard-suite/platformkit/v3/orrery"

	"github.com/orchard-suite/tally/internal/catalog"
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

// fleet is a cloud of several accounts; an account in fail refuses every
// read, and one in slow waits until its read's time runs out. onRead, when
// set, is called with each account before its read.
type fleet struct {
	ids        []string
	fail, slow map[string]bool
	onRead     func(account string)
	mu         sync.Mutex
	reads      []string
}

func (f *fleet) Provider() string { return "azure" }
func (f *fleet) Accounts(context.Context) ([]ledger.Account, error) {
	var out []ledger.Account
	for _, id := range f.ids {
		out = append(out, ledger.Account{ID: id})
	}
	return out, nil
}
func (f *fleet) Read(ctx context.Context, a ledger.Account, m ledger.Month, now time.Time) (ledger.Read, error) {
	f.mu.Lock()
	f.reads = append(f.reads, a.ID+" "+m.String())
	f.mu.Unlock()
	if f.onRead != nil {
		f.onRead(a.ID)
	}
	if f.fail[a.ID] {
		return ledger.Read{}, errors.New("ActualCost: refused")
	}
	if f.slow[a.ID] {
		<-ctx.Done()
		return ledger.Read{}, ctx.Err()
	}
	r := ledger.Row{Provider: "azure", SubAccountID: a.ID, Day: m.Time, ResourceID: a.ID + "/resourcegroups/rg-app/x", GroupID: a.ID + "/resourcegroups/rg-app",
		ServiceName: "Compute", SkuID: "m1", SkuMeter: "D2s", ChargeCategory: "Usage", ChargeFrequency: "Usage-Based", PricingUnit: "Hour",
		ConsumedQuantity: 10, BilledCost: 1, EffectiveCost: 1, BillingCurrency: "USD"}
	return ledger.Read{Rows: []ledger.Row{r}, Final: m.Before(ledger.MonthOf(now).Time)}, nil
}

// hub is a catalog that holds every account and keeps what was written.
type hub struct{ written []string }

func (h *hub) IDs(context.Context) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range []string{"a1", "a2", "a3"} {
		out[sub(id)] = "cloud_account:" + id
	}
	return out, nil
}
func (h *hub) Writes() catalog.Writes { return catalog.AllWrites }
func (h *hub) Write(_ context.Context, es []orrery.Entity, _ map[string]any, _ time.Time) error {
	for _, e := range es {
		if _, ok := e.Fields[catalog.ForecastField]; !ok {
			return errors.New(e.Key + " has no forecast")
		}
		h.written = append(h.written, e.Key)
	}
	return nil
}

func sub(id string) string { return "/subscriptions/" + id }

func fleetCollector(t *testing.T, src *fleet, cat Catalog, logs io.Writer) *Collector {
	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	c := New(ledgertest.Open(t), []ledger.Source{src}, cat, nil, slog.New(slog.NewJSONHandler(logs, nil)), inst)
	c.now = func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) }
	return c
}

func TestRoundPublishesEveryAccountThatReadWhenAnotherFails(t *testing.T) {
	src := &fleet{ids: []string{sub("a1"), sub("a2"), sub("a3")}}
	cat := &hub{}
	var logs bytes.Buffer
	c := fleetCollector(t, src, cat, &logs)
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	src.fail, cat.written = map[string]bool{sub("a2"): true}, nil
	err := c.Round(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("the round still reports the account that failed: %v", err)
	}
	if !slices.Equal(cat.written, []string{"a1", "a3"}) {
		t.Fatalf("every account that read gets its forecast, the failed one keeps its old values: %v", cat.written)
	}
	line := published(t, logs.String())
	if line["published"] != 2.0 || line["skipped_failed"] != 1.0 {
		t.Fatalf("published line: %v", line)
	}
}

func TestRoundPublishesEachAccountOnceItsMonthsRead(t *testing.T) {
	src := &fleet{ids: []string{sub("a1"), sub("a2"), sub("a3")}}
	cat := &hub{}
	var logs bytes.Buffer
	c := fleetCollector(t, src, cat, &logs)
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	src.fail, cat.written = map[string]bool{sub("a2"): true}, nil
	seen := map[string][]string{}
	src.onRead = func(id string) {
		if _, ok := seen[id]; !ok {
			seen[id] = slices.Clone(cat.written)
		}
	}
	err := c.Round(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("the round still reports the account that failed: %v", err)
	}
	if !slices.Equal(seen[sub("a2")], []string{"a1"}) {
		t.Fatalf("a1 is published before a2 starts reading: %v", seen[sub("a2")])
	}
	if !slices.Equal(seen[sub("a3")], []string{"a1"}) {
		t.Fatalf("a1 is published before a3 starts reading, and failed a2 is not: %v", seen[sub("a3")])
	}
	if !slices.Equal(cat.written, []string{"a1", "a3"}) {
		t.Fatalf("each account that read is published once, a3 after a2 failed: %v", cat.written)
	}
	if line := published(t, logs.String()); line["published"] != 2.0 || line["skipped_failed"] != 1.0 || line["skipped_unread"] != 0.0 {
		t.Fatalf("published line: %v", line)
	}
}

func TestRoundThatRunsOutOfTimePublishesWhatItRead(t *testing.T) {
	src := &fleet{ids: []string{sub("a1"), sub("a2"), sub("a3")}, slow: map[string]bool{sub("a2"): true}}
	cat := &hub{}
	var logs bytes.Buffer
	c := fleetCollector(t, src, cat, &logs)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Round(ctx); err != nil {
		t.Fatalf("a round that runs out of reading time is not a failure: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("the round kept no time to publish")
	}
	if !slices.Equal(cat.written, []string{"a1"}) {
		t.Fatalf("the account read before time ran out is published: %v", cat.written)
	}
	if line := published(t, logs.String()); line["published"] != 1.0 || line["reading_stopped"] != true {
		t.Fatalf("published line: %v", line)
	}
	months, err := c.store.Months(context.Background(), sub("a1"))
	if err != nil || len(months) != 5 {
		t.Fatalf("months read before the stop stay: %v %v", months, err)
	}

	src.slow, src.reads, cat.written = nil, nil, nil
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(src.reads[0], sub("a2")+" ") {
		t.Fatalf("the next round starts where reading stopped: %v", src.reads)
	}
	if !slices.Equal(cat.written, []string{"a2", "a3", "a1"}) {
		t.Fatalf("a whole round publishes every account once, in the order it reads them: %v", cat.written)
	}
}

// published is the last "cost accounts published" line in logs.
func published(t *testing.T, logs string) map[string]any {
	t.Helper()
	var last map[string]any
	for _, l := range strings.Split(strings.TrimSpace(logs), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "cost accounts published" {
			last = m
		}
	}
	if last == nil {
		t.Fatalf("no published line in %s", logs)
	}
	return last
}
