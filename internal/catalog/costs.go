package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/orchard-suite/platformkit/v3/orrery"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/explain"
	"github.com/orchard-suite/tally/internal/ledger"
)

// The fields tally writes on each account's entity, under the catalog's
// money names: a whole count of cents.
const (
	LastMonthField      = "cost_last_month_cents"
	MonthToDateField    = "cost_month_to_date_cents"
	MonthlyAverageField = "cost_monthly_average_cents"
	CostUpdatedField    = "cost_updated"
	ForecastField       = "cost_forecast_cents"
	ForecastLowField    = "cost_forecast_low_cents"
	ForecastHighField   = "cost_forecast_high_cents"
	// CostScope is the scope of tally's cost runs on the hub.
	CostScope = "tally-cost"
)

// Costs is the catalog as the cost ledger reads and writes it: it maps
// each provider id to the entity that holds it in a field (resource_id
// unless COST_CATALOG_FIELD names another) on the blueprints
// COST_CATALOG_BLUEPRINTS lists, finds a program's entities, and writes
// each account's summary onto its entity in enrich mode.
type Costs struct {
	reader     *orrery.Client
	writer     *orrery.Client
	blueprints []string
	field      string
	budget     string
	writes     Writes
	inst       *collect.Instruments
	log        *slog.Logger
	offered    map[string]bool
}

// Writes is which groups of cost fields the ledger writes onto an
// account's entity. Actuals are the last month, this month so far, and
// the monthly average; the forecast is this month's, with its range.
// cost_updated goes with either.
type Writes struct {
	Actuals  bool
	Forecast bool
}

// AllWrites is what an estate that names no groups gets.
var AllWrites = Writes{Actuals: true, Forecast: true}

// ParseWrites reads COST_CATALOG_WRITE: groups (actuals, forecast),
// comma-separated. Unset writes both; empty or none writes neither.
func ParseWrites(value string, set bool) (Writes, error) {
	if !set {
		return AllWrites, nil
	}
	var w Writes
	for _, g := range strings.Split(value, ",") {
		switch g = strings.ToLower(strings.TrimSpace(g)); g {
		case "", "none":
		case "actuals":
			w.Actuals = true
		case "forecast":
			w.Forecast = true
		default:
			return Writes{}, fmt.Errorf("COST_CATALOG_WRITE: %q is not actuals, forecast, or none", g)
		}
	}
	return w, nil
}

// None is true when no cost field is written.
func (w Writes) None() bool { return !w.Actuals && !w.Forecast }

// CostsFromEnv builds it from ORRERY_URL, ORRERY_READ_TOKEN, and
// COST_CATALOG_BLUEPRINTS, or nil when any is unset. ORRERY_TOKEN, a
// source token, lets it write the summaries too, the groups
// COST_CATALOG_WRITE names.
func CostsFromEnv(log *slog.Logger, inst *collect.Instruments) (*Costs, error) {
	value, set := os.LookupEnv("COST_CATALOG_WRITE")
	writes, err := ParseWrites(value, set)
	if err != nil {
		return nil, err
	}
	base, read := os.Getenv("ORRERY_URL"), os.Getenv("ORRERY_READ_TOKEN")
	var blueprints []string
	for _, b := range strings.Split(os.Getenv("COST_CATALOG_BLUEPRINTS"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			blueprints = append(blueprints, b)
		}
	}
	if base == "" || read == "" || len(blueprints) == 0 {
		log.Info("cost catalog off", "reason", "ORRERY_URL, ORRERY_READ_TOKEN, and COST_CATALOG_BLUEPRINTS are not all set")
		return nil, nil
	}
	c := &Costs{reader: orrery.New(base, read, orrery.WithLogger(log)), blueprints: blueprints, field: "resource_id", budget: "budget_month_cents", writes: writes, inst: inst, log: log, offered: map[string]bool{}}
	if f := os.Getenv("COST_CATALOG_FIELD"); f != "" {
		c.field = f
	}
	if f := os.Getenv("COST_BUDGET_FIELD"); f != "" {
		c.budget = f
	}
	switch token := os.Getenv("ORRERY_TOKEN"); {
	case token == "":
		log.Info("cost summaries not written", "reason", "ORRERY_TOKEN is unset")
	case writes.None():
		log.Info("cost summaries not written", "reason", "COST_CATALOG_WRITE names no fields")
	default:
		c.writer = orrery.New(base, token, orrery.WithLogger(log))
		log.Info("cost summaries written", "actuals", writes.Actuals, "forecast", writes.Forecast)
	}
	return c, nil
}

