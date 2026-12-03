package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Views are the read-only series a dashboard draws for the machines a
// view token may see: the efficiency score and its causes, cost by model,
// the setup changes that may explain a move, and quota drawdown. Each is
// GET /v1/views/<name>?from=&to=&step=, from and to as RFC 3339 or Unix
// milliseconds and step day or hour, and answers a JSON array. Changes
// takes notable=true for the notable ones alone.

// ParseViewTokens reads VIEW_TOKENS: machine+machine=hex sha256 of a view
// token, comma separated. The map is the hash to the machines it sees.
func ParseViewTokens(s string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		names, hash, ok := strings.Cut(part, "=")
		hash = strings.ToLower(strings.TrimSpace(hash))
		var machines []string
		for _, m := range strings.Split(names, "+") {
			if m = strings.TrimSpace(m); m != "" {
				machines = append(machines, m)
			}
		}
		if b, err := hex.DecodeString(hash); !ok || len(machines) == 0 || err != nil || len(b) != sha256.Size {
			return nil, fmt.Errorf("VIEW_TOKENS: want machine+machine=<sha256 hex>, got an entry for %q", names)
		}
		slices.Sort(machines)
		out[hash] = machines
	}
	return out, nil
}

// Viewer is the machines r's view token sees, or none.
func (c *Collector) Viewer(r *http.Request) []string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return c.viewers[hex.EncodeToString(sum[:])]
}

// viewFor is how long a view's answer is reused: a dashboard's panels
// share one reading.
const viewFor = time.Minute

// maxView is the longest span a view draws.
const maxView = 400 * 24 * time.Hour

type viewCache struct {
	mu      sync.Mutex
	entries map[string]cached
}

type cached struct {
	at    time.Time
	value any
}

func (v *viewCache) get(key string, make func() (any, error)) (any, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	if e, ok := v.entries[key]; ok && now.Sub(e.at) < viewFor {
		return e.value, nil
	}
	value, err := make()
	if err != nil {
		return nil, err
	}
	if v.entries == nil {
		v.entries = map[string]cached{}
	}
	for k, e := range v.entries {
		if now.Sub(e.at) >= viewFor {
			delete(v.entries, k)
		}
	}
	v.entries[key] = cached{at: now, value: value}
	return value, nil
}

// span is a view's from, to, and step.
type span struct {
	from, to time.Time
	step     time.Duration
}

func (s span) key(view string, machines []string) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d", view, strings.Join(machines, "+"), s.from.Unix()/60, s.to.Unix()/60, s.step)
}

func parseSpan(r *http.Request, now time.Time) (span, error) {
	s := span{to: now, step: 24 * time.Hour}
	at := func(v string) (time.Time, error) {
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
			return time.UnixMilli(ms).UTC(), nil
		}
		return time.Parse(time.RFC3339, v)
	}
	var err error
	q := r.URL.Query()
	if v := q.Get("to"); v != "" {
		if s.to, err = at(v); err != nil {
			return s, fmt.Errorf("to: %w", err)
		}
	}
	if s.to.After(now) {
		s.to = now
	}
	s.from = s.to.AddDate(0, 0, -30)
	if v := q.Get("from"); v != "" {
		if s.from, err = at(v); err != nil {
			return s, fmt.Errorf("from: %w", err)
		}
	}
	switch q.Get("step") {
	case "", "day":
	case "hour":
		s.step = time.Hour
	default:
		return s, fmt.Errorf("step: want day or hour")
	}
	if !s.from.Before(s.to) || s.to.Sub(s.from) > maxView {
		return s, fmt.Errorf("from must come before to, at most %d days before", int(maxView.Hours()/24))
	}
	return s, nil
}

// View is GET /v1/views/{view}.
func (c *Collector) View(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	machines := c.Viewer(r)
	if len(machines) == 0 {
		c.log.WarnContext(ctx, "view refused", "reason", "no token or an unknown token")
		http.Error(w, "unknown token", http.StatusUnauthorized)
		return
	}
	view := r.PathValue("view")
	sp, err := parseSpan(r, time.Now().UTC())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var value any
	switch view {
	case "efficiency", "models":
		value, err = c.views.get(sp.key("efficiency", machines), func() (any, error) { return c.efficiency(ctx, machines, sp) })
		if err == nil {
			if view == "efficiency" {
				value = value.(scored).scores
			} else {
				value = value.(scored).models
			}
		}
	case "changes":
		value, err = c.views.get(sp.key(view, machines), func() (any, error) { return c.changes(ctx, machines, sp) })
		if err == nil && r.URL.Query().Get("notable") == "true" {
			value = slices.DeleteFunc(slices.Clone(value.([]ChangeView)), func(c ChangeView) bool { return !c.Notable })
		}
	case "drawdown":
		value, err = c.views.get(sp.key(view, nil), func() (any, error) { return c.drawdown(ctx, sp) })
	default:
		http.Error(w, "no such view", http.StatusNotFound)
		return
	}
	if err != nil {
		c.log.ErrorContext(ctx, "view not read", "view", view, "error", err)
		http.Error(w, "not read", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(value)
}

type scored struct {
	scores []Score
	models []ModelScore
}

func (c *Collector) efficiency(ctx context.Context, machines []string, sp span) (scored, error) {
	points := Points(sp.from, sp.to, sp.step, c.zone)
	from := points[0].Add(-Window - sp.step)
	to := points[len(points)-1]
	rows, err := c.store.Rows(ctx, from, to)
	if err != nil {
		return scored{}, err
	}
	turns, err := c.store.Turns(ctx, from, to)
	if err != nil {
		return scored{}, err
	}
	rows = slices.DeleteFunc(rows, func(x Row) bool { return !slices.Contains(machines, x.Machine) })
	turns = slices.DeleteFunc(turns, func(x TurnRow) bool { return !slices.Contains(machines, x.Machine) })
	scores, models := Efficiency(rows, turns, c.Prices(), points, sp.step)
	if models == nil {
		models = []ModelScore{}
	}
	return scored{scores: scores, models: models}, nil
}

// ChangeView is one change as a dashboard marks it.
type ChangeView struct {
	Change
	// Text says the change in one line.
	Text string `json:"text"`
}

func (c *Collector) changes(ctx context.Context, machines []string, sp span) ([]ChangeView, error) {
	setups, err := c.store.Setups(ctx, machines)
	if err != nil {
		return nil, err
	}
	out := []ChangeView{}
	for _, ch := range Changes(setups) {
		if ch.Time.Before(sp.from) || !ch.Time.Before(sp.to) {
			continue
		}
		out = append(out, ChangeView{Change: ch, Text: fmt.Sprintf("%s %s %s (%+d tokens) on %s", ch.Kind, ch.Name, ch.Change, ch.Delta, ch.Machine)})
	}
	return out, nil
}

func (c *Collector) drawdown(ctx context.Context, sp span) ([]Drawn, error) {
	rs, err := c.store.Readings(ctx, sp.from, sp.to)
	if err != nil {
		return nil, err
	}
	return Drawdown(rs), nil
}
