package client

import (
	"strings"
	"testing"

	"github.com/orchard-suite/tally/internal/burn"
)

func TestWriteBurnSaysEachWindowAndItsRange(t *testing.T) {
	a := burn.Answer{
		Runs: 4973, Mix: burn.MixEstate, ListPrice: 92.5,
		Models: []burn.Model{{Model: "claude-sonnet-5-5", Tokens: burn.Tokens{Input: 1200, CacheRead: 6500000, Output: 300}, ListPrice: 0.0186}},
		Limits: []burn.Share{{Rate: burn.Rate{Plan: "ultra", Window: "weekly", Evidence: burn.Evidence{Days: 3, Dollars: 820, Points: 41}}, Percent: 4.1, PercentLow: 3.6, PercentHigh: 4.8}},
	}
	var b strings.Builder
	WriteBurn(&b, a)
	out := b.String()
	for _, want := range []string{
		"Run 4973 times, from the total spread by the estate's own split",
		"claude-sonnet-5-5: 1.2k input, 300 output, 6.5M cache read, 0 cache write a run",
		"$92.50",
		"ultra    weekly           4.10%  (3.60% to 4.80%)  fitted on 3 days, $820, 41 points",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	b.Reset()
	WriteBurn(&b, burn.Answer{Runs: 1, Mix: burn.MixGiven})
	if !strings.Contains(b.String(), "Run once") || !strings.Contains(b.String(), "No limit window has a fit yet") {
		t.Errorf("no fit:\n%s", b.String())
	}
}
