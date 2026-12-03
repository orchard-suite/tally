package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var opus = Rate{Input: 5e-06, CacheWrite5m: 6.25e-06, CacheWrite1h: 1e-05, CacheRead: 5e-07, Output: 2.5e-05}

func TestTheScoreIsDollarsPerActiveHourAndSplitsIntoItsCauses(t *testing.T) {
	at := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	// One person prompts in two blocks: half an active hour. A notice and a
	// child's prompt add none.
	turns := []TurnRow{
		{Machine: "m", Conversation: "c:lead", Role: Lead, Minute: at, Prompts: 1},
		{Machine: "m", Conversation: "c:lead", Role: Lead, Minute: at.Add(16 * time.Minute), Prompts: 2},
		{Machine: "m", Conversation: "c:lead", Role: Lead, Minute: at.Add(40 * time.Minute), Notices: 1},
		{Machine: "m", Conversation: "c:fork", Role: Child, Minute: at.Add(50 * time.Minute), Prompts: 1},
	}
	rows := []Row{
		{Machine: "m", Conversation: "c:lead", Role: Lead, Model: "claude-opus-5-5", Minute: at, Tokens: Tokens{Requests: 2, Input: 1000, CacheRead: 100000, Output: 2000}},
		{Machine: "m", Conversation: "c:lead/a1", Role: Child, Model: "claude-opus-5-5", Minute: at.Add(time.Minute), Tokens: Tokens{Requests: 1, CacheWrite1h: 20000, Output: 1000}},
		{Machine: "m", Conversation: "c:fork", Role: Child, Model: "claude-sonnet-5-5", Minute: at.Add(50 * time.Minute), Tokens: Tokens{Requests: 1, Input: 10000}},
	}
	prices := Prices{"claude-opus-5-5": opus, "claude-sonnet-5-5": {Input: 3e-06, Output: 1.5e-05}}.Table()
	end := at.Add(2 * time.Hour)
	scores, models := Efficiency(rows, turns, prices, []time.Time{end}, time.Hour)
	if len(scores) != 1 {
		t.Fatalf("%d scores", len(scores))
	}
	s := scores[0]
	lead := 1000*5e-06 + 100000*5e-07 + 2000*2.5e-05
	sub := 20000*1e-05 + 1000*2.5e-05
	del := 10000 * 3e-06
	cost := lead + sub + del
	if s.ActiveHours != 0.5 || !near(s.Cost, cost) || !near(*s.Score, cost/0.5) {
		t.Fatalf("active %v cost %v score %v, want 0.5, %v, %v", s.ActiveHours, s.Cost, *s.Score, cost, cost/0.5)
	}
	if !near(*s.Lead, lead/0.5) || !near(*s.Subagent, sub/0.5) || !near(*s.Delegated, del/0.5) {
		t.Errorf("origins %v %v %v", *s.Lead, *s.Subagent, *s.Delegated)
	}
	if product := *s.RequestsPerHour * *s.ContextPerRequest * *s.DollarsPerMillion / 1e6; !near(product, *s.Score) {
		t.Errorf("causes multiply to %v, not the score %v", product, *s.Score)
	}
	if *s.RequestsPerHour != 8 || *s.ContextPerRequest != 131000/4.0 {
		t.Errorf("requests per hour %v, context per request %v", *s.RequestsPerHour, *s.ContextPerRequest)
	}
	if len(models) != 2 || models[0].Model != "claude-opus-5-5" || !near(models[0].Dollars, (lead+sub)/0.5) || !near(models[1].Dollars, del/0.5) {
		t.Errorf("models %+v", models)
	}
	if s.Step.Requests != 0 || s.Step.Cost != 0 || s.Step.Score != nil {
		t.Errorf("the step ending at %s spent nothing, got %+v", end, s.Step)
	}
	steps, _ := Efficiency(rows, turns, prices, []time.Time{at.Add(time.Hour), end}, time.Hour)
	if own := steps[0].Step; own.Score == nil || own.ActiveHours != 0.5 || !near(*own.Score, cost/0.5) {
		t.Errorf("the first hour's own score: %+v, want %v", own, cost/0.5)
	}
}

