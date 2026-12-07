// Package explain says why each line of a cost difference moved (Orchard
// decision 1014). It sets beside each moved line the changes the change
// record holds for its thing, the group that holds it, and the account,
// in both periods; the causes Tally holds itself (a commitment that
// started or ended, a price that moved while the quantity held); whether
// anyone reads the writes to its thing; and the open right-sizing advice
// on it. Each line gets one of five states, and a line nothing explains
// is said to be unexplained only when its thing is watched: otherwise it
// is blind. It names evidence and judges nothing.
package explain

import (
	"sort"
	"time"

	"github.com/orchard-suite/platformkit/v3/annals"

	"github.com/orchard-suite/tally/internal/ledger"
)

// The states of a moved line.
const (
	// Committed: a commitment started or ended on it.
	Committed = "committed"
	// Priced: its price moved and its quantity held.
	Priced = "priced"
	// Matched: the change record names changes to its things.
	Matched = "matched"
	// Unexplained: its thing is watched for writes, and nothing touched it.
	Unexplained = "unexplained"
	// Blind: nobody reads the writes to its thing, so nothing can be said.
	Blind = "blind"
)

// States lists them, the strongest evidence first: the causes Tally holds
// itself are certain, a matched change is a candidate a reader weighs.
var States = []string{Committed, Priced, Matched, Unexplained, Blind}

// The change records a line reads.
const (
	Stated  = "change.stated"
	Written = "change.written"
)

// CostsEffect is the effect kind a statement names for a cost it expects.
const CostsEffect = "costs"

// Explanation is a difference with each moved line explained.
type Explanation struct {
	Scope          string          `json:"scope"`
	Before         ledger.Period   `json:"before_period"`
	After          ledger.Period   `json:"after_period"`
	By             string          `json:"by"`
	Basis          string          `json:"cost"`
	BeforeTotal    float64         `json:"before"`
	AfterTotal     float64         `json:"after"`
	Change         float64         `json:"change"`
	PriceEffect    float64         `json:"price_effect"`
	QuantityEffect float64         `json:"quantity_effect"`
	Final          map[string]bool `json:"final"`
	// ChangesRead says the change record was read. Without it no line can
	// be matched or unexplained, and each is blind.
	ChangesRead bool `json:"changes_read"`
	// States counts the lines in each state.
	States map[string]int `json:"states"`
	// Lines are the moved lines, the largest change first.
	Lines []Line `json:"lines"`
	// More is how many moved lines the limit left out.
	More int `json:"more,omitempty"`
}

// Moved is a moved line as the difference has it. Embedded by this name,
// its own Change and State fields are never shadowed.
type Moved = ledger.Change

// Line is one moved line and what is known of why.
type Line struct {
	Moved
	// Explained is the line's one state.
	Explained string `json:"explained"`
	// Things are the catalog entities the line was read for: its own, the
	// group's, and the account's, blueprint:key.
	Things []string `json:"things"`
	// Watched names the activity logs that read the writes to the line's
	// own thing through the after period; none is blind.
	Watched []string `json:"watched"`
	// Started and Ended are the commitments that covered it only after,
	// or only before.
	Started []string `json:"commitments_started,omitempty"`
	Ended   []string `json:"commitments_ended,omitempty"`
	// Changes are the changes to its things in either period, oldest
	// first.
	Changes []Change `json:"changes"`
	// Advice is the open right-sizing advice on its resource.
	Advice []Advice `json:"advice,omitempty"`
}

// Change is one change the change record holds: a stated change, or a
// write an activity log read.
type Change struct {
	Verb   string    `json:"verb"`
	Source string    `json:"source"`
	Key    string    `json:"key"`
	At     time.Time `json:"at"`
	// Actor is who made it, as the change record shows them to Tally.
	Actor annals.Actor `json:"actor"`
	// Run is the stated change it belongs to: its own key for a stated
	// change, its run for a write a gated run made, empty for a write
	// nobody stated.
	Run      string `json:"run,omitempty"`
	Unstated bool   `json:"unstated,omitempty"`
	// Operation is what an activity log says the write did.
	Operation string `json:"operation,omitempty"`
	// Things are the line's things it touched.
	Things []string `json:"things"`
	// Effects are what a stated change said it would do.
	Effects []annals.Effect `json:"effects,omitempty"`
	// Outcomes set each stated costs effect beside the cost measured over
	// the next full period.
	Outcomes []Outcome `json:"outcomes,omitempty"`
}

// Outcome is a stated costs effect beside what its subject's cost did:
// the full month before the change against the first full month after it.
type Outcome struct {
	Subject string        `json:"subject"`
	Stated  *int64        `json:"stated_size,omitempty"`
	Before  ledger.Period `json:"before_period"`
	After   ledger.Period `json:"after_period"`
	// Measured is the subject's cost after less before; empty while the
	// ledger holds none of the subject's cost.
	Measured *float64 `json:"measured,omitempty"`
	// Complete says the month after has ended.
	Complete bool `json:"complete"`
}

