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

const mixed = "22222222-2222-4222-8222-222222222222"

// One minute of a session that changed sign-in: a reply on a subscription,
// then one through the gateway.
const mixedTranscript = `{"type":"api-request","id":"r1","timestamp":"2026-11-04T10:00:00Z","params":{"model":"claude-opus-5-5","betas":["claude-code-20250219","oauth-2025-04-20"]}}
{"type":"assistant","timestamp":"2026-11-04T10:00:10Z","requestId":"q1","requestRef":"r1","message":{"id":"m1","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"t1","name":"Skill","input":{"skill":"orrery:orrery-model"}}],"usage":{"input_tokens":1,"output_tokens":10}}}
{"type":"api-request","id":"r2","timestamp":"2026-11-04T10:00:20Z","params":{"model":"claude-opus-5-5","betas":["claude-code-20250219"]}}
{"type":"assistant","timestamp":"2026-11-04T10:00:30Z","requestId":"q2","requestRef":"r2","message":{"id":"m2","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"t2","name":"Skill","input":{"skill":"orrery:orrery-model"}}],"usage":{"input_tokens":2,"output_tokens":20}}}
`

func TestReadPlacesEachReplyBySignIn(t *testing.T) {
	c := NewConv()
	claimed := map[uint64]bool{}
	claim := func(k uint64) bool {
		if claimed[k] {
			return false
		}
		claimed[k] = true
		return true
	}
	if _, err := Read(strings.NewReader(mixedTranscript), c, &Info{}, claim); err != nil {
		t.Fatal(err)
	}
	m := minute("2026-11-04T10:00:00Z").Unix()
	if c.Buckets[BucketKey{Model: "claude-opus-5-5", Sub: true, Minute: m}].Output != 10 || c.Buckets[BucketKey{Model: "claude-opus-5-5", Minute: m}].Output != 20 {
		t.Fatalf("a reply takes its request's sign-in: %v", c.Buckets)
	}
	if c.Sub {
		t.Fatal("the conversation keeps its newest request's sign-in")
	}
}

// Two shippers on one machine, one on the gateway's route and one around
// it, post exactly what one open shipper posts: every reply in one of them,
// none in both.
func TestRouteAndExceptSplitAMachineWithNoGapOrOverlap(t *testing.T) {
	dir := t.TempDir()
	ion := filepath.Join(dir, "ion")
	copyTree(t, filepath.Join("testdata", "ion"), ion)
	projects := filepath.Join(dir, "projects")
	copyTree(t, filepath.Join("testdata", "projects"), projects)
	if err := os.MkdirAll(filepath.Join(projects, "-home-user-mix"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, "-home-user-mix", mixed+".jsonl"), []byte(mixedTranscript), 0o600); err != nil {
		t.Fatal(err)
	}
	plugins := filepath.Join(dir, "installed_plugins.json")
	if err := os.WriteFile(plugins, []byte(installedFile), 0o600); err != nil {
		t.Fatal(err)
	}
	gateway := map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1", "ANTHROPIC_FOUNDRY_BASE_URL": "https://gateway.example.com/"}
	run := func(name, route string, except bool) *fakeTally {
		t.Helper()
		f := &fakeTally{works: map[string]agents.Work{}, convs: map[string]agents.Conversation{}, buckets: map[string]agents.Bucket{}}
		srv := httptest.NewServer(f)
		defer srv.Close()
		cfg := Config{URL: srv.URL, Token: "secret", Claude: projects, Plugins: plugins, T3: filepath.Join(dir, "none.sqlite"), Ion: ion,
			State: filepath.Join(dir, name+".json"), Every: time.Minute, Route: route, Except: except, ClaudeEnv: gateway}
		s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
		return f
	}
	open := run("open", "", false)
	work := run("work", "gateway.example.com", false)
	own := run("own", "gateway.example.com", true)

	for k, b := range open.buckets {
		w, o := work.buckets[k].Tokens, own.buckets[k].Tokens
		if w.Output+o.Output != b.Output || w.Requests+o.Requests != b.Requests {
			t.Errorf("%s: open %d, gateway %d + own %d", k, b.Output, w.Output, o.Output)
		}
	}
	for k := range work.buckets {
		if _, ok := open.buckets[k]; !ok {
			t.Errorf("%s posted by the gateway's shipper alone", k)
		}
	}
	for k := range own.buckets {
		if _, ok := open.buckets[k]; !ok {
			t.Errorf("%s posted by the own shipper alone", k)
		}
	}
	key := "claude:" + mixed + " claude-opus-5-5 2026-11-04T10:00:00Z"
	if work.buckets[key].Output != 20 || own.buckets[key].Output != 10 || open.buckets[key].Output != 30 {
		t.Fatalf("the mixed minute splits by sign-in: gateway %d, own %d, open %d", work.buckets[key].Output, own.buckets[key].Output, open.buckets[key].Output)
	}

	bare := 0
	ownSkill := int64(0)
	for _, u := range own.uses {
		if strings.HasPrefix(u.Conversation, "x-") {
			t.Errorf("the own shipper posts no bare use of the gateway's work: %+v", u)
		}
		if u.Conversation == "claude:"+mixed && u.Kind == agents.UseSkill {
			ownSkill += u.Count
		}
	}
	if ownSkill != 1 {
		t.Errorf("the own shipper posts its half's skill use: %d", ownSkill)
	}
	for _, u := range work.uses {
		if u.Conversation == agents.Bare("claude:"+mixed) {
			bare++
		}
	}
	if bare == 0 {
		t.Error("the gateway's shipper still counts a plugin's use off its route, bare")
	}
	if work.installed == nil || own.installed != nil {
		t.Error("only the gateway's shipper says what the machine has installed")
	}
}
