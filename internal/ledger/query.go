package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The levels a cost splits by, coarse to fine. A meter is one meter on
// one resource.
const (
	ByService  = "service"
	ByGroup    = "group"
	ByResource = "resource"
	ByMeter    = "meter"
)

// Levels lists them.
var Levels = []string{ByService, ByGroup, ByResource, ByMeter}

// ParseLevel reads a level; empty is the meter.
func ParseLevel(s string) (string, error) {
	if s == "" {
		return ByMeter, nil
	}
	for _, l := range Levels {
		if s == l {
			return l, nil
		}
	}
	return "", fmt.Errorf("by %q: want service, group, resource, or meter", s)
}

// Line is a scope's cost over a period, or one day of it, at one level:
// only the fields the level names are set. Quantity and Unit are set at
// the meter level alone, where they share a unit.
type Line struct {
	Day          *time.Time `json:"day,omitempty"`
	Service      string     `json:"service,omitempty"`
	Group        string     `json:"group,omitempty"`
	Resource     string     `json:"resource,omitempty"`
	ResourceName string     `json:"resource_name,omitempty"`
	Entity       string     `json:"entity,omitempty"`
	Meter        string     `json:"meter,omitempty"`
	Unit         string     `json:"unit,omitempty"`
	Currency     string     `json:"currency"`
	Quantity     float64    `json:"quantity,omitempty"`
	Billed       float64    `json:"billed_cost"`
	Effective    float64    `json:"effective_cost"`
	// Usage is the part of Effective charged by use, as against fixed and
	// one-time charges.
	Usage float64 `json:"usage_cost"`
	// Commitments are the reservations and savings plans that covered it.
	Commitments []string `json:"commitments,omitempty"`
}

// Key names a line at its level across periods.
func (l Line) Key() string {
	return strings.Join([]string{l.Service, l.Group, l.Resource, l.Meter, l.Unit, l.Currency}, "\x00")
}

// Cost is the line's cost by basis: effective (amortized) or billed.
func (l Line) Cost(basis string) float64 {
	if basis == Billed {
		return l.Billed
	}
	return l.Effective
}

// The cost bases.
const (
	Effective = "effective"
	Billed    = "billed"
)

// ParseBasis reads a basis; empty is effective.
func ParseBasis(s string) (string, error) {
	switch s {
	case "", Effective:
		return Effective, nil
	case Billed:
		return Billed, nil
	}
	return "", fmt.Errorf("cost %q: want effective or billed", s)
}

// Question is what to read.
type Question struct {
	Within Within
	Period Period
	By     string
	// Daily splits each line by day.
	Daily bool
}

// Lines reads a scope's cost over a period at one level.
func (s *Store) Lines(ctx context.Context, q Question) ([]Line, error) {
	if len(q.Within) == 0 {
		return nil, nil
	}
	cols := map[string][]string{
		ByService:  {"service_name"},
		ByGroup:    {"x_group_id"},
		ByResource: {"x_group_id", "resource_id"},
		ByMeter:    {"service_name", "x_group_id", "resource_id", "sku_meter", "pricing_unit"},
	}[q.By]
	if cols == nil {
		return nil, fmt.Errorf("by %q", q.By)
	}
	group := append([]string{"billing_currency"}, cols...)
	if q.Daily {
		group = append([]string{"charge_period_start"}, group...)
	}
	sel := strings.Join(group, ", ") + `, MAX(resource_name), MAX(x_entity), SUM(consumed_quantity), SUM(billed_cost), SUM(effective_cost),
  SUM(effective_cost) FILTER (WHERE charge_frequency = 'Usage-Based'),
  COALESCE(array_agg(DISTINCT commitment_discount_id) FILTER (WHERE commitment_discount_id <> ''), '{}')`
	query := `SELECT ` + sel + ` FROM cost_rows
WHERE (sub_account_id = ANY($1) OR x_group_id = ANY($1) OR resource_id = ANY($1))
  AND charge_period_start >= $2 AND charge_period_start < $3
GROUP BY ` + strings.Join(group, ", ") + ` ORDER BY ` + strings.Join(group, ", ")
	rs, err := s.db.QueryContext(ctx, query, []string(q.Within), q.Period.From, q.Period.To)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Line
	for rs.Next() {
		var l Line
		var day time.Time
		var name, entity string
		var usage sql.NullFloat64
		var commitments []string
		dest := []any{}
		if q.Daily {
			dest = append(dest, &day)
		}
		dest = append(dest, &l.Currency)
		for _, c := range cols {
			dest = append(dest, map[string]any{"service_name": &l.Service, "x_group_id": &l.Group, "resource_id": &l.Resource, "sku_meter": &l.Meter, "pricing_unit": &l.Unit}[c])
		}
		dest = append(dest, &name, &entity, &l.Quantity, &l.Billed, &l.Effective, &usage, &commitments)
		if err := rs.Scan(dest...); err != nil {
			return nil, err
		}
		if q.Daily {
			d := day.UTC()
			l.Day = &d
		}
		if l.Resource != "" {
			l.ResourceName, l.Entity = name, entity
		}
		if q.By != ByMeter {
			l.Quantity = 0
		}
		l.Usage = usage.Float64
		sort.Strings(commitments)
		l.Commitments = commitments
		out = append(out, l)
	}
	return out, rs.Err()
}

// Totals reads a scope's cost each day of a period, split into fixed and
// usage charges, as a forecast reads it.
func (s *Store) Totals(ctx context.Context, within Within, p Period) ([]Line, error) {
	return s.Lines(ctx, Question{Within: within, Period: p, By: ByService, Daily: true})
}

// Finality says, for the accounts a scope's rows fall in, whether each
// month of a period is final.
func (s *Store) Finality(ctx context.Context, within Within, p Period) (map[string]bool, error) {
	rs, err := s.db.QueryContext(ctx, `SELECT m.month, bool_and(m.final) FROM cost_months m
WHERE m.month >= $2 AND m.month < $3 AND m.sub_account_id IN (
  SELECT DISTINCT sub_account_id FROM cost_rows WHERE sub_account_id = ANY($1) OR x_group_id = ANY($1) OR resource_id = ANY($1))
GROUP BY m.month`, []string(within), MonthOf(p.From).Time, p.To)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := map[string]bool{}
	for rs.Next() {
		var m time.Time
		var final bool
		if err := rs.Scan(&m, &final); err != nil {
			return nil, err
		}
		out[MonthOf(m).String()] = final
	}
	return out, rs.Err()
}
