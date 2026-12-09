// Package burn says what a job takes of a subscription's usage limits.
//
// A provider's limit counts tokens weighed the way list price weighs them,
// by model and by kind, and says only how many points of each window an
// account has used. So burn fits, for each plan's window, the points one
// list-price dollar moves: the points an account's readings rose over a
// span, against the list price of the tokens that account spent in it.
// List price is only the scale that puts every model and kind of token on
// one line; it is never a bill. A job's share of a window is then its list
// price times that rate.
//
// Everything here is pure. The server reads the readings and the tokens
// from Prometheus and the store, and hands them in.
package burn

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/collect/promapi"
	"github.com/orchard-suite/tally/internal/pool"
)

// The kinds of token, as Claude Code names them in its token metric.
const (
	KindInput         = "input"
	KindOutput        = "output"
	KindCacheRead     = "cacheRead"
	KindCacheCreation = "cacheCreation"
)

// Tokens are a job's tokens by kind. Cache writes are one count, as Claude
// Code reports them; the price splits them by the estate's own share of
// hour-long writes.
type Tokens struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// Total is every token of t.
func (t Tokens) Total() float64 { return t.Input + t.Output + t.CacheRead + t.CacheWrite }

// Scale is t times n.
func (t Tokens) Scale(n float64) Tokens {
	return Tokens{Input: t.Input * n, Output: t.Output * n, CacheRead: t.CacheRead * n, CacheWrite: t.CacheWrite * n}
}

// add puts n tokens of kind into t; a kind it does not know is left out.
func (t *Tokens) add(kind string, n float64) {
	switch kind {
	case KindInput:
		t.Input += n
	case KindOutput:
		t.Output += n
	case KindCacheRead:
		t.CacheRead += n
	case KindCacheCreation:
		t.CacheWrite += n
	}
}

// Price is t at r, in dollars, with share of the cache writes kept for an
// hour and the rest for five minutes.
func Price(r agents.Rate, t Tokens, share float64) float64 {
	share = max(0, min(1, share))
	return t.Input*r.Input + t.Output*r.Output + t.CacheRead*r.CacheRead +
		t.CacheWrite*(share*r.CacheWrite1h+(1-share)*r.CacheWrite5m)
}

// Spent is the list price of what one account spent on one model in the
// step that ends at At.
type Spent struct {
	Account string
	Model   string
	At      time.Time
	Dollars float64
}

// Priced turns Claude Code's token series (by user_account_uuid, model,
// and type, each point the tokens of the step that ends there) into what
// each account spent, by the account's email. A series of an account not
// in ids is another estate's or an account nobody reads, and is left out.
// Each point is priced at its own day's rate; models the table does not
// price are named in unpriced.
func Priced(series []promapi.Series, ids map[string]string, table agents.Table, share float64) (spent []Spent, unpriced []string) {
	type key struct {
		account, model string
		at             time.Time
	}
	by := map[key]float64{}
	missing := map[string]bool{}
	for _, s := range series {
		account, ok := ids[s.Labels["user_account_uuid"]]
		if !ok {
			continue
		}
		model := agents.Model(s.Labels["model"])
		for _, p := range s.Points {
			if p.Value <= 0 {
				continue
			}
			rate, ok := table.Rate(model, p.Time)
			if !ok {
				missing[model] = true
				continue
			}
			var t Tokens
			t.add(s.Labels["type"], p.Value)
			by[key{account, model, p.Time}] += Price(rate, t, share)
		}
	}
	for k, d := range by {
		spent = append(spent, Spent{Account: k.account, Model: k.model, At: k.at, Dollars: d})
	}
	sort.Slice(spent, func(i, j int) bool {
		a, b := spent[i], spent[j]
		return cmp.Or(cmp.Compare(a.Account, b.Account), a.At.Compare(b.At), cmp.Compare(a.Model, b.Model)) < 0
	})
	for m := range missing {
		unpriced = append(unpriced, m)
	}
	slices.Sort(unpriced)
	return spent, unpriced
}

// Mix is the estate's own split of model's tokens by kind, as shares that
// add up to one, from samples of Claude Code's token metric summed by
// model and type. It is false when the estate spent none on the model.
func Mix(samples []promapi.Sample, model string) (Tokens, bool) {
	model = agents.Model(model)
	var t Tokens
	for _, s := range samples {
		if agents.Model(s.Labels["model"]) == model && s.Value > 0 {
			t.add(s.Labels["type"], s.Value)
		}
	}
	total := t.Total()
	if total <= 0 {
		return Tokens{}, false
	}
	return t.Scale(1 / total), true
}

