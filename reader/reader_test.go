package reader

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// home is a person's home with one Claude Code transcript.
func home(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	src := filepath.Join("..", "internal", "ship", "testdata", "projects", "-home-user-src-demo", "11111111-1111-4111-8111-111111111111.jsonl")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(h, ".claude", "projects", "-home-user-src-demo", "11111111-1111-4111-8111-111111111111.jsonl")
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestAPartTallyDidNotTakeIsSentAgainAndATakenOneLeaves(t *testing.T) {
	c := Config{Home: home(t), Dir: t.TempDir(), Host: "demo-mac"}
	ctx := context.Background()

	first, err := Read(ctx, c, Look{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Part == "" || len(first.Buckets) == 0 || first.Host != "demo-mac" {
		t.Fatalf("the first read sends the machine's history: %+v", first)
	}
	// Tender's post was lost: tally names no part, so the same one comes.
	again, err := Read(ctx, c, Look{Took: "someone-else"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Part != first.Part || len(again.Buckets) != len(first.Buckets) {
		t.Fatalf("a part tally did not take is sent again: got %q, want %q", again.Part, first.Part)
	}
	// Tally took it, and nothing grew: the next report is empty.
	next, err := Read(ctx, c, Look{Took: first.Part})
	if err != nil {
		t.Fatal(err)
	}
	if next.Part != "" || len(next.Buckets) != 0 {
		t.Fatalf("a taken part leaves, and nothing new is read again: %+v", next)
	}
}
