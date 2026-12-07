package explain

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/orchard-suite/platformkit/v3/annals"

	"github.com/orchard-suite/tally/internal/ledger"
)

// Record is the change record: every change to a set of catalog
// entities over a period.
type Record interface {
	Changes(ctx context.Context, things []string, p ledger.Period) ([]annals.Event, error)
}

// Log is an activity log that reads the writes to a kind of thing, and
// when it last read.
type Log struct {
	Source   string
	LastRead *time.Time
}

// Watch says which activity logs read the writes to a catalog entity.
type Watch interface {
	Logs(ctx context.Context, entity string) ([]Log, error)
}

// Explainer gathers each moved line's evidence and judges it.
type Explainer struct {
	Answers *ledger.Answers
	// Record is the change record; nil when Tally reads none.
	Record Record
	// Watch is the catalog's word on who reads writes; nil leaves every
	// thing unwatched.
	Watch Watch
	// Advice is the open right-sizing advice; nil when none is read.
	Advice func() []Advice
	Now    func() time.Time
}

func (x *Explainer) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// Explain answers what moved between two periods of a scope and why: the
// moved lines, the largest change first, at most limit of them (every one
// when limit is zero).
func (x *Explainer) Explain(ctx context.Context, s ledger.Scope, before, after ledger.Period, by, basis string, limit int) (Explanation, error) {
	d, err := x.Answers.Diff(ctx, s, before, after, by, basis)
	if err != nil {
		return Explanation{}, err
	}
	out := Explanation{Scope: d.Scope, Before: d.Before, After: d.After, By: d.By, Basis: d.Basis, BeforeTotal: d.BeforeTotal,
		AfterTotal: d.AfterTotal, Change: d.Change, PriceEffect: d.PriceEffect, QuantityEffect: d.QuantityEffect, Final: d.Final,
		ChangesRead: x.Record != nil, Lines: []Line{}}
	var moved []ledger.Change
	for _, c := range d.Lines {
		if c.State != ledger.LineHeld {
			moved = append(moved, c)
		}
	}
	if limit > 0 && len(moved) > limit {
		out.More = len(moved) - limit
		moved = moved[:limit]
	}
	within, err := x.Answers.Within(ctx, s)
	if err != nil {
		return Explanation{}, err
	}
	g := &gather{x: x, ctx: ctx, entity: map[string]string{}, account: map[string][]string{}, logs: map[string][]string{}}
	evidence := make([]Evidence, len(moved))
	var all []string
	seen := map[string]bool{}
	for i, c := range moved {
		if evidence[i], err = g.things(c, within); err != nil {
			return Explanation{}, err
		}
		for _, t := range evidence[i].Things {
			if !seen[t] {
				seen[t] = true
				all = append(all, t)
			}
		}
	}
	var events []annals.Event
	if x.Record != nil && len(all) > 0 {
		if events, err = x.Record.Changes(ctx, all, ledger.Period{From: before.From, To: after.To}); err != nil {
			return Explanation{}, fmt.Errorf("the change record: %w", err)
		}
	}
	advice := map[string][]Advice{}
	if x.Advice != nil {
		for _, a := range x.Advice() {
			r := strings.ToLower(a.Resource)
			advice[r] = append(advice[r], a)
		}
	}
	outcomes := map[string]Outcome{}
	for i, c := range moved {
		ev := evidence[i]
		ev.Changes = Changes(events, ev.Things)
		for j := range ev.Changes {
			if ev.Changes[j].Outcomes, err = g.outcomes(ev.Changes[j], outcomes); err != nil {
				return Explanation{}, err
			}
		}
		if ev.Own != "" {
			if ev.Watched, err = g.watched(ev.Own, after); err != nil {
				return Explanation{}, err
			}
		}
		if c.Resource != "" {
			ev.Advice = advice[strings.ToLower(c.Resource)]
		}
		out.Lines = append(out.Lines, Judge(c, ev, x.Record != nil))
	}
	out.States = Count(out.Lines)
	return out, nil
}

// gather reads a line's things and their watch, each once per answer.
type gather struct {
	x       *Explainer
	ctx     context.Context
	entity  map[string]string
	account map[string][]string
	logs    map[string][]string
}

