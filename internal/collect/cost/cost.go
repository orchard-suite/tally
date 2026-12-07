// Package cost is the cost collector: it keeps each cloud account's cost
// as daily rows in the ledger (ORC-4015). Each round, the copy that holds
// the ledger's lead reads every account's open months from its source,
// names each row's catalog entity, drops rows older than the ledger
// keeps, and writes each account's summary onto its entity. Between
// rounds it hands the events the ledger saved to the estate's broker.
package cost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/orchard-suite/platformkit/v3/events"
	"github.com/orchard-suite/platformkit/v3/events/servicebus"

	"github.com/orchard-suite/tally/internal/catalog"
	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/azure"
	"github.com/orchard-suite/tally/internal/ledger"
)

// EventType is the event sent when a provider closes an account's month.
const EventType = "cost.period_closed"

// PeriodClosed is the event's data.
type PeriodClosed struct {
	Provider  string  `json:"provider"`
	Account   string  `json:"account"`
	Entity    string  `json:"entity,omitempty"`
	Month     string  `json:"month"`
	Billed    float64 `json:"billed_cost"`
	Effective float64 `json:"effective_cost"`
	Currency  string  `json:"currency"`
	Rows      int     `json:"rows"`
}

// Collector is the cost collector.
type Collector struct {
	store    *ledger.Store
	sources  []ledger.Source
	catalog  *catalog.Costs
	sender   events.Sender
	interval time.Duration
	keep     int
	// perRound is the most months older than last month read for one
	// account in a round, so a first fill spreads over several.
	perRound int
	log      *slog.Logger
	inst     *collect.Instruments
	// Extra, when set, adds fields to each account's catalog write, such
	// as its forecast.
	Extra func(ctx context.Context, s ledger.Summary) (map[string]any, error)
	// ExtraFields are the fields Extra writes, offered with the rest.
	ExtraFields func(currency string) map[string]any
	now         func() time.Time

	unmapped, mapped, waiting atomic.Int64
}

// FromEnv builds the collector with COST_DATABASE_URL, or nil without it.
// COST_DATABASE_AUTH=azure signs in to the database as the pod's Azure
// identity. COST_BROKER=servicebus with COST_BROKER_NAMESPACE and
// COST_BROKER_TOPIC sends its events to a Service Bus topic; without a
// broker they wait in the ledger.
func FromEnv(ctx context.Context, log *slog.Logger, inst *collect.Instruments, sources []ledger.Source, cat *catalog.Costs) (*Collector, error) {
	url := os.Getenv("COST_DATABASE_URL")
	if url == "" {
		log.Info("cost collector off: COST_DATABASE_URL is not set")
		return nil, nil
	}
	if len(sources) == 0 {
		return nil, errors.New("cost: COST_DATABASE_URL is set but no cloud is: set COST_AZURE=on")
	}
	opts := ledger.Options{URL: url}
	switch auth := os.Getenv("COST_DATABASE_AUTH"); auth {
	case "", "password":
	case "azure":
		id, err := azure.FromIdentityEnv()
		if err != nil {
			return nil, fmt.Errorf("COST_DATABASE_AUTH=azure: %w", err)
		}
		opts.Password = azure.Tokens(id, azure.PostgresAudience)
	default:
		return nil, fmt.Errorf("COST_DATABASE_AUTH %q: want password or azure", auth)
	}
	store, err := ledger.Open(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("cost ledger: %w", err)
	}
	keep := 13
	if v := os.Getenv("COST_KEEP_MONTHS"); v != "" {
		if keep, err = strconv.Atoi(v); err != nil || keep < 13 {
			return nil, fmt.Errorf("COST_KEEP_MONTHS %q: want a number of months, 13 or more", v)
		}
	}
	var sender events.Sender
	switch b := os.Getenv("COST_BROKER"); b {
	case "":
		log.Info("cost events wait in the ledger: COST_BROKER is not set")
	case "servicebus":
		id, err := azure.FromIdentityEnv()
		if err != nil {
			return nil, fmt.Errorf("COST_BROKER=servicebus: %w", err)
		}
		if sender, err = servicebus.OpenSender(servicebus.Target{Namespace: os.Getenv("COST_BROKER_NAMESPACE"), Topic: os.Getenv("COST_BROKER_TOPIC")}, azure.Credential(id)); err != nil {
			return nil, fmt.Errorf("COST_BROKER: %w", err)
		}
	default:
		return nil, fmt.Errorf("COST_BROKER %q: want servicebus", b)
	}
	c := New(store, sources, cat, sender, log, inst)
	c.interval = collect.Interval(os.Getenv("COST_INTERVAL"), 6*time.Hour)
	c.keep = keep
	return c, c.register()
}

