package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/orchard-suite/tally/internal/burn"
)

// Burn asks tally what a job takes of each Claude limit window: q holds
// the job, as GET /v1/machine/burn takes it.
func Burn(ctx context.Context, base, token string, q url.Values) (burn.Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/machine/burn?"+q.Encode(), nil)
	if err != nil {
		return burn.Answer{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return burn.Answer{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return burn.Answer{}, fmt.Errorf("tally answered %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var a burn.Answer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return burn.Answer{}, err
	}
	return a, nil
}

// WriteBurn writes an answer for a person to read.
func WriteBurn(w io.Writer, a burn.Answer) {
	mix := map[string]string{
		burn.MixGiven:  "the tokens as given",
		burn.MixEstate: "the total spread by the estate's own split for the model",
		burn.MixRun:    "the run's own tokens",
	}[a.Mix]
	times := "once"
	if a.Runs != 1 {
		times = fmt.Sprintf("%s times", trim(a.Runs))
	}
	fmt.Fprintf(w, "Run %s, from %s.\n", times, mix)
	for _, m := range a.Models {
		t := m.Tokens
		fmt.Fprintf(w, "  %s: %s input, %s output, %s cache read, %s cache write a run, $%.2f at list price\n",
			m.Model, tokenCount(t.Input), tokenCount(t.Output), tokenCount(t.CacheRead), tokenCount(t.CacheWrite), m.ListPrice)
	}
	fmt.Fprintf(w, "List price, every run: $%.2f (the scale the limits are fitted on, not a bill)\n\n", a.ListPrice)
	if len(a.Limits) == 0 {
		fmt.Fprintln(w, "No limit window has a fit yet: tally has not seen an account's tokens and its readings together.")
		return
	}
	fmt.Fprintln(w, "Of one account's window:")
	for _, l := range a.Limits {
		name := l.Window
		if l.Scope != "" {
			name += " " + l.Scope
		}
		fmt.Fprintf(w, "  %-8s %-14s %6.2f%%  (%.2f%% to %.2f%%)  fitted on %d days, $%.0f, %s points\n",
			l.Plan, name, l.Percent, l.PercentLow, l.PercentHigh, l.Evidence.Days, l.Evidence.Dollars, trim(l.Evidence.Points))
	}
}

func trim(v float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

func tokenCount(v float64) string {
	switch {
	case v >= 1e6:
		return trim(v/1e6) + "M"
	case v >= 1e3:
		return trim(v/1e3) + "k"
	}
	return trim(v)
}