// Writes is which cost fields it writes onto the catalog: none without a
// source token.
func (c *Costs) Writes() Writes {
	if c.writer == nil {
		return Writes{}
	}
	return c.writes
}

// IDs maps each provider id to its entity.
func (c *Costs) IDs(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	for _, b := range c.blueprints {
		records, err := c.reader.Entities(ctx, orrery.Query{Blueprint: b})
		c.inst.Upstream(ctx, Upstream, outcome(err))
		if err != nil {
			return nil, err
		}
		for _, r := range records {
			if id := strings.ToLower(strings.TrimSuffix(r.String(c.field), "/")); id != "" {
				out[id] = r.Blueprint + ":" + r.Key
			}
		}
	}
	return out, nil
}

// Program lists the entities on the cost blueprints that relate to the
// program, either way.
func (c *Costs) Program(ctx context.Context, key string) ([]string, error) {
	filter, _ := json.Marshal(map[string]string{"relatedTo": "program:" + key})
	var out []string
	for _, b := range c.blueprints {
		var page struct {
			Entities []orrery.Record `json:"entities"`
		}
		v := url.Values{"blueprint": {b}, "limit": {"2000"}, "filter": {string(filter)}}
		err := c.reader.Call(ctx, "GET", "/v1/entities?"+v.Encode(), nil, &page)
		c.inst.Upstream(ctx, Upstream, outcome(err))
		if err != nil {
			return nil, fmt.Errorf("program %s: %w", key, err)
		}
		for _, r := range page.Entities {
			out = append(out, r.Blueprint+":"+r.Key)
		}
	}
	return out, nil
}

// page is what tally reads of one entity: its fields and the activity
// logs that read the writes to its kind of thing.
type page struct {
	Fields    map[string]json.RawMessage `json:"fields"`
	WriteLogs []struct {
		Source     string     `json:"source"`
		LastReadAt *time.Time `json:"lastReadAt"`
	} `json:"writeLogs"`
}

// entity reads one entity; found is false when the catalog does not hold
// it.
func (c *Costs) entity(ctx context.Context, entity string) (page, bool, error) {
	var p page
	blueprint, key, ok := strings.Cut(entity, ":")
	if !ok {
		return p, false, nil
	}
	err := c.reader.Call(ctx, "GET", "/v1/entities/"+url.PathEscape(blueprint)+"/"+url.PathEscape(key), nil, &p)
	c.inst.Upstream(ctx, Upstream, outcome(err))
	var status *orrery.APIError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return p, false, nil
	}
	return p, err == nil, err
}

// Budget reads an entity's monthly budget from the field COST_BUDGET_FIELD
// names (budget_month_cents), a whole count of cents, in major units. An
// entity the catalog does not hold, or one with no budget, has none.
func (c *Costs) Budget(ctx context.Context, entity string) (string, float64, bool, error) {
	p, found, err := c.entity(ctx, entity)
	if err != nil || !found {
		return c.budget, 0, false, err
	}
	var cents *float64
	if json.Unmarshal(p.Fields[c.budget], &cents) != nil || cents == nil {
		return c.budget, 0, false, nil
	}
	return c.budget, *cents / 100, true, nil
}

// Logs lists the activity logs the catalog says read the writes to an
// entity's kind of thing, and when each last read. None, or an entity the
// catalog does not hold, is unwatched: never unchanged.
func (c *Costs) Logs(ctx context.Context, entity string) ([]explain.Log, error) {
	p, found, err := c.entity(ctx, entity)
	if err != nil || !found {
		return nil, err
	}
	out := make([]explain.Log, 0, len(p.WriteLogs))
	for _, l := range p.WriteLogs {
		out = append(out, explain.Log{Source: l.Source, LastRead: l.LastReadAt})
	}
	return out, nil
}