// New builds the collector on a store.
func New(store *ledger.Store, sources []ledger.Source, cat *catalog.Costs, sender events.Sender, log *slog.Logger, inst *collect.Instruments) *Collector {
	return &Collector{store: store, sources: sources, catalog: cat, sender: sender, interval: 6 * time.Hour, keep: 13, perRound: 3, log: log, inst: inst, now: time.Now}
}

// Store is the ledger the collector fills.
func (c *Collector) Store() *ledger.Store { return c.store }

func (c *Collector) Name() string            { return "cost" }
func (c *Collector) Interval() time.Duration { return c.interval }

func (c *Collector) Run(ctx context.Context, done func(ok bool)) error {
	go c.send(ctx)
	return collect.Every(ctx, c.Name(), c.interval, c.log, done, c.Round)
}

// Round reads, names, prunes, and publishes, on the copy that leads.
func (c *Collector) Round(ctx context.Context) error {
	lead, err := c.store.Lead(ctx)
	if err != nil {
		return fmt.Errorf("lead: %w", err)
	}
	if !lead {
		c.log.InfoContext(ctx, "cost round skipped", "reason", "another copy leads")
		return nil
	}
	now := c.now().UTC()
	var ids map[string]string
	if c.catalog != nil {
		if ids, err = c.catalog.IDs(ctx); err != nil {
			return fmt.Errorf("catalog ids: %w", err)
		}
		mapped, unmapped, err := c.store.Resolve(ctx, ids, now)
		if err != nil {
			return fmt.Errorf("resolve: %w", err)
		}
		c.mapped.Store(int64(mapped))
		c.unmapped.Store(int64(unmapped))
	}
	var errs []error
	for _, src := range c.sources {
		if err := c.readSource(ctx, src, ids, now); err != nil {
			errs = append(errs, err)
		}
	}
	oldest := ledger.MonthOf(now).AddDate(0, -c.keep, 0)
	if n, err := c.store.Prune(ctx, oldest); err != nil {
		errs = append(errs, err)
	} else if n > 0 {
		c.log.InfoContext(ctx, "cost rows pruned", "rows", n, "before", oldest.Format("2006-01"))
	}
	if c.catalog != nil && len(errs) == 0 {
		if err := c.publish(ctx, ids, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// readSource reads each account's months that are not final: this month,
// last month, and up to perRound older ones, newest first, so a first
// fill spreads over several rounds.
func (c *Collector) readSource(ctx context.Context, src ledger.Source, ids map[string]string, now time.Time) error {
	accounts, err := src.Accounts(ctx)
	if err != nil {
		return fmt.Errorf("%s accounts: %w", src.Provider(), err)
	}
	for _, acct := range accounts {
		known, err := c.store.Months(ctx, acct.ID)
		if err != nil {
			return err
		}
		final := map[ledger.Month]bool{}
		for _, m := range known {
			final[m.Month] = m.Final
		}
		current := ledger.MonthOf(now)
		older := 0
		for i := 0; i < c.keep; i++ {
			m := ledger.Month{Time: current.AddDate(0, -i, 0)}
			if final[m] {
				continue
			}
			if i >= 2 {
				if older >= c.perRound {
					break
				}
				older++
			}
			read, err := src.Read(ctx, acct, m, now)
			if err != nil {
				return fmt.Errorf("%s %s: %w", acct.ID, m, err)
			}
			st, err := c.store.ReplaceMonth(ctx, src.Provider(), acct.ID, m, read.Rows, read.Final, now, c.closed(ids, read.Rows))
			if err != nil {
				return err
			}
			c.log.InfoContext(ctx, "cost month read", "provider", src.Provider(), "account", acct.ID, "month", m.String(), "rows", st.Rows, "final", st.Final)
		}
	}
	return nil
}

// closed builds the event a month's close saves with it.
func (c *Collector) closed(ids map[string]string, rows []ledger.Row) func(ledger.MonthState) (ledger.Closed, error) {
	return func(st ledger.MonthState) (ledger.Closed, error) {
		data := PeriodClosed{Provider: st.Provider, Account: st.Account, Entity: ids[st.Account], Month: st.Month.String(), Rows: st.Rows}
		for _, r := range rows {
			data.Billed += r.BilledCost
			data.Effective += r.EffectiveCost
			if data.Currency == "" {
				data.Currency = r.BillingCurrency
			}
		}
		data.Billed = math.Round(data.Billed*1e6) / 1e6
		data.Effective = math.Round(data.Effective*1e6) / 1e6
		e, err := events.New(st.Account+"/"+st.Month.String(), collect.Service, EventType, st.Account, *st.FinalAt,
			events.Suite{Actor: "system:" + collect.Service, Authority: "system:" + collect.Service, Cause: st.Provider + ":invoice", Effects: []string{st.Account}}, data)
		if err != nil {
			return ledger.Closed{}, err
		}
		body, err := json.Marshal(e)
		return ledger.Closed{Key: e.Key().String(), Body: body}, err
	}
}

// send hands the saved events to the broker every half minute, on the
// copy that leads, until the broker takes each one.
func (c *Collector) send(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		if n, err := c.store.WaitingCount(ctx); err == nil {
			c.waiting.Store(n)
		}
		if c.sender != nil {
			if lead, err := c.store.Lead(ctx); err == nil && lead {
				c.sendWaiting(ctx)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SendWaiting sends what the ledger saved, oldest first, and stops at
// the first event the broker refuses, to try it again next time.
func (c *Collector) SendWaiting(ctx context.Context) { c.sendWaiting(ctx) }

func (c *Collector) sendWaiting(ctx context.Context) {
	waiting, err := c.store.Outbox(ctx, 50)
	if err != nil {
		c.log.WarnContext(ctx, "cost events not read", "error", err)
		return
	}
	for _, w := range waiting {
		e, err := events.Parse(w.Body)
		if err == nil {
			err = c.sender.Send(ctx, e)
		}
		if serr := c.store.Sent(ctx, w.ID, c.now(), err); serr != nil {
			c.log.WarnContext(ctx, "cost event not marked", "key", w.Key, "error", serr)
		}
		if err != nil {
			c.inst.Upstream(ctx, "broker", collect.Failed)
			c.log.WarnContext(ctx, "cost event not sent", "key", w.Key, "error", err)
			return
		}
		c.inst.Upstream(ctx, "broker", collect.OK)
		c.log.InfoContext(ctx, "cost event sent", "key", w.Key, "type", e.Type)
	}
}

// publish writes each account's summary onto its catalog entity.
func (c *Collector) publish(ctx context.Context, ids map[string]string, now time.Time) error {
	current := ledger.MonthOf(now)
	months, err := c.store.AccountMonths(ctx, ledger.Month{Time: current.AddDate(-1, 0, 0)})
	if err != nil {
		return err
	}
	summaries := ledger.Summaries(months, current)
	extra := map[string]map[string]any{}
	currency := "USD"
	for _, s := range summaries {
		if s.Currency != "" {
			currency = s.Currency
		}
		if c.Extra != nil {
			if extra[s.Account], err = c.Extra(ctx, s); err != nil {
				return err
			}
		}
	}
	fields := catalog.CostFields(currency)
	if c.ExtraFields != nil {
		for k, v := range c.ExtraFields(currency) {
			fields[k] = v
		}
	}
	return c.catalog.Write(ctx, catalog.SummaryEntities(summaries, ids, extra, now), fields, now)
}

func (c *Collector) register() error {
	m := collect.Meter()
	rows, err := m.Int64ObservableGauge("tally.cost.rows", metric.WithDescription("Cost rows the ledger holds, by whether the catalog holds the thing they bill."))
	if err != nil {
		return err
	}
	waiting, err := m.Int64ObservableGauge("tally.cost.events.waiting", metric.WithDescription("Cost events saved and not yet taken by the broker."))
	if err != nil {
		return err
	}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(rows, c.mapped.Load(), metric.WithAttributes(attribute.Bool("mapped", true)))
		o.ObserveInt64(rows, c.unmapped.Load(), metric.WithAttributes(attribute.Bool("mapped", false)))
		o.ObserveInt64(waiting, c.waiting.Load())
		return nil
	}, rows, waiting)
	return err
}
