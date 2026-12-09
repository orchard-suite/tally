package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseBurnTakesAModelAndTokensOrARun(t *testing.T) {
	ask := func(q string) (burnAsk, error) { return parseBurn(httptest.NewRequest("GET", "/v1/burn?"+q, nil)) }

	a, err := ask("model=claude-sonnet-5-5&tokens=39000000&runs=4973")
	if err != nil || a.model != "claude-sonnet-5-5" || a.total != 39e6 || a.split || a.runs != 4973 {
		t.Errorf("a total: %+v %v", a, err)
	}
	a, err = ask("model=claude-sonnet-5-5&input=10&cache_read=90")
	if err != nil || !a.split || a.tokens.Input != 10 || a.tokens.CacheRead != 90 || a.runs != 1 {
		t.Errorf("a split, run once: %+v %v", a, err)
	}
	a, err = ask("run=b2f0c1d4-run")
	if err != nil || a.run != "b2f0c1d4-run" {
		t.Errorf("a run: %+v %v", a, err)
	}
	for q, want := range map[string]string{
		"":                                  "give a model",
		"model=claude-sonnet-5-5":           "give the tokens",
		"model=m&tokens=5&input=3":          "not both",
		"run=r1&model=m":                    "not both",
		"run=r%25":                          "not a run id",
		"model=m&tokens=-1":                 "not a count",
		"model=m&tokens=5&runs=0":           "not a positive number",
		"model=m&cache_write=lots&tokens=5": "not a count",
	} {
		if _, err := ask(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", q, err, want)
		}
	}
}