func TestTheScoreLooksBackAWeekAndIsEmptyWithoutWork(t *testing.T) {
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	turns := []TurnRow{{Machine: "m", Conversation: "c", Role: Lead, Minute: at, Prompts: 1}}
	rows := []Row{{Machine: "m", Conversation: "c", Role: Lead, Model: "claude-opus-5-5", Minute: at, Tokens: Tokens{Requests: 1, Output: 1000}}}
	points := []time.Time{at.Add(time.Hour), at.Add(Window), at.Add(Window + time.Hour)}
	scores, _ := Efficiency(rows, turns, Prices{"claude-opus-5-5": opus}.Table(), points, time.Hour)
	if scores[0].Score == nil || !near(*scores[0].Score, 0.025/0.25) {
		t.Errorf("an hour later: %+v", scores[0])
	}
	if scores[1].Score == nil {
		t.Errorf("a week later the block is still inside the window")
	}
	if scores[2].Score != nil || scores[2].ActiveHours != 0 {
		t.Errorf("past the week: %+v", scores[2])
	}
}

func TestPointsEndOnLocalMidnightsAndNow(t *testing.T) {
	zone, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 11, 1, 3, 0, 0, 0, zone)
	to := time.Date(2026, 11, 3, 9, 7, 0, 0, zone)
	got := Points(from, to, 24*time.Hour, zone)
	want := []time.Time{time.Date(2026, 11, 2, 0, 0, 0, 0, zone), time.Date(2026, 11, 3, 0, 0, 0, 0, zone), time.Date(2026, 11, 3, 9, 0, 0, 0, zone)}
	if len(got) != len(want) {
		t.Fatalf("points %v", got)
	}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Errorf("point %d = %s, want %s", i, got[i], want[i])
		}
	}
}

func part(kind, name, digest string, tokens int64) SetupPart {
	return SetupPart{Kind: kind, Name: name, Digest: digest, Tokens: tokens}
}

