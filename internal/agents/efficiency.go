package agents

import (
	"sort"
	"strings"
	"time"
)

// Efficiency is what an hour of a person's work costs: list-price dollars
// per active hour, over the seven days up to each point. It rises when the
// same work costs more, whatever the cause, and splits exactly into three
// causes:
//
//	score = requests per active hour × context tokens per request × dollars per million context tokens
//
// Context tokens are what a request reads: input, cache writes, and cache
// reads. Dollars are every token's list price, output too.

// Block is the span an active hour is counted in: a block holding a
// person's prompt to a lead conversation is a quarter of an active hour.
const Block = 15 * time.Minute

// Window is how far back each point looks.
const Window = 7 * 24 * time.Hour

// Origins of a request.
const (
	// OriginLead is a conversation a person leads.
	OriginLead = "lead"
	// OriginSubagent is an agent a conversation started inside itself.
	OriginSubagent = "subagent"
	// OriginDelegated is a conversation another one handed work to.
	OriginDelegated = "delegated"
)

// Origin is where a conversation's requests come from.
func Origin(role, conversation string) string {
	switch {
	case role != Child:
		return OriginLead
	case strings.Contains(conversation, "/"):
		return OriginSubagent
	default:
		return OriginDelegated
	}
}

// Score is the efficiency at one point, over the Window before it, and
// what the step that ends at it spent.
type Score struct {
	Time time.Time `json:"time"`
	// Score is dollars per active hour; nil with no active hours.
	Score             *float64 `json:"score"`
	RequestsPerHour   *float64 `json:"requests_per_hour"`
	ContextPerRequest *float64 `json:"context_per_request"`
	DollarsPerMillion *float64 `json:"dollars_per_million"`
	// Lead, Subagent, and Delegated are the score's dollars by origin.
	Lead        *float64 `json:"lead"`
	Subagent    *float64 `json:"subagent"`
	Delegated   *float64 `json:"delegated"`
	ActiveHours float64  `json:"active_hours"`
	Cost        float64  `json:"cost"`
	// Step is what the step ending at Time spent, on its own.
	Step Spent `json:"step"`
}

// Spent is the work and tokens of a span.
type Spent struct {
	// Score is the span's own dollars per active hour; nil with no active hours.
	Score       *float64 `json:"score"`
	ActiveHours float64  `json:"active_hours"`
	Cost        float64  `json:"cost"`
	Requests    int64    `json:"requests"`
	Input       int64    `json:"input"`
	CacheWrite  int64    `json:"cache_write"`
	CacheRead   int64    `json:"cache_read"`
	Output      int64    `json:"output"`
}

// ModelScore is one model's share of the score at one point.
type ModelScore struct {
	Time  time.Time `json:"time"`
	Model string    `json:"model"`
	// Dollars is the model's dollars per active hour.
	Dollars float64 `json:"dollars"`
}

// bins are per-block sums, as running totals so any window is a subtraction.
type bins struct {
	start                           time.Time
	active                          []int64
	cost                            []float64
	origin                          map[string][]float64
	model                           map[string][]float64
	req, input, write, read, output []int64
}

func newBins(start time.Time, n int) *bins {
	b := &bins{start: start, active: make([]int64, n+1), cost: make([]float64, n+1), origin: map[string][]float64{}, model: map[string][]float64{},
		req: make([]int64, n+1), input: make([]int64, n+1), write: make([]int64, n+1), read: make([]int64, n+1), output: make([]int64, n+1)}
	for _, o := range []string{OriginLead, OriginSubagent, OriginDelegated} {
		b.origin[o] = make([]float64, n+1)
	}
	return b
}

// at is the block t falls in, or -1 outside.
func (b *bins) at(t time.Time) int {
	i := int(t.Sub(b.start) / Block)
	if t.Before(b.start) || i >= len(b.active)-1 {
		return -1
	}
	return i
}

func (b *bins) accumulate() {
	run := func(xs []int64) {
		for i := len(xs) - 1; i > 0; i-- {
			xs[i] = xs[i-1]
		}
		xs[0] = 0
		for i := 1; i < len(xs); i++ {
			xs[i] += xs[i-1]
		}
	}
	runF := func(xs []float64) {
		for i := len(xs) - 1; i > 0; i-- {
			xs[i] = xs[i-1]
		}
		xs[0] = 0
		for i := 1; i < len(xs); i++ {
			xs[i] += xs[i-1]
		}
	}
	for _, xs := range [][]int64{b.active, b.req, b.input, b.write, b.read, b.output} {
		run(xs)
	}
	runF(b.cost)
	for _, xs := range b.origin {
		runF(xs)
	}
	for _, xs := range b.model {
		runF(xs)
	}
}

