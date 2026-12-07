package ledger

import (
	"math"
	"sort"
	"time"
)

// RateDays is how many whole days before the last one a forecast reads
// usage's run rate from.
const RateDays = 7

// Forecast is a scope's effective cost to the end of a month: what is
// already charged, the fixed charges still to be billed, and usage at its
// recent run rate, with a range.
type Forecast struct {
	Scope    string `json:"scope"`
	Month    string `json:"month"`
	Currency string `json:"currency"`
	// Ended is a month that is over: its forecast is its actual.
	Ended bool `json:"ended"`
	// Final is a month the provider has closed.
	Final bool `json:"final"`
	// Through is the last day the ledger holds cost for, which a provider
	// may still be adding to.
	Through *time.Time `json:"through,omitempty"`
	// Actual is the month's effective cost so far.
	Actual float64 `json:"actual"`
	// Fixed is the part of Actual not charged by use.
	Fixed float64 `json:"fixed"`
	// FixedToCome is what recurring charges billed last month and not yet
	// this month will add.
	FixedToCome float64 `json:"fixed_to_come"`
	// RunRate is usage per day over the RateUsing days before Through.
	RunRate   float64 `json:"run_rate"`
	RateUsing int     `json:"rate_days"`
	// DaysLeft are the days after Through to the month's end.
	DaysLeft int     `json:"days_left"`
	Forecast float64 `json:"forecast"`
	Low      float64 `json:"low"`
	High     float64 `json:"high"`
	// Budget is the scope's own budget for the month, read from the
	// catalog when it holds one.
	Budget *Budget `json:"budget,omitempty"`
	// Lines are the forecast of each line at the level asked, largest
	// first; they sum to Forecast.
	By    string         `json:"by"`
	Lines []LineForecast `json:"lines"`
}

// LineForecast is one line's part of a forecast.
type LineForecast struct {
	Line
	Actual      float64 `json:"actual"`
	FixedToCome float64 `json:"fixed_to_come"`
	RunRate     float64 `json:"run_rate"`
	Forecast    float64 `json:"forecast"`
}

// Budget is a budget as the catalog holds it, set beside the forecast.
// Tally reads it and never keeps it; the catalog judges its light.
type Budget struct {
	Entity string  `json:"entity"`
	Field  string  `json:"field"`
	Amount float64 `json:"amount"`
	// Forecast and Actual are the forecast and the cost so far less the
	// budget: above zero is over it.
	Forecast float64 `json:"forecast_over"`
	Actual   float64 `json:"actual_over"`
}