// Advice is open right-sizing advice on one resource.
type Advice struct {
	Resource       string  `json:"resource"`
	Kind           string  `json:"kind"`
	Change         string  `json:"change"`
	From           string  `json:"from,omitempty"`
	To             string  `json:"to,omitempty"`
	SavingsPerYear float64 `json:"savings_per_year"`
	Currency       string  `json:"currency,omitempty"`
}

// Evidence is what a line's state is judged from, gathered for it.
type Evidence struct {
	// Things are the line's things, its own first; Own is empty when the
	// catalog does not hold the line's own thing.
	Things []string
	Own    string
	// Watched are the logs that read writes to Own through the period.
	Watched []string
	Changes []Change
	Advice  []Advice
}

// Judge gives a moved line its state from its evidence: a commitment that
// started or ended, then a price that moved while the quantity held, then
// a change to its things; with none, unexplained when its own thing is
// watched and blind otherwise.
func Judge(c ledger.Change, ev Evidence, changesRead bool) Line {
	l := Line{Moved: c, Things: nonNil(ev.Things), Watched: nonNil(ev.Watched), Changes: ev.Changes, Advice: ev.Advice}
	if l.Changes == nil {
		l.Changes = []Change{}
	}
	l.Started, l.Ended = differ(c.CommitmentsBefore, c.CommitmentsAfter)
	switch {
	case len(l.Started) > 0 || len(l.Ended) > 0:
		l.Explained = Committed
	case priced(c):
		l.Explained = Priced
	case len(l.Changes) > 0:
		l.Explained = Matched
	case changesRead && ev.Own != "" && len(ev.Watched) > 0:
		l.Explained = Unexplained
	default:
		l.Explained = Blind
	}
	return l
}

// priced is a line whose price moved while its quantity held: a meter in
// both periods whose quantity effect is under half a cent.
func priced(c ledger.Change) bool {
	return c.State == ledger.LineMoved && abs(c.QuantityEffect) < 0.005 && abs(c.PriceEffect) >= 0.005
}

// differ is what is only in after (started) and only in before (ended).
func differ(before, after []string) (started, ended []string) {
	in := func(list []string, s string) bool {
		for _, v := range list {
			if v == s {
				return true
			}
		}
		return false
	}
	for _, a := range after {
		if !in(before, a) {
			started = append(started, a)
		}
	}
	for _, b := range before {
		if !in(after, b) {
			ended = append(ended, b)
		}
	}
	return started, ended
}

// ThingsOf is every catalog entity an event names, as Annals finds it:
// its catalog items, its statement's things, and its effects' subjects.
func ThingsOf(ev annals.Event) []string {
	seen := map[string]bool{}
	var out []string
	add := func(blueprint, key string) {
		if blueprint == "" || key == "" {
			return
		}
		t := blueprint + ":" + key
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, it := range ev.Items {
		if it.System == "catalog" {
			add(it.Kind, it.ID)
		}
	}
	if ev.Statement != nil {
		for _, t := range ev.Statement.Things {
			add(t.Blueprint, t.Key)
		}
	}
	for _, ef := range ev.Effects {
		add(ef.Subject.Blueprint, ef.Subject.Key)
	}
	return out
}

// Changes turns the change record's events into the changes to a set of
// things, oldest first: stated changes and writes, each once.
func Changes(events []annals.Event, things []string) []Change {
	want := map[string]bool{}
	for _, t := range things {
		want[t] = true
	}
	seen := map[string]bool{}
	var out []Change
	for _, ev := range events {
		if ev.Action.Verb != Stated && ev.Action.Verb != Written {
			continue
		}
		var touched []string
		for _, t := range ThingsOf(ev) {
			if want[t] {
				touched = append(touched, t)
			}
		}
		id := ev.Source + "\x00" + ev.EventKey
		if len(touched) == 0 || seen[id] {
			continue
		}
		seen[id] = true
		c := Change{Verb: ev.Action.Verb, Source: ev.Source, Key: ev.EventKey, At: ev.At.UTC(), Things: touched,
			Actor: annals.Actor{Kind: ev.Actor.Kind, ID: ev.Actor.ID, OnBehalfOf: ev.Actor.OnBehalfOf}}
		switch ev.Action.Verb {
		case Stated:
			c.Run = ev.EventKey
			c.Effects = ev.Effects
		case Written:
			c.Run = ev.Cause
			c.Unstated = ev.Labels["unstated"] == "true" || ev.Cause == ""
			c.Operation = ev.Labels["operation"]
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// Covered says a log has read through a period: its last read is on or
// after the period's end, or, for a period not yet over, today.
func Covered(lastRead *time.Time, p ledger.Period, now time.Time) bool {
	if lastRead == nil {
		return false
	}
	need := p.To
	if today := now.UTC().Truncate(24 * time.Hour); today.Before(need) {
		need = today
	}
	return !lastRead.Before(need)
}

// Count tallies the lines in each state; every state is named.
func Count(lines []Line) map[string]int {
	out := map[string]int{}
	for _, s := range States {
		out[s] = 0
	}
	for _, l := range lines {
		out[l.Explained]++
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
