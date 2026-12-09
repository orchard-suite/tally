package burn

import (
	"math"
	"os"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/collect/promapi"
)

var (
	sonnet = agents.Rate{Input: 3e-6, Output: 15e-6, CacheRead: 0.3e-6, CacheWrite5m: 3.75e-6, CacheWrite1h: 6e-6}
	fable  = agents.Rate{Input: 10e-6, Output: 50e-6, CacheRead: 1e-6, CacheWrite5m: 12.5e-6, CacheWrite1h: 20e-6}
	table  = agents.Table{Public: agents.Prices{"claude-sonnet-5-5": sonnet, "claude-fable-5-2": fable}}
	t0     = time.Unix(1795000000, 0).UTC()
)

func step(n int) time.Time { return t0.Add(time.Duration(n) * 15 * time.Minute) }

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPriceSplitsCacheWritesByShare(t *testing.T) {
	got := Price(sonnet, Tokens{Input: 1e6, Output: 1e6, CacheRead: 1e6, CacheWrite: 1e6}, 0.5)
	if want := 3 + 15 + 0.3 + 0.5*6 + 0.5*3.75; !near(got, want) {
		t.Errorf("price = %v, want %v", got, want)
	}
	if got := Price(sonnet, Tokens{CacheWrite: 1e6}, 2); !near(got, 6) {
		t.Errorf("a share over one is all hour-long writes: %v", got)
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPricedKeepsTheEstatesAccountsAndPricesEachKind(t *testing.T) {
	series, err := promapi.ParseMatrix(fixture(t, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{"11111111-0000-4000-8000-000000000001": "a@example.org"}
	spent, unpriced := Priced(series, ids, table, 0.5)
	want := []Spent{
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(1), Dollars: 3 + 3},
		{Account: "a@example.org", Model: "claude-fable-5-2", At: step(2), Dollars: 5},
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(2), Dollars: 0.5*6 + 0.5*3.75},
	}
	if len(spent) != len(want) {
		t.Fatalf("spent = %+v", spent)
	}
	for i, w := range want {
		g := spent[i]
		if g.Account != w.Account || g.Model != w.Model || !g.At.Equal(w.At) || !near(g.Dollars, w.Dollars) {
			t.Errorf("spent[%d] = %+v, want %+v", i, g, w)
		}
	}
	if len(unpriced) != 1 || unpriced[0] != "claude-unlisted-1" {
		t.Errorf("unpriced = %v; an account outside the estate is left out, not unpriced", unpriced)
	}
}

func TestMixIsTheModelsOwnSplit(t *testing.T) {
	samples, err := promapi.ParseVector(fixture(t, "mix.json"))
	if err != nil {
		t.Fatal(err)
	}
	mix, ok := Mix(samples, "claude-sonnet-5-5")
	if !ok {
		t.Fatal("no mix")
	}
	if !near(mix.Input, 0.1) || !near(mix.CacheRead, 0.7) || !near(mix.CacheWrite, 0.15) || !near(mix.Output, 0.05) {
		t.Errorf("mix = %+v", mix)
	}
	if _, ok := Mix(samples, "claude-opus-5-5"); ok {
		t.Error("a model the estate never ran has no mix")
	}
}

func TestFitRatesPointsPerDollar(t *testing.T) {
	spent := []Spent{
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(1), Dollars: 6},
		{Account: "a@example.org", Model: "claude-fable-5-2", At: step(2), Dollars: 5},
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(2), Dollars: 4},
	}
	resets := []promapi.Point{{Time: step(0), Value: 1795600000}, {Time: step(2), Value: 1795600000}}
	limits := []Limit{
		{Account: "a@example.org", Plan: "ultra", Window: "weekly", Resets: resets,
			Used: []promapi.Point{{Time: step(0), Value: 10}, {Time: step(1), Value: 10}, {Time: step(2), Value: 11}}},
		{Account: "a@example.org", Plan: "ultra", Window: "weekly", Scope: "Fable", Resets: resets,
			Used: []promapi.Point{{Time: step(0), Value: 5}, {Time: step(2), Value: 6}}},
	}
	rates := Fit(limits, spent, t0)
	if len(rates) != 2 {
		t.Fatalf("rates = %+v", rates)
	}
	all, scoped := rates[0], rates[1]
	if all.Scope != "" || !near(all.PerDollar, 1.0/15) || !near(all.Evidence.Dollars, 15) || all.Evidence.Points != 1 || all.Evidence.Days != 1 {
		t.Errorf("account-wide = %+v", all)
	}
	if !near(all.Low, 0) || !near(all.High, 2.0/15) {
		t.Errorf("one day's range is a point of rounding either way: %v to %v", all.Low, all.High)
	}
	if scoped.Scope != "Fable" || !near(scoped.PerDollar, 1.0/5) {
		t.Errorf("the Fable window counts only Fable's spend: %+v", scoped)
	}
	if len(all.Accounts) != 1 || all.Accounts[0] != "a@example.org" {
		t.Errorf("accounts = %v", all.Accounts)
	}
}