// SummaryEntities shapes the groups w names of each account's summary and
// this month's forecast into an enrich write on the entity that holds the
// account, skipping an account the catalog does not hold. An account with
// no forecast writes none, and with only the forecast written, no write
// at all: cost_updated says when what was written was written.
func SummaryEntities(w Writes, summaries []ledger.Summary, forecasts map[string]ledger.Forecast, entityOf map[string]string, at time.Time) []orrery.Entity {
	var out []orrery.Entity
	for _, s := range summaries {
		e := entityOf[s.Account]
		blueprint, key, ok := strings.Cut(e, ":")
		if !ok {
			continue
		}
		fields := map[string]any{}
		if w.Actuals {
			fields[LastMonthField] = ledger.Cents(s.LastMonth)
			fields[MonthToDateField] = ledger.Cents(s.MonthToDate)
			fields[MonthlyAverageField] = ledger.Cents(s.MonthlyAverage)
		}
		if f, ok := forecasts[s.Account]; w.Forecast && ok && f.Through != nil {
			fields[ForecastField] = ledger.Cents(f.Forecast)
			fields[ForecastLowField] = ledger.Cents(f.Low)
			fields[ForecastHighField] = ledger.Cents(f.High)
		}
		if len(fields) == 0 {
			continue
		}
		fields[CostUpdatedField] = at.UTC().Format(time.RFC3339)
		out = append(out, orrery.Entity{Blueprint: blueprint, Key: key, Fields: fields})
	}
	return out
}

func money(title, description, currency string) map[string]any {
	return map[string]any{"type": "number", "title": title, "description": description,
		"format": map[string]any{"kind": "currency", "currency": currency, "minor": true}}
}

// CostFields are the fields tally offers on an account's blueprint: only
// those of the groups w names, so the hub shows no field nobody fills.
func CostFields(w Writes, currency string) map[string]any {
	out := map[string]any{}
	if w.Actuals {
		out[LastMonthField] = money("Cost last month", "Last month's effective (amortized) cost, from the provider's cost rows. Written by tally.", currency)
		out[MonthToDateField] = money("Cost this month", "This month's effective cost so far. Written by tally.", currency)
		out[MonthlyAverageField] = money("Average monthly cost", "The average effective cost of the whole months of the last year. Written by tally.", currency)
	}
	if w.Forecast {
		out[ForecastField] = money("Cost forecast this month", "This month's effective cost forecast to its end: fixed charges as billed, usage at its last week's run rate. Written by tally.", currency)
		out[ForecastLowField] = money("Cost forecast, low", "The low end of the forecast's range. Written by tally.", currency)
		out[ForecastHighField] = money("Cost forecast, high", "The high end of the forecast's range. Written by tally.", currency)
	}
	if len(out) > 0 {
		out[CostUpdatedField] = map[string]any{"type": "datetime", "title": "Cost updated", "description": "When tally last wrote the account's cost fields."}
	}
	return out
}

// Write offers the fields on each blueprint written and writes the
// entities in enrich mode: tally never creates an account.
func (c *Costs) Write(ctx context.Context, entities []orrery.Entity, fields map[string]any, at time.Time) error {
	if c.writer == nil || len(entities) == 0 {
		return nil
	}
	for _, e := range entities {
		if c.offered[e.Blueprint] {
			continue
		}
		_, err := c.writer.OfferBlueprints(ctx, []orrery.Blueprint{{"id": e.Blueprint, "title": e.Blueprint, "fields": fields}})
		c.inst.Upstream(ctx, Upstream, outcome(err))
		if err != nil {
			return fmt.Errorf("offer %s fields: %w", e.Blueprint, err)
		}
		c.offered[e.Blueprint] = true
	}
	res, err := c.writer.Incremental(ctx, CostScope, func(add func(orrery.Entity) error) error {
		for _, e := range entities {
			if err := add(e); err != nil {
				return err
			}
		}
		return nil
	}, orrery.EnrichOnly(), orrery.RunObservedAt(at))
	c.inst.Upstream(ctx, Upstream, outcome(err))
	if err != nil {
		return err
	}
	c.log.InfoContext(ctx, "account costs written", "accounts", len(entities), "updated", res.Counts.Updated, "unchanged", res.Counts.Unchanged, "rejected", res.Counts.Rejected)
	return nil
}
