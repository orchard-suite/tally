package ledger

import "sort"

// Summary is one account's cost as the catalog carries it on the account:
// its last month, this month so far, and the average of its whole months
// in the last year, by effective (amortized) cost.
type Summary struct {
	Provider       string  `json:"provider"`
	Account        string  `json:"account"`
	Currency       string  `json:"currency"`
	LastMonth      float64 `json:"last_month"`
	LastMonthFinal bool    `json:"last_month_final"`
	MonthToDate    float64 `json:"month_to_date"`
	MonthlyAverage float64 `json:"monthly_average"`
	// Months is how many whole months the average is over.
	Months int `json:"months"`
}

// Summaries shapes each account's months into its summary, as of the
// current month. Only whole months before it count toward the average,
// at most twelve.
func Summaries(months []AccountMonth, current Month) []Summary {
	by := map[string]*Summary{}
	var keys []string
	for _, m := range months {
		s := by[m.Account]
		if s == nil {
			s = &Summary{Provider: m.Provider, Account: m.Account}
			by[m.Account] = s
			keys = append(keys, m.Account)
		}
		if m.Currency != "" {
			s.Currency = m.Currency
		}
		switch {
		case m.Month == current:
			s.MonthToDate = m.Effective
		case m.Month == current.Prev():
			s.LastMonth, s.LastMonthFinal = m.Effective, m.Final
		}
		if m.Month.Before(current.Time) && !m.Month.Before(current.AddDate(-1, 0, 0)) {
			s.MonthlyAverage += m.Effective
			s.Months++
		}
	}
	sort.Strings(keys)
	out := make([]Summary, 0, len(keys))
	for _, k := range keys {
		s := by[k]
		if s.Months > 0 {
			s.MonthlyAverage /= float64(s.Months)
		}
		out = append(out, *s)
	}
	return out
}

// Cents is an amount in the currency's smallest unit, as the catalog
// keeps money.
func Cents(v float64) int64 {
	if v < 0 {
		return -int64(-v*100 + 0.5)
	}
	return int64(v*100 + 0.5)
}