// Project forecasts a month from daily lines at one level, from the first
// day of the month before it to the month's end. A day is whole once a
// later day has cost, so the last day is read as at least the run rate.
// The range spreads the run rate by its daily deviation over every day
// still to come, and widens while fewer than RateDays days are known; it
// never falls below what is already charged.
func Project(days []Line, m Month, by string, now time.Time) Forecast {
	f := Forecast{Month: m.String(), By: by, Lines: []LineForecast{}}
	from := m.Prev().Time
	var through time.Time
	first := time.Time{}
	for _, l := range days {
		if l.Day == nil || l.Day.Before(from) || !l.Day.Before(m.End()) {
			continue
		}
		if l.Day.After(through) {
			through = *l.Day
		}
		if first.IsZero() || l.Day.Before(first) {
			first = *l.Day
		}
		if f.Currency == "" {
			f.Currency = l.Currency
		}
	}
	if through.IsZero() {
		return f
	}
	f.Through = &through
	f.Ended = !now.Before(m.End())

	rateFrom := through.AddDate(0, 0, -RateDays)
	if rateFrom.Before(first) {
		rateFrom = first
	}
	f.RateUsing = int(through.Sub(rateFrom).Hours() / 24)
	if !f.Ended && m.Has(through) {
		f.DaysLeft = int(m.End().Sub(through).Hours()/24) - 1
	} else if !f.Ended {
		f.DaysLeft = m.Days()
	}

	type acc struct {
		line                    Line
		actual, fixed           float64
		lastDay, recurringPrior float64
		recurringNow            float64
		rateUsage               float64
	}
	lines := map[string]*acc{}
	daily := map[time.Time]float64{}
	for _, l := range days {
		if l.Day == nil || l.Day.Before(from) || !l.Day.Before(m.End()) {
			continue
		}
		a := lines[l.Key()]
		if a == nil {
			base := l
			base.Day, base.Quantity, base.Billed, base.Effective, base.Usage, base.Recurring, base.Commitments = nil, 0, 0, 0, 0, 0, nil
			a = &acc{line: base}
			lines[l.Key()] = a
		}
		if l.Day.Equal(through) {
			a.lastDay += l.Usage
		}
		if m.Has(*l.Day) {
			a.actual += l.Effective
			a.fixed += l.Effective - l.Usage
			a.recurringNow += l.Recurring
		} else {
			a.recurringPrior += l.Recurring
		}
		if !l.Day.Before(rateFrom) && l.Day.Before(through) {
			a.rateUsage += l.Usage
			daily[*l.Day] += l.Usage
		}
	}

	for _, a := range lines {
		lf := LineForecast{Line: a.line, Actual: a.actual}
		f.Actual += a.actual
		f.Fixed += a.fixed
		if f.Ended {
			lf.Forecast = a.actual
		} else {
			if f.RateUsing > 0 {
				lf.RunRate = a.rateUsage / float64(f.RateUsing)
			} else {
				lf.RunRate = a.lastDay
			}
			if a.recurringNow == 0 && a.recurringPrior > 0 {
				lf.FixedToCome = a.recurringPrior
			}
			lf.Forecast = a.actual + lf.FixedToCome + lf.RunRate*float64(f.DaysLeft)
			if m.Has(through) {
				lf.Forecast += math.Max(0, lf.RunRate-a.lastDay)
			}
		}
		f.FixedToCome += lf.FixedToCome
		f.RunRate += lf.RunRate
		f.Forecast += lf.Forecast
		if lf.Actual != 0 || lf.Forecast != 0 {
			f.Lines = append(f.Lines, lf)
		}
	}
	sort.SliceStable(f.Lines, func(i, j int) bool {
		if f.Lines[i].Forecast != f.Lines[j].Forecast {
			return f.Lines[i].Forecast > f.Lines[j].Forecast
		}
		return f.Lines[i].Key() < f.Lines[j].Key()
	})
	if f.Ended {
		f.Low, f.High = f.Actual, f.Actual
		return f
	}

	// The spread: the daily deviation of usage over the rate's days, on
	// every day to come, at least the share of the rate the days not yet
	// known leave open.
	var sd float64
	if n := f.RateUsing; n > 0 {
		var sum, sq float64
		for d := rateFrom; d.Before(through); d = d.AddDate(0, 0, 1) {
			sum += daily[d]
		}
		mean := sum / float64(n)
		for d := rateFrom; d.Before(through); d = d.AddDate(0, 0, 1) {
			sq += (daily[d] - mean) * (daily[d] - mean)
		}
		sd = math.Sqrt(sq / float64(n))
	}
	ahead := float64(f.DaysLeft)
	if m.Has(through) {
		ahead++
	}
	spread := sd * ahead
	if f.RateUsing < RateDays {
		spread = math.Max(spread, f.RunRate*ahead*float64(RateDays-f.RateUsing)/RateDays)
	}
	f.Low = math.Max(f.Actual+f.FixedToCome, f.Forecast-spread)
	f.High = f.Forecast + spread
	return f
}

// Against sets a budget beside the forecast.
func (f *Forecast) Against(entity, field string, amount float64) {
	f.Budget = &Budget{Entity: entity, Field: field, Amount: amount, Forecast: f.Forecast - amount, Actual: f.Actual - amount}
}
