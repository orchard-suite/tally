package ledger

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Catalog is what the ledger asks the estate's catalog: which entity each
// provider id is, and which entities name a program.
type Catalog interface {
	// IDs maps each provider id the catalog holds to its entity,
	// blueprint:key.
	IDs(ctx context.Context) (map[string]string, error)
	// Program lists the entities that name a program, by blueprint:key.
	Program(ctx context.Context, key string) ([]string, error)
	// Budget reads an entity's budget for a month, in the currency's
	// major unit, and the field it is in; ok is false when it holds none.
	Budget(ctx context.Context, entity string) (field string, amount float64, ok bool, err error)
}

// ErrUnknownScope is a scope the ledger holds no cost for.
var ErrUnknownScope = errors.New("the ledger holds no cost for this scope")

// Answers is what the API and the MCP tools ask of the ledger.
type Answers struct {
	Store   *Store
	Catalog Catalog
	Now     func() time.Time
}

func (a *Answers) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Within resolves a scope to the provider ids it covers.
func (a *Answers) Within(ctx context.Context, s Scope) (Within, error) {
	switch s.Kind {
	case ScopeAccount, ScopeGroup, ScopeResource:
		return Within{s.ID}, nil
	case ScopeEntity:
		id, err := a.Store.IDOf(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, fmt.Errorf("%w: the catalog entity %s names no provider id Tally has read", ErrUnknownScope, s.ID)
		}
		return Within{id}, nil
	case ScopeProgram:
		if a.Catalog == nil {
			return nil, fmt.Errorf("%w: a program needs the catalog, and Tally reads none", ErrUnknownScope)
		}
		entities, err := a.Catalog.Program(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		var w Within
		for _, e := range entities {
			id, err := a.Store.IDOf(ctx, e)
			if err != nil {
				return nil, err
			}
			if id != "" {
				w = append(w, id)
			}
		}
		if len(w) == 0 {
			return nil, fmt.Errorf("%w: no entity that names program %s bills anything Tally has read", ErrUnknownScope, s.ID)
		}
		sort.Strings(w)
		return w, nil
	}
	return nil, fmt.Errorf("scope kind %q", s.Kind)
}

// Days is a scope's cost each day of a month, at one level.
type Days struct {
	Scope     string  `json:"scope"`
	Month     string  `json:"month"`
	By        string  `json:"by"`
	Final     bool    `json:"final"`
	Billed    float64 `json:"billed_cost"`
	Effective float64 `json:"effective_cost"`
	Currency  string  `json:"currency"`
	// Through is the last day the ledger holds for the month.
	Through *time.Time `json:"through,omitempty"`
	Lines   []Line     `json:"lines"`
}

// Days reads a scope's month by day.
func (a *Answers) Days(ctx context.Context, s Scope, m Month, by string) (Days, error) {
	w, err := a.Within(ctx, s)
	if err != nil {
		return Days{}, err
	}
	lines, err := a.Store.Lines(ctx, Question{Within: w, Period: MonthPeriod(m), By: by, Daily: true})
	if err != nil {
		return Days{}, err
	}
	final, err := a.Store.Finality(ctx, w, MonthPeriod(m))
	if err != nil {
		return Days{}, err
	}
	out := Days{Scope: s.String(), Month: m.String(), By: by, Final: final[m.String()], Lines: lines}
	if out.Lines == nil {
		out.Lines = []Line{}
	}
	for _, l := range lines {
		out.Billed += l.Billed
		out.Effective += l.Effective
		out.Currency = l.Currency
		if out.Through == nil || l.Day.After(*out.Through) {
			out.Through = l.Day
		}
	}
	return out, nil
}

// Diff answers what moved between two periods of a scope.
func (a *Answers) Diff(ctx context.Context, s Scope, before, after Period, by, basis string) (Difference, error) {
	w, err := a.Within(ctx, s)
	if err != nil {
		return Difference{}, err
	}
	var sides [2][]Line
	for i, p := range []Period{before, after} {
		if sides[i], err = a.Store.Lines(ctx, Question{Within: w, Period: p, By: ByMeter}); err != nil {
			return Difference{}, err
		}
	}
	d := Diff(sides[0], sides[1], by, basis)
	d.Scope, d.Before, d.After = s.String(), before, after
	d.Final = map[string]bool{}
	for _, p := range []Period{before, after} {
		f, err := a.Store.Finality(ctx, w, p)
		if err != nil {
			return Difference{}, err
		}
		for k, v := range f {
			d.Final[k] = v
		}
	}
	return d, nil
}

// Forecast forecasts a scope's month to its end, at one level, beside the
// budget the catalog holds on the scope's entity.
func (a *Answers) Forecast(ctx context.Context, s Scope, m Month, by string) (Forecast, error) {
	w, err := a.Within(ctx, s)
	if err != nil {
		return Forecast{}, err
	}
	days, err := a.Store.Lines(ctx, Question{Within: w, Period: Period{From: m.Prev().Time, To: m.End()}, By: by, Daily: true})
	if err != nil {
		return Forecast{}, err
	}
	f := Project(days, m, by, a.now())
	f.Scope = s.String()
	final, err := a.Store.Finality(ctx, w, MonthPeriod(m))
	if err != nil {
		return Forecast{}, err
	}
	f.Final = final[m.String()]
	if a.Catalog == nil {
		return f, nil
	}
	entity := s.String()
	switch s.Kind {
	case ScopeAccount, ScopeGroup, ScopeResource:
		if entity, err = a.Store.EntityOf(ctx, s.ID); err != nil {
			return Forecast{}, err
		}
	}
	if entity == "" {
		return f, nil
	}
	field, amount, ok, err := a.Catalog.Budget(ctx, entity)
	if err != nil {
		return Forecast{}, fmt.Errorf("budget of %s: %w", entity, err)
	}
	if ok {
		f.Against(entity, field, amount)
	}
	return f, nil
}

// MonthOrCurrent reads a month, where empty is the current one and
// "last" the one before it.
func (a *Answers) MonthOrCurrent(s string) (Month, error) {
	switch s {
	case "", "current":
		return MonthOf(a.now()), nil
	case "last", "previous":
		return MonthOf(a.now()).Prev(), nil
	}
	return ParseMonth(s)
}
