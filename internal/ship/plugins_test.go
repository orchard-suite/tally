package ship

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
)

const installedFile = `{"version":2,"plugins":{
 "orrery@estate":[{"scope":"user","installPath":"/Users/someone/.claude/plugins/cache/estate/orrery/1.2.0","version":"1.2.0"},{"scope":"project","version":"1.3.0"}],
 "vantage@estate":[{"scope":"user","version":"2.0.0"}],
 "gone@estate":[]}}`

func TestReadInstalledReadsNamesMarketplacesAndVersionsOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "installed_plugins.json")
	if err := os.WriteFile(path, []byte(installedFile), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadInstalled(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []agents.InstalledPlugin{{Name: "orrery", Marketplace: "estate", Version: "1.3.0"}, {Name: "vantage", Marketplace: "estate", Version: "2.0.0"}}
	if !reflect.DeepEqual(got.Plugins, want) {
		t.Fatalf("one plugin a machine, its newest version, and none with no install: %+v", got.Plugins)
	}
	none, err := ReadInstalled(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || none.Plugins == nil || len(none.Plugins) != 0 {
		t.Fatalf("a machine with no record has no plugins, and says so: %+v %v", none, err)
	}
}

func TestAPlaceKeptUnderEarlierRulesIsReadAgain(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	recent, old := filepath.Join(projects, "p", "recent.jsonl"), filepath.Join(projects, "p", "old.jsonl")
	if err := os.MkdirAll(filepath.Dir(recent), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{recent, old} {
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-90 * 24 * time.Hour)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "ship.json")
	// A place with no version: kept before a plugin's use left a route.
	if err := os.WriteFile(state, []byte(`{"files":{"`+recent+`":{"offset":3},"`+old+`":{"offset":3},"/elsewhere/ion.jsonl":{"size":9},"`+projects+`-old/p/x.jsonl":{"size":7}},"known":{},"sent":{},"active":{"claude:a":{"seen":[],"buckets":[],"uses":[{"Model":"m","Kind":"skill","Name":"orrery:orrery-model","Minute":60,"count":2}],"last":"2026-11-15T10:00:00Z"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{URL: "http://tally.invalid", Token: "secret", Claude: projects, State: state, Every: time.Minute}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{recent, old} {
		if _, kept := s.files[p]; kept {
			t.Errorf("%s is read again from its start, however old", p)
		}
	}
	if s.files["/elsewhere/ion.jsonl"].Size != 9 || s.files[projects+"-old/p/x.jsonl"].Size != 7 {
		t.Errorf("another agent's file keeps its place: %+v", s.files)
	}
	if _, held := s.convs["claude:a"]; held {
		t.Error("an active conversation is built again from its transcript, so the replies it claimed are read under the new rules")
	}
	s.convs["claude:a"] = NewConv()
	s.convs["claude:a"].Last = time.Now()
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	again, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, held := again.convs["claude:a"]; !held {
		t.Error("a place kept under these rules is read on from where it was")
	}
	_ = context.Background
}

func TestListingsCountEachSkillAndCommandAPluginListsAsTheAgentDoes(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, text string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 30 characters of description; a folded one over two lines; a command with none.
	write("skills/model/SKILL.md", "---\nname: orrery-model\ndescription: \"Put something in the catalog.\"\n---\nBody is never read.\n")
	write("skills/folded/SKILL.md", "---\ndescription: >\n  Read the\n  catalog.\n---\n")
	write("commands/sync.md", "# no front matter\n")
	got := Listings("orrery", dir)
	want := []agents.Listing{
		{Name: "folded", Tokens: int64((len("orrery:folded") + len("Read the catalog.") + 2) / 3)},
		{Name: "orrery-model", Tokens: int64((len("orrery:orrery-model") + len("Put something in the catalog.") + 2) / 3)},
		{Name: "sync", Tokens: int64((len("orrery:sync") + 2) / 3)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listings = %+v, want %+v", got, want)
	}
	if Listings("orrery", "") != nil || Listings("orrery", filepath.Join(dir, "missing")) != nil {
		t.Error("no folder lists nothing")
	}
}

func TestReadInstalledListsTheNewestInstallsSkills(t *testing.T) {
	dir := t.TempDir()
	newest := filepath.Join(dir, "orrery", "1.3.0")
	if err := os.MkdirAll(filepath.Join(newest, "skills", "catalog"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newest, "skills", "catalog", "SKILL.md"), []byte("---\ndescription: Ask it.\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "installed_plugins.json")
	record := `{"plugins":{"orrery@estate":[{"version":"1.2.0","installPath":"` + filepath.Join(dir, "orrery", "1.2.0") + `"},{"version":"1.3.0","installPath":"` + newest + `"}]}}`
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadInstalled(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Plugins) != 1 || len(got.Plugins[0].Skills) != 1 || got.Plugins[0].Skills[0].Name != "catalog" {
		t.Fatalf("the newest install's skills: %+v", got.Plugins)
	}
}
