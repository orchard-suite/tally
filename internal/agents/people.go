package agents

import (
	"context"
	"sort"
	"time"
)

// PersonMonth is one person's agent work at API prices over a span, as
// their machines reported it: each day they used anything, and the
// machines it came from.
type PersonMonth struct {
	// Person is how the machine's device certificate names its person (an
	// email), else its MACHINE_OWNERS name; empty when neither names one.
	Person   string     `json:"person"`
	Machines []string   `json:"machines"`
	Cost     float64    `json:"cost"`
	Days     []DayPrice `json:"days"`
}

// DayPrice is one day's cost.
type DayPrice struct {
	Day  string  `json:"day"`
	Cost float64 `json:"cost"`
}

// People is each person's agent work from from up to to, by day in loc,
// every token priced at its own day's rate. A machine no one is named for
// is a person of its own, with no name.
func (c *Collector) People(ctx context.Context, from, to time.Time, loc *time.Location) ([]PersonMonth, error) {
	rows, err := c.store.Rows(ctx, from, to)
	if err != nil {
		return nil, err
	}
	devices, err := c.store.People(ctx)
	if err != nil {
		return nil, err
	}
	return BuildPeople(rows, c.Prices(), devices, c.owners, loc), nil
}

// BuildPeople adds rows up by person and day. devices and owners name a
// machine's person; a device's certificate wins.
func BuildPeople(rows []Row, prices Table, devices, owners map[string]string, loc *time.Location) []PersonMonth {
	type acc struct {
		machines map[string]bool
		days     map[string]float64
		cost     float64
	}
	by := map[string]*acc{}
	key := func(machine string) string {
		if p := devices[machine]; p != "" {
			return p
		}
		if p := owners[machine]; p != "" {
			return p
		}
		return "\x00" + machine
	}
	for _, r := range rows {
		rate, ok := prices.Rate(r.Model, r.Minute)
		if !ok {
			continue
		}
		k := key(r.Machine)
		a := by[k]
		if a == nil {
			a = &acc{machines: map[string]bool{}, days: map[string]float64{}}
			by[k] = a
		}
		usd := rate.Cost(r.Tokens)
		a.machines[r.Machine] = true
		a.days[r.Minute.In(loc).Format(time.DateOnly)] += usd
		a.cost += usd
	}
	out := make([]PersonMonth, 0, len(by))
	for k, a := range by {
		p := PersonMonth{Cost: a.cost, Machines: []string{}, Days: []DayPrice{}}
		if k[0] != 0 {
			p.Person = k
		}
		for m := range a.machines {
			p.Machines = append(p.Machines, m)
		}
		sort.Strings(p.Machines)
		for d, usd := range a.days {
			p.Days = append(p.Days, DayPrice{Day: d, Cost: usd})
		}
		sort.Slice(p.Days, func(i, j int) bool { return p.Days[i].Day < p.Days[j].Day })
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cost > out[j].Cost })
	return out
}
