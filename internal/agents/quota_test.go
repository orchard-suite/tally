package agents

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

type ranger struct{ froms []time.Time }

func (r *ranger) QueryRange(_ context.Context, _ string, from, to time.Time, step time.Duration) ([]promapi.Series, error) {
	r.froms = append(r.froms, from)
	s := promapi.Series{Labels: map[string]string{"provider": "claude", "account": "one@example.com", "window": "weekly"}}
	for t := from; !t.After(to); t = t.Add(step) {
		s.Points = append(s.Points, promapi.Point{Time: t, Value: 40})
	}
	return []promapi.Series{s}, nil
}

func TestQuotasReadBackThirtyDaysThenFromTheLastReading(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 3, 12, 7, 0, 0, time.UTC)
	r := &ranger{}
	q := NewQuotas(store, r, slog.New(slog.NewTextHandler(io.Discard, nil)))
	q.now = func() time.Time { return now }
	ctx := context.Background()
	if err := q.round(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := q.round(ctx); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC); !r.froms[0].Equal(want) {
		t.Errorf("first round from %s, want %s", r.froms[0], want)
	}
	if want := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC); !r.froms[1].Equal(want) {
		t.Errorf("second round from %s, want the last reading %s", r.froms[1], want)
	}
	rs, err := store.Readings(ctx, now.Add(-31*24*time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if want := 30*96 + 1 + 4; len(rs) != want {
		t.Errorf("%d readings, want %d: the overlap stores once", len(rs), want)
	}
}
