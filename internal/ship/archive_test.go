package ship

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
)

func TestADeletedTranscriptIsReadFromTheArchive(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	copyTree(t, filepath.Join("testdata", "projects"), projects)
	archive := filepath.Join(dir, "archive")
	var paths []string
	quiet := time.Now().Add(-2 * ArchiveIdle)
	all, err := transcripts(projects)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range all {
		if err := os.Chtimes(p, quiet, quiet); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	a := Archive{Dir: archive, Root: projects}
	if n, err := a.Keep(paths, time.Now(), ArchiveBudget); err != nil || n != len(paths) {
		t.Fatalf("kept %d of %d: %v", n, len(paths), err)
	}
	if n, _ := a.Keep(paths, time.Now(), ArchiveBudget); n != 0 {
		t.Fatalf("kept %d again: a copy as new as its source stays", n)
	}

	// What one shipper posts from the transcripts...
	post := func(projects string) *fakeTally {
		tally := &fakeTally{works: map[string]agents.Work{}, convs: map[string]agents.Conversation{}, buckets: map[string]agents.Bucket{}}
		srv := httptest.NewServer(tally)
		defer srv.Close()
		state := filepath.Join(t.TempDir(), "ship.json")
		cfg := Config{URL: srv.URL, Token: "secret", Claude: projects, Archive: archive, T3: filepath.Join(dir, "none.sqlite"), State: state, Every: time.Minute}
		s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
		return tally
	}
	before := post(projects)
	// ...a new shipper posts the same after Claude Code deleted them all.
	if err := os.RemoveAll(projects); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	after := post(projects)
	if len(after.buckets) == 0 || len(after.buckets) != len(before.buckets) || len(after.turns) != len(before.turns) {
		t.Fatalf("buckets %d then %d, turns %d then %d", len(before.buckets), len(after.buckets), len(before.turns), len(after.turns))
	}
	for k, b := range before.buckets {
		if after.buckets[k] != b {
			t.Errorf("%s: %+v then %+v", k, b, after.buckets[k])
		}
	}
	for id, c := range before.convs {
		if after.convs[id] != c {
			t.Errorf("conversation %s: %+v then %+v: a subagent's meta file is kept too", id, c, after.convs[id])
		}
	}
}
