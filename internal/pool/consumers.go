package pool

import (
	"context"
	"slices"
	"sort"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// Consumer is one user of the Claude pool: a machine or a cluster app, as
// Claude Code names itself (host.name) in its own token metrics. Every
// consumer that turns those metrics on is counted here, which an agent
// shipper cannot do for a pod or a machine it does not run on.
type Consumer struct {
	Name string `json:"name"`
	// Cost is what the use would cost at API prices, as Claude Code reckons
	// it, over ConsumersOver.
	Cost   float64 `json:"cost"`
	Tokens float64 `json:"tokens"`
	// Subagents is the part of Tokens that subagents spent, 0 to 1.
	Subagents float64 `json:"subagents"`
}

// ConsumersOver is how far back the consumers are counted.
const ConsumersOver = "7d"

// QueryConsumers reads the Claude pool's consumers from Claude Code's own
// metrics, most costly first.
func QueryConsumers(ctx context.Context, prom *promapi.Client) ([]Consumer, error) {
	const by = `sum by (host_name) `
	cost, err := prom.Query(ctx, by+`(increase(claude_code_cost_usage_USD_total[`+ConsumersOver+`]))`)
	if err != nil {
		return nil, err
	}
	tokens, err := prom.Query(ctx, by+`(increase(claude_code_token_usage_tokens_total[`+ConsumersOver+`]))`)
	if err != nil {
		return nil, err
	}
	sub, err := prom.Query(ctx, by+`(increase(claude_code_token_usage_tokens_total{query_source!="main"}[`+ConsumersOver+`]))`)
	if err != nil {
		return nil, err
	}
	return Consumers(cost, tokens, sub), nil
}

// Consumers joins the three readings by consumer. A consumer with neither
// cost nor tokens is left out, and so is a series that names none.
func Consumers(cost, tokens, sub []promapi.Sample) []Consumer {
	by := map[string]*Consumer{}
	get := func(s promapi.Sample) *Consumer {
		name := s.Labels["host_name"]
		if name == "" {
			return nil
		}
		c, ok := by[name]
		if !ok {
			c = &Consumer{Name: name}
			by[name] = c
		}
		return c
	}
	for _, s := range cost {
		if c := get(s); c != nil {
			c.Cost += s.Value
		}
	}
	for _, s := range tokens {
		if c := get(s); c != nil {
			c.Tokens += s.Value
		}
	}
	for _, s := range sub {
		if c := get(s); c != nil {
			c.Subagents += s.Value
		}
	}
	out := make([]Consumer, 0, len(by))
	for _, c := range by {
		if c.Cost <= 0 && c.Tokens <= 0 {
			continue
		}
		if c.Tokens > 0 {
			c.Subagents /= c.Tokens
		} else {
			c.Subagents = 0
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Cost != out[b].Cost {
			return out[a].Cost > out[b].Cost
		}
		return out[a].Name < out[b].Name
	})
	return out
}

// Unnamed is pools without who used them.
func Unnamed(pools []Pool) []Pool {
	out := slices.Clone(pools)
	for i := range out {
		out[i].Consumers = nil
	}
	return out
}
