package agents

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestSkillCostsPriceEachDayAndEveryRequestThatCarriedAListing(t *testing.T) {
	d1, d2 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	tab := Table{
		Estate: map[string][]Version{"claude-opus-5-5": {{From: d2, Rate: Rate{Output: 2, CacheRead: 0.5}}}},
		Public: Prices{"claude-opus-5-5": {Output: 1, CacheRead: 0.1}},
	}
	days := []SkillDay{
		{Skill: "orrery:orrery-model", Model: "claude-opus-5-5", Day: d1, Tokens: Tokens{Output: 10}},
		{Skill: "orrery:orrery-model", Model: "claude-opus-5-5", Day: d2, Tokens: Tokens{Output: 10}},
		{Skill: "report", Model: "claude-opus-5-5", Day: d2, Tokens: Tokens{Output: 1}},
		{Skill: "report", Model: "unpriced", Day: d2, Tokens: Tokens{Output: 100}},
	}
	listings := map[string]int64{"orrery:orrery-model": 100, "orrery:orrery-catalog": 50}
	requests := []PluginRequests{
		{Plugin: "orrery", Model: "claude-opus-5-5", Day: d1, Requests: 2},
		{Plugin: "orrery", Model: "claude-opus-5-5", Day: d2, Requests: 1},
		{Plugin: "vantage", Model: "claude-opus-5-5", Day: d2, Requests: 9},
	}
	skills, plugins := SkillCosts(days, listings, requests, tab)

	model := skills["orrery:orrery-model"]
	// Driven: 10 at the public 1 on day one, 10 at the estate's 2 on day two.
	// Listing: 100 tokens in 2 requests at 0.1, and in 1 at 0.5.
	if model.DrivenTokens != 20 || !near(model.DrivenCost, 30) || model.ListingTokens != 100 || !near(model.ListingCost, 70) {
		t.Errorf("orrery-model = %+v", model)
	}
	if !near(model.Cost(), 100) {
		t.Errorf("cost is both parts: %v", model.Cost())
	}
	catalog := skills["orrery:orrery-catalog"]
	if catalog.DrivenTokens != 0 || catalog.ListingTokens != 50 || !near(catalog.ListingCost, 35) {
		t.Errorf("a skill never used still costs its listing: %+v", catalog)
	}
	report := skills["report"]
	if report.DrivenTokens != 101 || !near(report.DrivenCost, 2) {
		t.Errorf("a model with no price adds tokens and no cost: %+v", report)
	}
	if _, ok := plugins["report"]; ok {
		t.Error("a skill of no plugin is no plugin")
	}
	if p := plugins["orrery"]; p.DrivenTokens != 20 || p.ListingTokens != 150 || !near(p.Cost(), 135) {
		t.Errorf("a plugin is its skills together: %+v", p)
	}
	if _, ok := plugins["vantage"]; ok {
		t.Error("a plugin that lists nothing costs nothing for its listing")
	}
}

func TestTheStoreKeepsSkillTokensAndListingsAndForgetsAMachinesWhole(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	m := now.Truncate(time.Minute)
	b := Batch{
		Buckets:     []Bucket{{Conversation: "claude:a", Model: "claude-opus-5-5", Minute: m, Tokens: Tokens{Requests: 4, Output: 1}}},
		SkillTokens: []SkillTokens{{Conversation: "claude:a", Model: "claude-opus-5-5", Minute: m, Skill: "orrery:orrery-model", Tokens: Tokens{Requests: 1, Output: 5}}},
		Installed:   &Installed{Plugins: []InstalledPlugin{{Name: "orrery", Skills: []Listing{{Name: "orrery-model", Tokens: 100}}}}},
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, "box", b, now); err != nil {
		t.Fatal(err)
	}
	// The minute again replaces itself.
	if err := s.Apply(ctx, "box", Batch{SkillTokens: b.SkillTokens}, now); err != nil {
		t.Fatal(err)
	}
	days, err := s.SkillDays(ctx, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || len(days) != 1 || days[0].Output != 5 || !days[0].Day.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("skill days: %+v %v", days, err)
	}
	listings, err := s.ListingTokens(ctx, now.Add(-time.Hour))
	if err != nil || listings["orrery:orrery-model"] != 100 {
		t.Fatalf("listings: %v %v", listings, err)
	}
	reqs, err := s.PluginRequestDays(ctx, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || len(reqs) != 1 || reqs[0].Plugin != "orrery" || reqs[0].Requests != 4 {
		t.Fatalf("a plugin's requests are its machines': %+v %v", reqs, err)
	}
	// A new list replaces the listings with the plugins.
	if err := s.Apply(ctx, "box", Batch{Installed: &Installed{Plugins: []InstalledPlugin{}}}, now); err != nil {
		t.Fatal(err)
	}
	if listings, _ := s.ListingTokens(ctx, now.Add(-time.Hour)); len(listings) != 0 {
		t.Errorf("a plugin no longer installed lists nothing: %v", listings)
	}
	if _, err := s.Withdraw(ctx, "box"); err != nil {
		t.Fatal(err)
	}
	if days, _ := s.SkillDays(ctx, now.Add(-time.Hour), now.Add(time.Hour)); len(days) != 0 {
		t.Errorf("a withdrawn machine's skill tokens go with it: %+v", days)
	}
}

func TestValidateRefusesSkillTokensOutOfBounds(t *testing.T) {
	m := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	for name, k := range map[string]SkillTokens{
		"no skill":     {Conversation: "c", Model: "m", Minute: m},
		"part minute":  {Conversation: "c", Model: "m", Minute: m.Add(time.Second), Skill: "s"},
		"negative":     {Conversation: "c", Model: "m", Minute: m, Skill: "s", Tokens: Tokens{Output: -1}},
		"conversation": {Model: "m", Minute: m, Skill: "s"},
	} {
		if (Batch{SkillTokens: []SkillTokens{k}}).Validate() == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if (Batch{Installed: &Installed{Plugins: []InstalledPlugin{{Name: "p", Skills: []Listing{{Name: "", Tokens: 1}}}}}}).Validate() == nil {
		t.Error("a listing with no name is taken")
	}
}