func TestChangesNameWhatEachMachineAddedChangedAndDropped(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	hook := func(tokens int64) SetupPart { return part(PartHook, "SessionStart: bin/today", "h", tokens) }
	editor := []SetupPart{part(PartSkill, "report", "a", 300), part(PartTool, "Bash", "plain", 900), hook(40)}
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	session := func(machine string, h int, parts ...SetupPart) SessionSetup {
		return SessionSetup{Machine: machine, Conversation: fmt.Sprintf("%s-%d", machine, h), Minute: at(h), Parts: parts}
	}
	ss := []SessionSetup{
		// The baseline: nothing changed.
		session("m", 0, editor...),
		// A script's session loads another Bash and no skill: a new version,
		// once.
		session("m", 1, part(PartTool, "Bash", "sandboxed", 950), hook(41)),
		// Back and forth between known versions changes nothing; the hook's
		// words grow a little, inside its band.
		session("m", 2, editor[0], editor[1], hook(42)),
		session("m", 3, part(PartTool, "Bash", "sandboxed", 950), hook(41)),
		// The skill is rewritten, a hook's output doubles, a tool arrives.
		session("m", 4, part(PartSkill, "report", "b", 900), editor[1], hook(80), part(PartTool, "Artifact", "x", 9000)),
		// The skill and Artifact are not loaded for three days of work: gone,
		// from the first session that lacked them.
		session("m", 30, editor[1], hook(80), part(PartSkill, "plan", "p", 100)),
		session("m", 80, editor[1], hook(80), part(PartSkill, "plan", "p", 100)),
		// A session with no request shape loaded no tools: it says nothing
		// of them.
		session("m", 85, hook(80)),
		// The skill comes back, and a new worktree's copy of a known
		// instruction file is no new file.
		session("m", 90, part(PartSkill, "report", "b", 900), editor[1], hook(80), part(PartInstructions, "/a/AGENTS.md", "i", 500)),
		session("m", 91, editor[1], hook(80), part(PartInstructions, "/b/AGENTS.md", "i", 500)),
		// Another machine's first session is its own baseline.
		session("w", 1, editor...),
	}
	got := Changes(ss)
	// Each share is of the larger setup, before or after; a notable one
	// moves at least 1%.
	want := []Change{
		{Time: at(1), Machine: "m", Kind: PartTool, Name: "Bash", Change: Changed, Tokens: 950, Delta: 50, Share: 50.0 / 991, Notable: true},
		{Time: at(4), Machine: "m", Kind: PartHook, Name: "SessionStart: bin/today", Change: Changed, Tokens: 80, Delta: 39, Share: 39.0 / 10880},
		{Time: at(4), Machine: "m", Kind: PartSkill, Name: "report", Change: Changed, Tokens: 900, Delta: 600, Share: 600.0 / 10880, Notable: true},
		{Time: at(4), Machine: "m", Kind: PartTool, Name: "Artifact", Change: Added, Tokens: 9000, Delta: 9000, Share: 9000.0 / 10880, Notable: true},
		{Time: at(30), Machine: "m", Kind: PartSkill, Name: "plan", Change: Added, Tokens: 100, Delta: 100, Share: 100.0 / 1080, Notable: true},
		{Time: at(30), Machine: "m", Kind: PartSkill, Name: "report", Change: Gone, Delta: -900, Share: -900.0 / 1980, Notable: true},
		{Time: at(30), Machine: "m", Kind: PartTool, Name: "Artifact", Change: Gone, Delta: -9000, Share: -9000.0 / 10080, Notable: true},
		{Time: at(90), Machine: "m", Kind: PartInstructions, Name: "/a/AGENTS.md", Change: Added, Tokens: 500, Delta: 500, Share: 500.0 / 2380, Notable: true},
		{Time: at(90), Machine: "m", Kind: PartSkill, Name: "report", Change: Added, Tokens: 900, Delta: 900, Share: 900.0 / 2380, Notable: true},
	}
	if len(got) != len(want) {
		t.Fatalf("changes %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("change %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDrawdownPoolsAccountsAndNamesNone(t *testing.T) {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	got := Drawdown([]Reading{
		{Provider: "claude", Account: "one@example.com", Window: "weekly", Minute: at, Used: 100},
		{Provider: "claude", Account: "two@example.com", Window: "weekly", Minute: at, Used: 50},
		{Provider: "claude", Account: "two@example.com", Scope: "Fable", Window: "weekly", Minute: at, Used: 10},
	})
	byScope := map[string]Drawn{}
	for _, d := range got {
		byScope[d.Scope] = d
	}
	if len(got) != 2 || byScope[""].Accounts != 2 || byScope[""].Used != 75 || byScope["Fable"].Used != 10 {
		t.Errorf("drawdown %+v", got)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "example.com") {
		t.Errorf("drawdown names an account: %s", raw)
	}
}

func TestParseViewTokens(t *testing.T) {
	sum := sha256.Sum256([]byte("view"))
	got, err := ParseViewTokens("work+home=" + hex.EncodeToString(sum[:]))
	if err != nil || len(got[hex.EncodeToString(sum[:])]) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := ParseViewTokens("home=view"); err == nil {
		t.Error("a plain token is refused")
	}
}

func TestAViewSeesOnlyItsTokensMachines(t *testing.T) {
	c := testCollector(t, "secret")
	c.zone = time.UTC
	c.prices = Prices{"claude-opus-5-5": opus}
	sum := sha256.Sum256([]byte("view"))
	c.viewers = map[string][]string{hex.EncodeToString(sum[:]): {"laptop"}}
	ctx := context.Background()
	at := time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC)
	for machine, out := range map[string]int64{"laptop": 1000, "other": 9000} {
		b := Batch{Buckets: []Bucket{{Conversation: "c", Model: "claude-opus-5-5", Minute: at, Tokens: Tokens{Requests: 1, Output: out}}},
			Turns:  []Turn{{Conversation: "c", Minute: at, Prompts: 1}},
			Setups: []Setup{{Conversation: "c", Minute: at, Digest: "d", Parts: []SetupPart{part(PartSkill, "report", "a", 10)}}}}
		if err := c.store.Apply(ctx, machine, b, at); err != nil {
			t.Fatal(err)
		}
	}
	get := func(auth, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetPathValue("view", strings.TrimPrefix(strings.Split(path, "?")[0], "/v1/views/"))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		c.View(rec, req)
		return rec
	}
	if rec := get("Bearer secret", "/v1/views/efficiency"); rec.Code != http.StatusUnauthorized {
		t.Errorf("a ship token reads a view: %d", rec.Code)
	}
	rec := get("Bearer view", "/v1/views/efficiency?from=2026-11-04T00:00:00Z&to=2026-11-05T00:00:00Z&step=day")
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var scores []Score
	if err := json.Unmarshal(rec.Body.Bytes(), &scores); err != nil {
		t.Fatal(err)
	}
	if len(scores) != 1 || scores[0].Score == nil || !near(*scores[0].Score, 1000*2.5e-05/0.25) {
		t.Errorf("scores %s", rec.Body)
	}
	if rec := get("Bearer view", "/v1/views/changes?from=1762000000000&to=1765000000000"); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("a machine's first setup is its baseline: %d %s", rec.Code, rec.Body)
	}
	if rec := get("Bearer view", "/v1/views/efficiency?step=week"); rec.Code != http.StatusBadRequest {
		t.Errorf("step week: %d", rec.Code)
	}
	if rec := get("Bearer view", "/v1/views/nope"); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown view: %d", rec.Code)
	}
}