func (g *gather) entityOf(id string) (string, error) {
	if e, ok := g.entity[id]; ok {
		return e, nil
	}
	e, err := g.x.Answers.Store.EntityOf(g.ctx, id)
	g.entity[id] = e
	return e, err
}

func (g *gather) accountsOf(within ledger.Within) ([]string, error) {
	key := strings.Join(within, ",")
	if a, ok := g.account[key]; ok {
		return a, nil
	}
	a, err := g.x.Answers.Store.Accounts(g.ctx, within)
	g.account[key] = a
	return a, err
}

// things are a line's own thing, its group's, and its accounts', each the
// entity the catalog holds for it. A line's own thing is its resource, else
// its group, else its account; a line with no group or resource (a
// service across a scope) is held by the scope's accounts.
func (g *gather) things(c ledger.Change, within ledger.Within) (Evidence, error) {
	var ev Evidence
	add := func(e string) {
		for _, t := range ev.Things {
			if t == e {
				return
			}
		}
		if e != "" {
			ev.Things = append(ev.Things, e)
		}
	}
	scope := within
	switch {
	case c.Resource != "":
		scope = ledger.Within{c.Resource}
	case c.Group != "":
		scope = ledger.Within{c.Group}
	}
	accounts, err := g.accountsOf(scope)
	if err != nil {
		return ev, err
	}
	own := c.Entity
	if c.Resource != "" && own == "" {
		if own, err = g.entityOf(c.Resource); err != nil {
			return ev, err
		}
	}
	group := ""
	if c.Group != "" {
		if group, err = g.entityOf(c.Group); err != nil {
			return ev, err
		}
	}
	var held []string
	for _, a := range accounts {
		e, err := g.entityOf(a)
		if err != nil {
			return ev, err
		}
		if e != "" {
			held = append(held, e)
		}
	}
	switch {
	case c.Resource != "":
		ev.Own = own
	case c.Group != "":
		ev.Own = group
	case len(held) == 1:
		ev.Own = held[0]
	}
	add(own)
	add(group)
	for _, e := range held {
		add(e)
	}
	ev.Things = nonNil(ev.Things)
	return ev, nil
}

// watched names the logs that read the writes to an entity through a
// period.
func (g *gather) watched(entity string, p ledger.Period) ([]string, error) {
	if names, ok := g.logs[entity]; ok {
		return names, nil
	}
	var names []string
	if g.x.Watch != nil {
		logs, err := g.x.Watch.Logs(g.ctx, entity)
		if err != nil {
			return nil, fmt.Errorf("who reads %s: %w", entity, err)
		}
		for _, l := range logs {
			if Covered(l.LastRead, p, g.x.now()) {
				names = append(names, l.Source)
			}
		}
	}
	g.logs[entity] = names
	return names, nil
}

// outcomes sets each stated costs effect beside its subject's cost: the
// whole month before the change against the first whole month after it.
func (g *gather) outcomes(c Change, done map[string]Outcome) ([]Outcome, error) {
	if c.Verb != Stated {
		return nil, nil
	}
	var out []Outcome
	m := ledger.MonthOf(c.At)
	before, after := ledger.MonthPeriod(m.Prev()), ledger.MonthPeriod(m.Next())
	for _, ef := range c.Effects {
		if ef.Kind != CostsEffect {
			continue
		}
		subject := ef.Subject.Blueprint + ":" + ef.Subject.Key
		o, ok := done[subject+"@"+m.String()]
		if !ok {
			o = Outcome{Subject: subject, Before: before, After: after, Complete: !g.x.now().Before(after.To)}
			id, err := g.x.Answers.Store.IDOf(g.ctx, subject)
			if err != nil {
				return nil, err
			}
			if id != "" {
				d, err := g.x.Answers.Diff(g.ctx, ledger.Scope{Kind: ledger.IDKind(id), ID: id}, before, after, ledger.ByService, ledger.Effective)
				if err != nil {
					return nil, err
				}
				v := d.Change
				o.Measured = &v
			}
			done[subject+"@"+m.String()] = o
		}
		if ef.Size != nil {
			v := *ef.Size
			o.Stated = &v
		}
		out = append(out, o)
	}
	return out, nil
}