// Limit is one account's readings of one limit window: the points used
// and when the window resets, each a step of a range.
type Limit struct {
	Account string
	Plan    string
	Window  string
	// Scope is the model the window is kept for; empty for every model.
	Scope  string
	Used   []promapi.Point
	Resets []promapi.Point
}

// Evidence is what a rate rests on.
type Evidence struct {
	// Dollars is the list price of the tokens spent over the spans fitted.
	Dollars float64 `json:"dollars"`
	// Points is how far the readings rose over them.
	Points float64 `json:"points"`
	// Days is how many days had spend.
	Days int `json:"days"`
	// From and To are the first and last span fitted.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// Rate is how many points of one plan's window one list-price dollar
// moves, with the range it is likely in.
type Rate struct {
	Plan     string   `json:"plan"`
	Window   string   `json:"window"`
	Scope    string   `json:"scope,omitempty"`
	Accounts []string `json:"accounts"`
	// PerDollar is points per list-price dollar over every span fitted.
	PerDollar float64 `json:"per_dollar"`
	// Low and High bound it. With three days of spend or more they are the
	// middle half of the days' own rates, each day weighed by its spend.
	// With fewer, they allow each reading its rounding to a whole point.
	Low      float64  `json:"low"`
	High     float64  `json:"high"`
	Evidence Evidence `json:"evidence"`
}

// full is a window used up: spend in a span that starts there cannot move
// its reading, so the span says nothing of the rate.
const full = 100

// resetGap is how far a window's reset time moves before it counts as a
// reset rather than the provider's jitter.
const resetGap = time.Hour

// Fit works out each plan's rate for each window from the accounts'
// readings and what they spent. Only spans that start at since or later
// count: before it, tokens were not yet known by account. A span counts
// when its window did not reset in it and did not start used up; it takes every dollar its account
// spent on models the window covers, after its start and up to its end.
func Fit(limits []Limit, spent []Spent, since time.Time) []Rate {
	byAccount := map[string][]Spent{}
	for _, s := range spent {
		byAccount[s.Account] = append(byAccount[s.Account], s)
	}
	for _, s := range byAccount {
		sort.Slice(s, func(i, j int) bool { return s[i].At.Before(s[j].At) })
	}
	type key struct{ plan, window, scope string }
	type day struct{ points, dollars float64 }
	type fit struct {
		accounts map[string]bool
		days     map[time.Time]*day
		from, to time.Time
	}
	fits := map[key]*fit{}
	for _, l := range limits {
		k := key{l.Plan, l.Window, l.Scope}
		f := fits[k]
		if f == nil {
			f = &fit{accounts: map[string]bool{}, days: map[time.Time]*day{}}
			fits[k] = f
		}
		f.accounts[l.Account] = true
		used := slices.Clone(l.Used)
		sort.Slice(used, func(i, j int) bool { return used[i].Time.Before(used[j].Time) })
		for i := 1; i < len(used); i++ {
			p0, p1 := used[i-1], used[i]
			if p0.Time.Before(since) || p1.Value < p0.Value || p0.Value >= full || reset(l.Resets, p0.Time, p1.Time) {
				continue
			}
			dollars := between(byAccount[l.Account], l.Scope, p0.Time, p1.Time)
			points := p1.Value - p0.Value
			if dollars <= 0 && points <= 0 {
				continue
			}
			d := p1.Time.UTC().Truncate(24 * time.Hour)
			if f.days[d] == nil {
				f.days[d] = &day{}
			}
			f.days[d].points += points
			f.days[d].dollars += dollars
			if f.from.IsZero() || p0.Time.Before(f.from) {
				f.from = p0.Time
			}
			if p1.Time.After(f.to) {
				f.to = p1.Time
			}
		}
	}
	var out []Rate
	for k, f := range fits {
		r := Rate{Plan: k.plan, Window: k.window, Scope: k.scope, Evidence: Evidence{From: f.from, To: f.to}}
		for a := range f.accounts {
			r.Accounts = append(r.Accounts, a)
		}
		slices.Sort(r.Accounts)
		type ratio struct{ rate, weight float64 }
		var ratios []ratio
		for _, d := range f.days {
			r.Evidence.Points += d.points
			r.Evidence.Dollars += d.dollars
			if d.dollars > 0 {
				r.Evidence.Days++
				ratios = append(ratios, ratio{d.points / d.dollars, d.dollars})
			}
		}
		if r.Evidence.Dollars <= 0 {
			continue
		}
		r.PerDollar = r.Evidence.Points / r.Evidence.Dollars
		if len(ratios) >= 3 {
			sort.Slice(ratios, func(i, j int) bool { return ratios[i].rate < ratios[j].rate })
			total := r.Evidence.Dollars
			at := func(q float64) float64 {
				run := 0.0
				for _, x := range ratios {
					run += x.weight
					if run >= q*total {
						return x.rate
					}
				}
				return ratios[len(ratios)-1].rate
			}
			r.Low, r.High = min(at(0.25), r.PerDollar), max(at(0.75), r.PerDollar)
		} else {
			r.Low = max(0, r.Evidence.Points-1) / r.Evidence.Dollars
			r.High = (r.Evidence.Points + 1) / r.Evidence.Dollars
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return cmp.Or(cmp.Compare(a.Plan, b.Plan), cmp.Compare(windowOrder(a.Window), windowOrder(b.Window)), cmp.Compare(a.Scope, b.Scope)) < 0
	})
	return out
}

// windowOrder puts the shortest window first.
func windowOrder(w string) int {
	switch w {
	case "session":
		return 0
	case "weekly":
		return 1
	case "monthly":
		return 2
	}
	return 3
}

// reset says whether the window's reset time moved on between from and to.
func reset(resets []promapi.Point, from, to time.Time) bool {
	a, okA := at(resets, from)
	b, okB := at(resets, to)
	return okA && okB && math.Abs(b-a) > resetGap.Seconds()
}

// at is the last value at or before t.
func at(points []promapi.Point, t time.Time) (float64, bool) {
	v, ok := 0.0, false
	for _, p := range points {
		if p.Time.After(t) {
			break
		}
		v, ok = p.Value, true
	}
	return v, ok
}

// between is what an account spent after from and up to to on models the
// window scope covers.
func between(spent []Spent, scope string, from, to time.Time) float64 {
	i := sort.Search(len(spent), func(i int) bool { return spent[i].At.After(from) })
	total := 0.0
	for ; i < len(spent) && !spent[i].At.After(to); i++ {
		if pool.Applies(scope, []string{spent[i].Model}) {
			total += spent[i].Dollars
		}
	}
	return total
}

// Model is one model's part of a job, for one run.
type Model struct {
	Model  string `json:"model"`
	Tokens Tokens `json:"tokens"`
	// ListPrice is what the tokens cost at today's list price.
	ListPrice float64 `json:"list_price"`
}

// Share is what a job takes of one plan's window, for every run asked.
type Share struct {
	Rate
	// Percent is the points of one account's window the job takes.
	Percent float64 `json:"percent"`
	// PercentLow and PercentHigh are the range Low and High give.
	PercentLow  float64 `json:"percent_low"`
	PercentHigh float64 `json:"percent_high"`
}

// Estimate is what a job of models, run runs times, takes of each window a
// rate was fitted for. A model's own window counts only that model's part,
// and a window that covers none of the job's models is left out.
func Estimate(rates []Rate, job []Model, runs float64) []Share {
	out := []Share{}
	for _, r := range rates {
		dollars := 0.0
		for _, m := range job {
			if pool.Applies(r.Scope, []string{m.Model}) {
				dollars += m.ListPrice
			}
		}
		if dollars <= 0 {
			continue
		}
		dollars *= runs
		out = append(out, Share{Rate: r, Percent: dollars * r.PerDollar, PercentLow: dollars * r.Low, PercentHigh: dollars * r.High})
	}
	return out
}

// How a job's tokens were split by kind.
const (
	// MixGiven is the split the asker gave.
	MixGiven = "given"
	// MixEstate is a total spread by the estate's own split for the model.
	MixEstate = "estate"
	// MixRun is a shipped run's own tokens.
	MixRun = "run"
)

// Answer is what a job takes of each limit window.
type Answer struct {
	// Runs is how many times the job runs; every figure but Models counts
	// them all.
	Runs float64 `json:"runs"`
	// Mix says where the split of tokens by kind came from.
	Mix string `json:"mix"`
	// Models are one run's tokens and list price, by model.
	Models []Model `json:"models"`
	// ListPrice is what every run costs at list price. It is the scale the
	// limits are fitted on, never a bill.
	ListPrice float64 `json:"list_price"`
	Currency  string  `json:"currency"`
	// HourShare is the share of cache writes priced as kept for an hour.
	HourShare float64 `json:"hour_share"`
	// Limits are each plan's windows the job's models count against, with
	// what the job takes of one account's window.
	Limits []Share `json:"limits"`
	// Unpriced are models the estate ran that the price table lacks; their
	// tokens are left out of every fit.
	Unpriced []string `json:"unpriced"`
}
