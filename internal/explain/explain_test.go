package explain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/annals"
	"github.com/orchard-suite/platformkit/v3/change"

	"github.com/orchard-suite/tally/internal/ledger"
)

func moved(price, quantity float64) ledger.Change {
	return ledger.Change{State: ledger.LineMoved, Change: price + quantity, PriceEffect: price, QuantityEffect: quantity}
}

func TestJudgeGivesEachLineOneState(t *testing.T) {
	someChange := []Change{{Verb: Stated, Key: "run-1"}}
	cases := []struct {
		name     string
		line     ledger.Change
		ev       Evidence
		read     bool
		want     string
		started  int
		finished int
	}{
		{"a reservation that ended", func() ledger.Change {
			c := moved(0, 40)
			c.CommitmentsBefore = []string{"ri-1"}
			return c
		}(), Evidence{Own: "azure_resource:vm", Watched: []string{"activity"}, Changes: someChange}, true, Committed, 0, 1},
		{"a price that moved alone", moved(12, 0), Evidence{Own: "azure_resource:vm", Watched: []string{"activity"}, Changes: someChange}, true, Priced, 0, 0},
		{"a change touched it", moved(0, 30), Evidence{Own: "azure_resource:vm", Changes: someChange}, true, Matched, 0, 0},
		{"watched and untouched", moved(0, 30), Evidence{Own: "azure_resource:vm", Watched: []string{"activity"}}, true, Unexplained, 0, 0},
		{"nobody reads its writes", moved(0, 30), Evidence{Own: "azure_resource:vm"}, true, Blind, 0, 0},
		{"the catalog does not hold it", moved(0, 30), Evidence{Watched: []string{"activity"}}, true, Blind, 0, 0},
		{"no change record is read", moved(0, 30), Evidence{Own: "azure_resource:vm", Watched: []string{"activity"}}, false, Blind, 0, 0},
		{"a new meter is never priced", ledger.Change{State: ledger.LineNew, Change: 5, PriceEffect: 5}, Evidence{}, true, Blind, 0, 0},
	}
	for _, c := range cases {
		l := Judge(c.line, c.ev, c.read)
		if l.Explained != c.want || len(l.Started) != c.started || len(l.Ended) != c.finished {
			t.Errorf("%s: %s, started %v, ended %v; want %s", c.name, l.Explained, l.Started, l.Ended, c.want)
		}
		if l.Changes == nil || l.Things == nil || l.Watched == nil {
			t.Errorf("%s: an empty list is a list: %+v", c.name, l)
		}
	}
}

func TestChangesKeepStatedChangesAndWritesToTheThings(t *testing.T) {
	at := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	size := int64(4000)
	stated := annals.Event{Source: "orrery", EventKey: "run-7", At: at, Actor: annals.Actor{Kind: "agent", ID: "agent-1", Email: "user@example.com"},
		Action:    annals.Action{Verb: Stated, Target: annals.Target{System: "orrery", Kind: "change", ID: "run-7"}},
		Statement: &annals.Statement{Things: []change.Ref{{Blueprint: "azure_resource", Key: "web-01"}}},
		Effects:   []annals.Effect{{Kind: CostsEffect, Subject: annals.Subject{Blueprint: "azure_resource", Key: "web-01"}, Path: "in-place", Size: &size}}}
	matched := annals.Event{Source: "orrery", EventKey: "write-1", At: at.Add(time.Hour), Cause: "run-7", Actor: annals.Actor{Kind: "system", ID: "applier"},
		Action: annals.Action{Verb: Written}, Items: []annals.Item{{System: "catalog", Kind: "azure_resource", ID: "web-01"}}, Labels: map[string]string{"operation": "Microsoft.Compute/virtualMachines/write"}}
	unstated := annals.Event{Source: "orrery", EventKey: "write-2", At: at.Add(-time.Hour), Actor: annals.Actor{Kind: "person", ID: "ref-1"},
		Action: annals.Action{Verb: Written}, Items: []annals.Item{{System: "catalog", Kind: "azure_resource_group", ID: "rg-app"}}, Labels: map[string]string{"unstated": "true"}}
	seen := annals.Event{Source: "dispatch", EventKey: "seen-1", At: at, Action: annals.Action{Verb: "change.observed"},
		Effects: []annals.Effect{{Kind: "stops", Subject: annals.Subject{Blueprint: "azure_resource", Key: "web-01"}, Verdict: "clean"}}}
	elsewhere := annals.Event{Source: "orrery", EventKey: "write-3", At: at, Action: annals.Action{Verb: Written}, Items: []annals.Item{{System: "catalog", Kind: "azure_resource", ID: "db-01"}}}

	got := Changes([]annals.Event{stated, matched, unstated, seen, elsewhere, stated}, []string{"azure_resource:web-01", "azure_resource_group:rg-app"})
	if len(got) != 3 {
		t.Fatalf("stated changes and writes to the things, each once: %+v", got)
	}
	if got[0].Key != "write-2" || !got[0].Unstated || got[0].Run != "" || got[0].Things[0] != "azure_resource_group:rg-app" {
		t.Fatalf("a write nobody stated, oldest first: %+v", got[0])
	}
	if got[1].Key != "run-7" || got[1].Run != "run-7" || len(got[1].Effects) != 1 || got[1].Actor.Email != "" {
		t.Fatalf("a stated change is its own run, with its effects, and no person's address: %+v", got[1])
	}
	if got[2].Run != "run-7" || got[2].Unstated || got[2].Operation != "Microsoft.Compute/virtualMachines/write" {
		t.Fatalf("a write its run made: %+v", got[2])
	}
}

func TestThingsOfReadsItemsStatementAndSubjects(t *testing.T) {
	ev := annals.Event{
		Items:     []annals.Item{{System: "catalog", Kind: "workload", ID: "acme-api"}, {System: "github", Kind: "repo", ID: "acme/api"}},
		Statement: &annals.Statement{Things: []change.Ref{{Blueprint: "workload", Key: "acme-api"}, {Blueprint: "workload", Key: "acme-web"}}},
		Effects:   []annals.Effect{{Subject: annals.Subject{Blueprint: "database", Key: "acme-db"}}},
	}
	got := ThingsOf(ev)
	want := []string{"workload:acme-api", "workload:acme-web", "database:acme-db"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%v, want %v", got, want)
		}
	}
}

func TestCoveredNeedsALogReadThroughThePeriod(t *testing.T) {
	nov := ledger.MonthPeriod(ledger.Month{Time: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)})
	dec := ledger.MonthPeriod(ledger.Month{Time: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	at := func(s string) *time.Time { v, _ := time.Parse(time.RFC3339, s); return &v }
	cases := []struct {
		p    ledger.Period
		read *time.Time
		want bool
	}{
		{nov, at("2026-12-07T14:50:00Z"), true},
		{nov, at("2026-11-20T00:00:00Z"), false},
		{nov, nil, false},
		{dec, at("2026-12-07T00:10:00Z"), true},
		{dec, at("2026-12-06T23:00:00Z"), false},
	}
	for i, c := range cases {
		if got := Covered(c.read, c.p, now); got != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func TestALineKeepsItsDifferenceBesideItsState(t *testing.T) {
	raw, err := json.Marshal(Judge(moved(12, 0), Evidence{}, true))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["state"] != ledger.LineMoved || got["change"] != 12.0 || got["explained"] != Priced {
		t.Fatalf("%s", raw)
	}
}
