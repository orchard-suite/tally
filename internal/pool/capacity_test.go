package pool

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/collect/promapi"
)

// Two accounts over two days: one spends, resets at 18:00 with 30 points
// unspent, and starts again from zero; the other reads once. Its reset time
// jitters by a second before the reset, which is no reset.
func TestCapacityCountsSpentOfferedAndLost(t *testing.T) {
	b, err := os.ReadFile("testdata/capacity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Readings  []Reading                  `json:"readings"`
		Exhausted map[string][]promapi.Point `json:"exhausted"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 3)
	// The third day has not begun: it offers nothing.
	c := BuildCapacity(f.Readings, f.Exhausted, from, to, from.AddDate(0, 0, 2), time.UTC, time.Hour)
	if len(c.Windows) != 1 {
		t.Fatalf("windows = %+v", c.Windows)
	}
	w := c.Windows[0]
	if w.Provider != "claude" || w.Window != "weekly" || w.Accounts != 2 || len(w.Days) != 3 || w.Days[2].Offered != 0 {
		t.Fatalf("window = %+v", w)
	}
	day := 100.0 / 7
	d0, d1 := w.Days[0], w.Days[1]
	if d0.Day != "2026-11-10" || !near(d0.Spent, 30) || !near(d0.Offered, 2*day) || !near(d0.Lost, 30) || d0.Resets != 1 {
		t.Errorf("first day = %+v, want 30 spent of two accounts' day, 30 lost at one reset", d0)
	}
	if !near(d1.Spent, 20) || !near(d1.Offered, day) || d1.Lost != 0 || d1.Resets != 0 {
		t.Errorf("second day = %+v, want 20 spent of the one account that read", d1)
	}
	if !near(w.Total.Spent, 50) || !near(w.Total.Lost, 30) || !near(w.Total.Offered, 3*day) || w.Total.Resets != 1 {
		t.Errorf("total = %+v", w.Total)
	}
	if len(c.Blocked) != 1 || !near(c.Blocked[0].Total, 2) || !near(c.Blocked[0].Days[0], 2) || c.Blocked[0].Days[1] != 0 || len(c.Blocked[0].Days) != 3 {
		t.Errorf("blocked = %+v, want two hours on the first day", c.Blocked)
	}
}

func TestCapacityStepStaysUnderTheQueryLimit(t *testing.T) {
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if s := CapacityStep(from, from.AddDate(0, 0, 14)); s != 5*time.Minute {
		t.Errorf("two weeks step %v", s)
	}
	to := from.AddDate(0, 0, 60)
	if s := CapacityStep(from, to); to.Sub(from)/s > 10000 {
		t.Errorf("sixty days at %v is too many points", s)
	}
}
