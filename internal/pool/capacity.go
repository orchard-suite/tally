package pool

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// Capacity is how much of what the subscriptions offered was spent, each
// day of a span: by provider, scope, and window, the points every account
// could spend (each worth 100 a window), the points it spent, and the
// points left unspent when a window reset, which are gone for good. Beside
// it, each rotating provider's time with no account left to run.
type Capacity struct {
	Windows []WindowDays  `json:"windows"`
	Blocked []BlockedDays `json:"blocked"`
}

// WindowDays is one provider, scope, and window over the span.
type WindowDays struct {
	Provider string `json:"provider"`
	Scope    string `json:"scope,omitempty"`
	Window   string `json:"window"`
	Accounts int    `json:"accounts"`
	// Total is the whole span; its Day is empty.
	Total CapacityDay   `json:"total"`
	Days  []CapacityDay `json:"days"`
}

// CapacityDay is one day of a window's points.
type CapacityDay struct {
	Day string `json:"day,omitempty"`
	// Offered is what the accounts with a reading that day could spend:
	// each account's 100 a window, spread evenly over the window.
	Offered float64 `json:"offered"`
	// Spent is every rise in an account's used percent that day, a new
	// window's from zero.
	Spent float64 `json:"spent"`
	// Lost is what the windows that reset that day left unspent.
	Lost   float64 `json:"lost"`
	Resets int     `json:"resets"`
}

// BlockedDays is one rotating provider's hours each day with every account
// at the rotation bar.
type BlockedDays struct {
	Provider string    `json:"provider"`
	Total    float64   `json:"total_hours"`
	Days     []float64 `json:"hours"`
}

// Reading is one account's record in one window: its used percent and its
// reset time, oldest first, each the step's largest.
type Reading struct {
	Provider, Account, Scope, Window string
	Used                             []promapi.Point
	// Resets are the window's reset time, in unix seconds.
	Resets []promapi.Point
}

// BuildCapacity adds readings up by day from from up to to in loc; a day
// offers only its hours before now. A window
// reset when its reset time moved on after that time had come; what the
// window had spent then is the most it read since the reset before.
// exhausted is each provider's rotation_exhausted, 1 while no account can
// run, read at step.
func BuildCapacity(readings []Reading, exhausted map[string][]promapi.Point, from, to, now time.Time, loc *time.Location, step time.Duration) Capacity {
	out := Capacity{Windows: []WindowDays{}, Blocked: []BlockedDays{}}
	type day struct {
		name   string
		lo, hi time.Time
	}
	var days []day
	for d := from.In(loc); d.Before(to); d = d.AddDate(0, 0, 1) {
		days = append(days, day{d.Format(time.DateOnly), d, d.AddDate(0, 0, 1)})
	}
	index := func(t time.Time) int {
		i := sort.Search(len(days), func(i int) bool { return days[i].hi.After(t) })
		if i == len(days) || t.Before(days[i].lo) {
			return -1
		}
		return i
	}

	type key struct{ provider, scope, window string }
	groups := map[key][]Reading{}
	for _, r := range readings {
		k := key{r.Provider, r.Scope, r.Window}
		groups[k] = append(groups[k], r)
	}
	keys := make([]key, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		x, y := keys[a], keys[b]
		if x.provider != y.provider {
			return x.provider < y.provider
		}
		if x.scope != y.scope {
			return x.scope < y.scope
		}
		return x.window < y.window
	})
	for _, k := range keys {
		w := WindowDays{Provider: k.provider, Scope: k.scope, Window: k.window, Accounts: len(groups[k]), Days: make([]CapacityDay, len(days))}
		for i, d := range days {
			w.Days[i].Day = d.name
		}
		for _, r := range groups[k] {
			read := make([]bool, len(days))
			for j, p := range r.Used {
				i := index(p.Time)
				if i < 0 {
					continue
				}
				read[i] = true
				if j > 0 {
					rise := p.Value - r.Used[j-1].Value
					if rise < 0 {
						// The window reset: the new one began at zero.
						rise = p.Value
					}
					w.Days[i].Spent += rise
				}
			}
			for j := 1; j < len(r.Resets); j++ {
				was, now := r.Resets[j-1], r.Resets[j]
				reset := time.Unix(int64(was.Value), 0)
				if was.Value <= 0 || now.Value <= was.Value || reset.After(now.Time) {
					continue
				}
				i := index(reset)
				if i < 0 {
					continue
				}
				spent := mostSince(r.Used, r.Resets, j)
				w.Days[i].Lost += max(0, 100-spent)
				w.Days[i].Resets++
			}
			for i, d := range days {
				end := d.hi
				if now.Before(end) {
					end = now
				}
				if hours := end.Sub(d.lo).Hours(); read[i] && hours > 0 {
					w.Days[i].Offered += 100 * hours / period(k.window, d.lo).Hours()
				}
			}
		}
		for _, d := range w.Days {
			w.Total.Offered += d.Offered
			w.Total.Spent += d.Spent
			w.Total.Lost += d.Lost
			w.Total.Resets += d.Resets
		}
		out.Windows = append(out.Windows, w)
	}

	providers := make([]string, 0, len(exhausted))
	for p := range exhausted {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	for _, p := range providers {
		b := BlockedDays{Provider: p, Days: make([]float64, len(days))}
		for _, pt := range exhausted[p] {
			if i := index(pt.Time); i >= 0 && pt.Value >= 1 {
				b.Days[i] += step.Hours()
				b.Total += step.Hours()
			}
		}
		out.Blocked = append(out.Blocked, b)
	}
	return out
}

