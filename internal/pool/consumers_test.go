package pool

import (
	"testing"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

func sample(name string, v float64) promapi.Sample {
	return promapi.Sample{Labels: map[string]string{"host_name": name}, Value: v}
}

func TestConsumersJoinsSortsAndShares(t *testing.T) {
	cost := []promapi.Sample{sample("laptop", 12), sample("words", 40), sample("idle", 0)}
	tokens := []promapi.Sample{sample("laptop", 1000), sample("words", 8000), sample("idle", 0), {Labels: map[string]string{}, Value: 5}}
	sub := []promapi.Sample{sample("laptop", 250)}
	got := Consumers(cost, tokens, sub)
	if len(got) != 2 {
		t.Fatalf("want 2 consumers, got %+v", got)
	}
	if got[0].Name != "words" || got[1].Name != "laptop" {
		t.Fatalf("want the most costly first, got %+v", got)
	}
	if got[1].Subagents != 0.25 {
		t.Fatalf("want a quarter spent by subagents, got %v", got[1].Subagents)
	}
	if got[0].Subagents != 0 || got[0].Tokens != 8000 || got[0].Cost != 40 {
		t.Fatalf("words read wrong: %+v", got[0])
	}
}
