package ship

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
)

const sessionStart = `{"type":"attachment","timestamp":"2026-11-04T09:00:10Z","attachment":{"type":"hook_success","hookEvent":"SessionStart","command":"bin/today","content":"Today is a day."}}
{"type":"attachment","timestamp":"2026-11-04T09:00:10Z","attachment":{"type":"hook_success","hookEvent":"SessionStart","command":"bin/today","content":"And again."}}
{"type":"user","uuid":"u1","timestamp":"2026-11-04T09:00:11Z","message":{"role":"user","content":"Build the thing"}}
{"type":"attachment","timestamp":"2026-11-04T09:00:11Z","attachment":{"type":"mcp_instructions_delta","addedNames":["house"],"addedBlocks":["## house\nThe house's records."]}}
{"type":"attachment","timestamp":"2026-11-04T09:00:11Z","attachment":{"type":"skill_listing","content":"- report: Write the report.\n  More words.\n- journal:settle: Close out a conversation."}}
{"type":"attachment","timestamp":"2026-11-04T09:00:11Z","attachment":{"type":"instructions","files":[{"path":"/home/user/AGENTS.md","type":"User","content":"Be brief."}]}}
{"type":"attachment","timestamp":"2026-11-04T09:00:11Z","attachment":{"type":"date","date":"2026-11-04"}}
{"type":"api-request-shape","timestamp":"2026-11-04T09:01:02Z","version":"2.1.330","shape":{"system":[{"type":"text","text":"You are an agent in /home/user/src/demo."}],"tools":[{"name":"Read","description":"Read a file."},{"name":"mcp__house__due","description":"What is due."},{"name":"mcp__house__add","description":"Add a record."}]}}
{"type":"attachment","timestamp":"2026-11-04T09:05:00Z","attachment":{"type":"skill_listing","content":"- later: A skill added mid-session."}}
{"type":"api-request-shape","timestamp":"2026-11-04T09:05:01Z","version":"2.1.330","shape":{"system":[],"tools":[]}}
`

func TestASessionsSetupIsWhatItLoadedBeforeItsFirstRequest(t *testing.T) {
	c := NewConv()
	var info Info
	if _, err := Read(strings.NewReader(sessionStart), c, &info, func(uint64) bool { return true }); err != nil {
		t.Fatal(err)
	}
	x := c.Setup
	if x == nil || !x.Done || x.Minute != minute("2026-11-04T09:01:00Z").Unix() {
		t.Fatalf("setup %+v", x)
	}
	got := map[string]agents.SetupPart{}
	for _, p := range x.Parts {
		got[p.Kind+" "+p.Name] = p
	}
	for _, want := range []string{"hook SessionStart: bin/today", "server house", "skill report", "skill journal:settle",
		"instructions /home/user/AGENTS.md", "harness claude-code", "system system", "tool Read", "tool mcp__house"} {
		if _, ok := got[want]; !ok {
			t.Errorf("no part %q in %v", want, got)
		}
	}
	if len(got) != 9 {
		t.Errorf("%d parts, want 9: what came after the first request is the session's work", len(got))
	}
	if h := got["hook SessionStart: bin/today"]; h.Tokens != tokens("Today is a day.")+tokens("And again.") {
		t.Errorf("a hook that ran twice wrote twice: %+v", h)
	}
	if got["tool mcp__house"].Tokens <= tokens(`{"name":"mcp__house__due","description":"What is due."}`) {
		t.Errorf("a tool server's tools are one part: %+v", got["tool mcp__house"])
	}
	if got["system system"].Digest != "" || got["harness claude-code"].Digest != sum("2.1.330") {
		t.Errorf("the system text is known by its size, the harness by its version: %+v %+v", got["system system"], got["harness claude-code"])
	}
	if !strings.Contains(got["skill report"].Name, "report") || got["skill report"].Tokens != tokens("- report: Write the report.\n  More words.") {
		t.Errorf("a listing entry runs to the next: %+v", got["skill report"])
	}
	if c.Turns[minute("2026-11-04T09:00:00Z").Unix()].Prompts != 1 {
		t.Errorf("a prompt among the setup is still a turn: %v", c.Turns)
	}
	again := &Setup{Parts: append([]agents.SetupPart(nil), x.Parts...)}
	again.Parts[0], again.Parts[1] = again.Parts[1], again.Parts[0]
	if again.Digest() != x.Digest() {
		t.Error("the setup's digest does not hang on the parts' order")
	}
}