// mostSince is the most used percent read from the reset before the one
// that moved at resets[j] up to it: what the window that ended spent.
func mostSince(used, resets []promapi.Point, j int) float64 {
	end := resets[j].Time
	var begin time.Time
	for k := j - 1; k > 0; k-- {
		if resets[k].Value > resets[k-1].Value && !time.Unix(int64(resets[k-1].Value), 0).After(resets[k].Time) {
			begin = resets[k].Time
			break
		}
	}
	most := 0.0
	for _, p := range used {
		if p.Time.Before(begin) || !p.Time.Before(end) {
			continue
		}
		most = max(most, p.Value)
	}
	return most
}

// period is how long a window lasts from t: a week, or the month t is in.
func period(window string, t time.Time) time.Duration {
	if window == "monthly" {
		return t.AddDate(0, 1, 0).Sub(t)
	}
	return 7 * 24 * time.Hour
}

// CapacityStep is the step capacity is read at for a span: five minutes,
// or longer so a span stays under what Prometheus answers in one query.
func CapacityStep(from, to time.Time) time.Duration {
	step := 5 * time.Minute
	if need := to.Sub(from) / 10000; need > step {
		step = need.Truncate(time.Minute) + time.Minute
	}
	return step
}

// QueryCapacity reads the weekly and monthly windows of every account and
// each provider's rotation from Prometheus, from from up to to or now,
// whichever is first.
func QueryCapacity(ctx context.Context, prom *promapi.Client, from, to, now time.Time, loc *time.Location) (Capacity, error) {
	until := to
	if now.Before(until) {
		until = now
	}
	step := CapacityStep(from, until)
	const by = `max by (provider, account, scope, window) `
	const sel = `{window=~"weekly|monthly"}`
	rng := fmt.Sprintf("[%ds]", int(step.Seconds()))
	end := until.Add(-time.Second)
	used, err := prom.QueryRange(ctx, by+`(max_over_time(llm_quota_used_percent`+sel+rng+`))`, from, end, step)
	if err != nil {
		return Capacity{}, err
	}
	resets, err := prom.QueryRange(ctx, by+`(max_over_time(llm_quota_resets_at_seconds`+sel+rng+`))`, from, end, step)
	if err != nil {
		return Capacity{}, err
	}
	walls, err := prom.QueryRange(ctx, `max by (provider) (max_over_time(llm_rotation_exhausted`+rng+`))`, from, end, step)
	if err != nil {
		return Capacity{}, err
	}
	key := func(l map[string]string) string {
		return l["provider"] + "\x00" + l["account"] + "\x00" + l["scope"] + "\x00" + l["window"]
	}
	byKey := map[string]*Reading{}
	var order []string
	for _, s := range used {
		k := key(s.Labels)
		byKey[k] = &Reading{Provider: s.Labels["provider"], Account: s.Labels["account"], Scope: s.Labels["scope"], Window: s.Labels["window"], Used: s.Points}
		order = append(order, k)
	}
	for _, s := range resets {
		if r := byKey[key(s.Labels)]; r != nil {
			r.Resets = s.Points
		}
	}
	readings := make([]Reading, 0, len(order))
	for _, k := range order {
		readings = append(readings, *byKey[k])
	}
	exhausted := map[string][]promapi.Point{}
	for _, s := range walls {
		exhausted[s.Labels["provider"]] = s.Points
	}
	return BuildCapacity(readings, exhausted, from, to, now, loc, step), nil
}