// span is the sums of blocks [i, j).
func (b *bins) span(i, j int) Spent {
	s := Spent{ActiveHours: float64(b.active[j]-b.active[i]) * Block.Hours(), Cost: b.cost[j] - b.cost[i], Requests: b.req[j] - b.req[i],
		Input: b.input[j] - b.input[i], CacheWrite: b.write[j] - b.write[i], CacheRead: b.read[j] - b.read[i], Output: b.output[j] - b.output[i]}
	s.Score = ratio(s.Cost, s.ActiveHours)
	return s
}

// Points are the times a view is drawn at: each step boundary in zone
// after from and up to to, and to itself.
func Points(from, to time.Time, step time.Duration, zone *time.Location) []time.Time {
	var out []time.Time
	t := from.In(zone)
	if step >= 24*time.Hour {
		t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, zone)
	} else {
		t = t.Truncate(step)
	}
	for {
		if step >= 24*time.Hour {
			t = t.AddDate(0, 0, int(step/(24*time.Hour)))
		} else {
			t = t.Add(step)
		}
		if t.After(to) {
			break
		}
		out = append(out, t.UTC())
	}
	if end := to.UTC().Truncate(Block); len(out) == 0 || out[len(out)-1].Before(end) {
		out = append(out, end)
	}
	return out
}

// Efficiency scores the rows and turns at each point. rows and turns must
// reach back a Window before the first point.
func Efficiency(rows []Row, turns []TurnRow, prices Table, points []time.Time, step time.Duration) ([]Score, []ModelScore) {
	if len(points) == 0 {
		return nil, nil
	}
	start := points[0].Add(-Window - step).Truncate(Block)
	last := points[len(points)-1]
	b := newBins(start, int(last.Sub(start)/Block)+1)
	for _, t := range turns {
		if i := b.at(t.Minute); i >= 0 && t.Prompts > 0 && t.Role != Child {
			b.active[i] = 1
		}
	}
	for _, r := range rows {
		i := b.at(r.Minute)
		if i < 0 {
			continue
		}
		var cost float64
		if rate, ok := prices.Rate(r.Model, r.Minute); ok {
			cost = rate.Cost(r.Tokens)
		}
		model := Model(r.Model)
		if b.model[model] == nil {
			b.model[model] = make([]float64, len(b.active))
		}
		b.cost[i] += cost
		b.origin[Origin(r.Role, r.Conversation)][i] += cost
		b.model[model][i] += cost
		b.req[i] += r.Requests
		b.input[i] += r.Input
		b.write[i] += r.CacheWrite5m + r.CacheWrite1h
		b.read[i] += r.CacheRead
		b.output[i] += r.Output
	}
	b.accumulate()
	index := func(t time.Time) int {
		i := int(t.Sub(start) / Block)
		return max(0, min(i, len(b.active)-1))
	}
	scores := make([]Score, 0, len(points))
	var models []ModelScore
	names := make([]string, 0, len(b.model))
	for m := range b.model {
		names = append(names, m)
	}
	sort.Strings(names)
	for k, t := range points {
		j := index(t)
		i := index(t.Add(-Window))
		w := b.span(i, j)
		prev := t.Add(-step)
		if k > 0 {
			prev = points[k-1]
		}
		s := Score{Time: t, ActiveHours: w.ActiveHours, Cost: w.Cost, Step: b.span(index(prev), j)}
		context := float64(w.Input + w.CacheWrite + w.CacheRead)
		s.Score = w.Score
		s.RequestsPerHour = ratio(float64(w.Requests), w.ActiveHours)
		s.ContextPerRequest = ratio(context, float64(w.Requests))
		s.DollarsPerMillion = ratio(w.Cost*1e6, context)
		s.Lead = ratio(b.origin[OriginLead][j]-b.origin[OriginLead][i], w.ActiveHours)
		s.Subagent = ratio(b.origin[OriginSubagent][j]-b.origin[OriginSubagent][i], w.ActiveHours)
		s.Delegated = ratio(b.origin[OriginDelegated][j]-b.origin[OriginDelegated][i], w.ActiveHours)
		scores = append(scores, s)
		if w.ActiveHours == 0 {
			continue
		}
		for _, m := range names {
			if d := b.model[m][j] - b.model[m][i]; d > 0 {
				models = append(models, ModelScore{Time: t, Model: m, Dollars: d / w.ActiveHours})
			}
		}
	}
	return scores, models
}

func ratio(a, b float64) *float64 {
	if b == 0 {
		return nil
	}
	v := a / b
	return &v
}
