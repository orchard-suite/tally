package agents

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// Reading is one account's used percent of one quota window at one minute.
type Reading struct {
	Provider string
	Account  string
	Scope    string
	Window   string
	Minute   time.Time
	Used     float64
}

// SaveReadings stores readings; a reading for a minute already kept
// replaces it.
func (s *Store) SaveReadings(ctx context.Context, rs []Reading) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO quota (provider, account, scope, window, minute, used) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range rs {
		if _, err := st.ExecContext(ctx, r.Provider, r.Account, r.Scope, r.Window, r.Minute.Unix(), r.Used); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LastReading is the newest minute any reading was kept for, or zero.
func (s *Store) LastReading(ctx context.Context) (time.Time, error) {
	var minute int64
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(minute), 0) FROM quota`).Scan(&minute); err != nil || minute == 0 {
		return time.Time{}, err
	}
	return time.Unix(minute, 0).UTC(), nil
}

// Readings are every reading from from up to to, oldest first.
func (s *Store) Readings(ctx context.Context, from, to time.Time) ([]Reading, error) {
	r, err := s.db.QueryContext(ctx, `SELECT provider, account, scope, window, minute, used FROM quota WHERE minute >= ? AND minute < ? ORDER BY minute`, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []Reading
	for r.Next() {
		var x Reading
		var minute int64
		if err := r.Scan(&x.Provider, &x.Account, &x.Scope, &x.Window, &minute, &x.Used); err != nil {
			return nil, err
		}
		x.Minute = time.Unix(minute, 0).UTC()
		out = append(out, x)
	}
	return out, r.Err()
}

// Ranger reads a range of a metric's history.
type Ranger interface {
	QueryRange(ctx context.Context, expr string, from, to time.Time, step time.Duration) ([]promapi.Series, error)
}

// QuotaExpr is every subscription account's used percent of each window.
const QuotaExpr = `max by (provider, account, scope, window) (llm_quota_used_percent)`

// QuotaStep is how often a reading is kept.
const QuotaStep = 15 * time.Minute

// QuotaBack is how far back the first round reads: as far as the metric
// store keeps.
const QuotaBack = 30 * 24 * time.Hour

// Quotas keeps subscription quota readings in the store, so drawdown has
// a history longer than the metric store keeps. Each round reads from the
// last reading it kept, or QuotaBack on the first.
type Quotas struct {
	store *Store
	prom  Ranger
	log   *slog.Logger
	now   func() time.Time
}

// NewQuotas keeps prom's quota readings in store.
func NewQuotas(store *Store, prom Ranger, log *slog.Logger) *Quotas {
	return &Quotas{store: store, prom: prom, log: log, now: time.Now}
}

// Name is the collector's name.
func (q *Quotas) Name() string { return "quota" }

// Interval is how often a round runs.
func (q *Quotas) Interval() time.Duration { return QuotaStep }

// Run keeps readings until ctx ends.
func (q *Quotas) Run(ctx context.Context, done func(ok bool)) error {
	return collect.Every(ctx, q.Name(), q.Interval(), q.log, done, q.round)
}

func (q *Quotas) round(ctx context.Context) error {
	now := q.now().UTC().Truncate(QuotaStep)
	from := now.Add(-QuotaBack)
	last, err := q.store.LastReading(ctx)
	if err != nil {
		return err
	}
	if last.After(from) {
		from = last
	}
	series, err := q.prom.QueryRange(ctx, QuotaExpr, from, now, QuotaStep)
	if err != nil {
		return err
	}
	var rs []Reading
	for _, s := range series {
		for _, p := range s.Points {
			rs = append(rs, Reading{Provider: s.Labels["provider"], Account: s.Labels["account"], Scope: s.Labels["scope"], Window: s.Labels["window"],
				Minute: p.Time.UTC().Truncate(time.Minute), Used: p.Value})
		}
	}
	q.log.InfoContext(ctx, "quota readings kept", "from", from, "to", now, "readings", len(rs))
	return q.store.SaveReadings(ctx, rs)
}

// Drawn is one quota pool at one minute: its accounts, and how much of the
// pool they have used, each account worth an equal share.
type Drawn struct {
	Time     time.Time `json:"time"`
	Provider string    `json:"provider"`
	Scope    string    `json:"scope"`
	Window   string    `json:"window"`
	Accounts int       `json:"accounts"`
	Used     float64   `json:"used"`
}

// Drawdown pools readings by provider, scope, and window at each minute.
// It names no account.
func Drawdown(rs []Reading) []Drawn {
	type key struct {
		provider, scope, window string
		minute                  time.Time
	}
	sums := map[key]*Drawn{}
	for _, r := range rs {
		k := key{r.Provider, r.Scope, r.Window, r.Minute}
		d := sums[k]
		if d == nil {
			d = &Drawn{Time: r.Minute, Provider: r.Provider, Scope: r.Scope, Window: r.Window}
			sums[k] = d
		}
		d.Accounts++
		d.Used += r.Used
	}
	out := make([]Drawn, 0, len(sums))
	for _, d := range sums {
		d.Used /= float64(d.Accounts)
		out = append(out, *d)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].Time.Equal(out[b].Time) {
			return out[a].Time.Before(out[b].Time)
		}
		return out[a].Provider+out[a].Scope+out[a].Window < out[b].Provider+out[b].Scope+out[b].Window
	})
	return out
}