func TestFitSkipsResetsAndSpansBeforeSince(t *testing.T) {
	spent := []Spent{
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(1), Dollars: 100},
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(2), Dollars: 100},
		{Account: "a@example.org", Model: "claude-sonnet-5-5", At: step(3), Dollars: 10},
		{Account: "b@example.org", Model: "claude-sonnet-5-5", At: step(3), Dollars: 40},
	}
	limits := []Limit{{Account: "a@example.org", Plan: "ultra", Window: "weekly",
		Used: []promapi.Point{{Time: step(0), Value: 90}, {Time: step(1), Value: 95}, {Time: step(2), Value: 3}, {Time: step(3), Value: 4}},
		Resets: []promapi.Point{
			{Time: step(0), Value: float64(step(1).Unix())},
			{Time: step(2), Value: float64(step(1).Add(7 * 24 * time.Hour).Unix())},
		},
	}}
	limits = append(limits, Limit{Account: "b@example.org", Plan: "ultra", Window: "weekly",
		Used: []promapi.Point{{Time: step(2), Value: 100}, {Time: step(3), Value: 100}}})
	rates := Fit(limits, spent, step(1))
	if len(rates) != 1 {
		t.Fatalf("rates = %+v", rates)
	}
	r := rates[0]
	if r.Evidence.Points != 1 || !near(r.Evidence.Dollars, 10) {
		t.Errorf("only the span after the reset and after since counts, and none of a used-up window: %+v", r.Evidence)
	}
	if !r.Evidence.From.Equal(step(2)) || !r.Evidence.To.Equal(step(3)) {
		t.Errorf("evidence spans %v to %v", r.Evidence.From, r.Evidence.To)
	}
}

func TestFitRangeIsTheMiddleHalfOfTheSpend(t *testing.T) {
	day := 24 * time.Hour
	type d struct{ points, dollars float64 }
	days := []d{{1, 10}, {4, 20}, {6, 20}, {1, 50}}
	var used []promapi.Point
	var spent []Spent
	level := 0.0
	for i, x := range days {
		start := t0.Add(time.Duration(i) * day)
		used = append(used, promapi.Point{Time: start, Value: level})
		level += x.points
		used = append(used, promapi.Point{Time: start.Add(time.Hour), Value: level})
		spent = append(spent, Spent{Account: "a@example.org", Model: "claude-sonnet-5-5", At: start.Add(30 * time.Minute), Dollars: x.dollars})
	}
	rates := Fit([]Limit{{Account: "a@example.org", Plan: "ultra", Window: "weekly", Used: used}}, spent, t0)
	if len(rates) != 1 {
		t.Fatalf("rates = %+v", rates)
	}
	r := rates[0]
	if r.Evidence.Days != 4 || !near(r.PerDollar, 12.0/100) {
		t.Errorf("rate = %+v", r)
	}
	if !near(r.Low, 0.02) || !near(r.High, 0.2) {
		t.Errorf("range = %v to %v, want the spend-weighed quartiles 0.02 to 0.2", r.Low, r.High)
	}
}

func TestEstimateCountsOnlyTheModelsAWindowCovers(t *testing.T) {
	rates := []Rate{
		{Plan: "ultra", Window: "weekly", PerDollar: 0.05, Low: 0.04, High: 0.06},
		{Plan: "ultra", Window: "weekly", Scope: "Fable", PerDollar: 0.2, Low: 0.1, High: 0.3},
	}
	shares := Estimate(rates, []Model{{Model: "claude-sonnet-5-5", ListPrice: 10}}, 3)
	if len(shares) != 1 {
		t.Fatalf("a job with no Fable leaves the Fable window out: %+v", shares)
	}
	if s := shares[0]; !near(s.Percent, 1.5) || !near(s.PercentLow, 1.2) || !near(s.PercentHigh, 1.8) {
		t.Errorf("share = %+v", s)
	}
	shares = Estimate(rates, []Model{{Model: "claude-sonnet-5-5", ListPrice: 10}, {Model: "claude-fable-5-2", ListPrice: 1}}, 1)
	if len(shares) != 2 || !near(shares[0].Percent, 0.55) || !near(shares[1].Percent, 0.2) {
		t.Errorf("shares = %+v", shares)
	}
}
