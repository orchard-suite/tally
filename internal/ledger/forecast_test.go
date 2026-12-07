package ledger

import (
	"testing"
	"time"
)

func dayLine(d, service string, effective, usage, recurring float64) Line {
	t, _ := time.Parse(time.DateOnly, d)
	return Line{Day: &t, Service: service, Currency: "USD", Billed: effective, Effective: effective, Usage: usage, Recurring: recurring}
}

// steady is usage of 10 a day from the first of October to the 14th of
// November, the 15th still filling in at 4, a support fee billed on the
// first of October and not yet in November, and a one-time charge.
func steady() []Line {
	var days []Line
	for d := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC); d.Before(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)); d = d.AddDate(0, 0, 1) {
		days = append(days, dayLine(d.Format(time.DateOnly), "Compute", 10, 10, 0))
	}
	return append(days,
		dayLine("2026-11-15", "Compute", 4, 4, 0),
		dayLine("2026-10-01", "Support", 30, 0, 30),
		dayLine("2026-11-03", "Marketplace", 5, 0, 0))
}

func TestProjectAddsUsageAtItsRateAndRecurringChargesToCome(t *testing.T) {
	nov, _ := ParseMonth("2026-11")
	f := Project(steady(), nov, ByService, time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC))
	if f.Ended || f.Through == nil || f.Through.Format(time.DateOnly) != "2026-11-15" || f.RateUsing != 7 || f.DaysLeft != 15 {
		t.Fatalf("frame: %+v", f)
	}
	// Compute: 144 so far, the 15th read as a whole day (6 more), and 15
	// days at 10; Support: last month's fee; Marketplace: what it charged.
	if !near(f.Actual, 149) || !near(f.Fixed, 5) || !near(f.FixedToCome, 30) || !near(f.RunRate, 10) || !near(f.Forecast, 335) {
		t.Fatalf("forecast: %+v", f)
	}
	if !near(f.Low, 335) || !near(f.High, 335) {
		t.Fatalf("a usage with no spread has no range: %v to %v", f.Low, f.High)
	}
	want := []struct {
		service  string
		forecast float64
	}{{"Compute", 300}, {"Support", 30}, {"Marketplace", 5}}
	if len(f.Lines) != len(want) {
		t.Fatalf("lines: %+v", f.Lines)
	}
	for i, w := range want {
		if f.Lines[i].Service != w.service || !near(f.Lines[i].Forecast, w.forecast) {
			t.Fatalf("line %d: %+v, want %s %v", i, f.Lines[i], w.service, w.forecast)
		}
	}
}

func TestProjectOfAMonthThatIsOverIsItsActual(t *testing.T) {
	nov, _ := ParseMonth("2026-11")
	f := Project(steady(), nov, ByService, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if !f.Ended || f.DaysLeft != 0 || !near(f.Forecast, 149) || !near(f.Low, 149) || !near(f.High, 149) || !near(f.FixedToCome, 0) {
		t.Fatalf("ended: %+v", f)
	}
}

func TestProjectEarlyInAMonthIsWide(t *testing.T) {
	nov, _ := ParseMonth("2026-11")
	days := []Line{dayLine("2026-11-01", "Compute", 10, 10, 0), dayLine("2026-11-02", "Compute", 20, 20, 0), dayLine("2026-11-03", "Compute", 30, 30, 0)}
	f := Project(days, nov, ByService, time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	// Two whole days at 10 and 20: a rate of 15, a deviation of 5. The
	// third day already passed the rate, so it stays as charged.
	if f.RateUsing != 2 || !near(f.RunRate, 15) || f.DaysLeft != 27 || !near(f.Forecast, 60+15*27) {
		t.Fatalf("forecast: %+v", f)
	}
	// 28 days to come; two of seven days known leave five sevenths of the
	// rate open on each, more than the deviation's 5 a day.
	if !near(f.High, 465+300) || !near(f.Low, 465-300) {
		t.Fatalf("range: %v to %v", f.Low, f.High)
	}
}

func TestProjectNeverForecastsBelowWhatIsCharged(t *testing.T) {
	nov, _ := ParseMonth("2026-11")
	days := []Line{dayLine("2026-11-01", "Compute", 100, 100, 0), dayLine("2026-11-02", "Compute", 0, 0, 0), dayLine("2026-11-03", "Compute", 1, 1, 0)}
	f := Project(days, nov, ByService, time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	if f.Low < f.Actual {
		t.Fatalf("low %v under the %v already charged", f.Low, f.Actual)
	}
}

func TestProjectWithNoCostIsEmpty(t *testing.T) {
	nov, _ := ParseMonth("2026-11")
	f := Project(nil, nov, ByService, time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	if f.Through != nil || f.Forecast != 0 || f.Lines == nil {
		t.Fatalf("empty: %+v", f)
	}
}

func TestAgainstSetsTheBudgetBeside(t *testing.T) {
	f := Forecast{Actual: 149, Forecast: 335}
	f.Against("azure_subscription:sub-prod", "budget_month_cents", 300)
	if f.Budget == nil || !near(f.Budget.Forecast, 35) || !near(f.Budget.Actual, -151) {
		t.Fatalf("budget: %+v", f.Budget)
	}
}