func TestASessionsSetupEndsAtItsFirstAnswerWithoutAShape(t *testing.T) {
	// Claude Code does not always write a request's shape: the first
	// answer ends the setup, and the instructions reloaded after a
	// compaction are the session's work.
	lines := `{"type":"attachment","timestamp":"2026-11-04T09:00:10Z","attachment":{"type":"instructions","files":[{"path":"/home/user/AGENTS.md","content":"Be brief."}]}}
{"type":"user","uuid":"u1","timestamp":"2026-11-04T09:00:11Z","message":{"role":"user","content":"Build the thing"}}
{"type":"assistant","uuid":"a1","timestamp":"2026-11-04T09:00:40Z","version":"2.1.330","message":{"id":"m1","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":3,"output_tokens":5}}}
{"type":"attachment","timestamp":"2026-11-04T10:00:10Z","attachment":{"type":"instructions","files":[{"path":"/home/user/AGENTS.md","content":"Be brief."}]}}
{"type":"api-request-shape","timestamp":"2026-11-04T10:00:11Z","version":"2.1.330","shape":{"system":[{"type":"text","text":"A long system."}],"tools":[{"name":"Read"}]}}
`
	c := NewConv()
	var info Info
	if _, err := Read(strings.NewReader(lines), c, &info, func(uint64) bool { return true }); err != nil {
		t.Fatal(err)
	}
	x := c.Setup
	if x == nil || !x.Done || x.Minute != minute("2026-11-04T09:00:00Z").Unix() || len(x.Parts) != 2 {
		t.Fatalf("setup %+v", x)
	}
	if p := x.Parts[0]; p.Kind != agents.PartInstructions || p.Tokens != tokens("Be brief.") {
		t.Errorf("instructions %+v, loaded once", p)
	}
	if p := x.Parts[1]; p.Kind != agents.PartHarness || p.Digest != sum("2.1.330") {
		t.Errorf("harness %+v, from the answer's version", p)
	}
	if c.Buckets == nil || len(c.Buckets) != 1 {
		t.Errorf("the answer is still counted: %v", c.Buckets)
	}
}

func TestRoundPostsAMainSessionsSetupOnce(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	const lead = "22222222-2222-4222-8222-222222222222"
	if err := os.MkdirAll(filepath.Join(projects, "-home-user-src-demo", lead, "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{lead + ".jsonl", filepath.Join(lead, "subagents", "agent-a1.jsonl")} {
		if err := os.WriteFile(filepath.Join(projects, "-home-user-src-demo", p), []byte(sessionStart), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tally := &fakeTally{works: map[string]agents.Work{}, convs: map[string]agents.Conversation{}, buckets: map[string]agents.Bucket{}}
	srv := httptest.NewServer(tally)
	defer srv.Close()
	cfg := Config{URL: srv.URL, Token: "secret", Claude: projects, T3: filepath.Join(dir, "none.sqlite"), State: filepath.Join(dir, "ship.json"), Every: time.Minute}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(tally.setups) != 1 || tally.setups[0].Conversation != "claude:"+lead || len(tally.setups[0].Parts) != 9 {
		t.Fatalf("setups %+v: the session's, not its subagent's", tally.setups)
	}
	// A restart, and a line more: the setup is not sent again.
	fh, err := os.OpenFile(filepath.Join(projects, "-home-user-src-demo", lead+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString(`{"type":"user","uuid":"u2","timestamp":"2026-11-04T09:20:00Z","message":{"role":"user","content":"More"}}` + "\n")
	fh.Close()
	if s, err = New(cfg, log); err != nil {
		t.Fatal(err)
	}
	if err := s.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(tally.setups) != 1 {
		t.Fatalf("%d setups: one per session", len(tally.setups))
	}
}
