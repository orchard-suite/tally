package agents

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

type orchestrationFixture struct {
	Owners map[string]string `json:"owners"`
	Claims []Claim           `json:"claims"`
	Rows   []Row             `json:"rows"`
	Turns  []TurnRow         `json:"turns"`
}

func loadOrchestration(t *testing.T) orchestrationFixture {
	t.Helper()
	b, err := os.ReadFile("testdata/orchestration.json")
	if err != nil {
		t.Fatal(err)
	}
	var f orchestrationFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// One person on two machines: a lead with a long tool call, a child, a
// notice, an answer that never got a reply, a conversation from before
// turns were posted, and one begun the evening before.
func TestOrchestrationCountsWorkWaitingAndPresence(t *testing.T) {
	f := loadOrchestration(t)
	from := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	o := BuildOrchestration(f.Rows, f.Turns, f.Claims, f.Owners, from, from.AddDate(0, 0, 2), time.UTC)
	if len(o.People) != 1 || o.People[0].Person != "Ada" {
		t.Fatalf("people = %+v, want Ada alone: a prompt no reply follows is no one's work", o.People)
	}
	ada := o.People[0]
	if len(ada.Machines) != 2 || ada.Machines[0] != "build-box" || ada.Machines[1] != "studio-mac" {
		t.Errorf("machines = %v", ada.Machines)
	}
	if len(ada.Days) != 2 {
		t.Fatalf("days = %d, want every day of the span", len(ada.Days))
	}
	d := ada.Days[0]
	minutes := func(h float64) float64 { return h * 60 }
	for _, c := range []struct {
		name      string
		got, want float64
	}{
		{"hours", minutes(d.Hours), 1440},
		// s1 11+6+1+2, its child 6, s2 bridged 4, s3 from the evening 6.
		{"agent", minutes(d.AgentHours), 36},
		{"busy", minutes(d.BusyHours), 30},
		{"width", d.Width, 36.0 / 30},
		// From the first prompt, 9:00, to the last that started work, 10:30.
		{"present", minutes(d.PresentHours), 91},
		// s2 4, s3 6, and 10:31, after the last prompt.
		{"away", minutes(d.AwayHours), 11},
		// 9:11 to 9:20 and 10:01 to 10:30; 10:32 to 10:40 is after.
		{"waiting", minutes(d.WaitingHours), 38},
	} {
		if !near(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if d.Peak != 2 {
		t.Errorf("peak = %d, want the lead and its child", d.Peak)
	}
	if d.Prompts != 3 {
		t.Errorf("prompts = %d, want the person's three that started work, not the lead's to its child", d.Prompts)
	}
	if d.Answer == nil || *d.Answer != 10 {
		t.Errorf("answer = %v, want the median of 10, 30, and 9", d.Answer)
	}
	if d.Items != 2 {
		t.Errorf("items = %d, want ATL-1 and ATL-2", d.Items)
	}
	e := ada.Days[1]
	if e.AgentHours != 0 || e.Peak != 0 || e.Answer != nil || !near(minutes(e.Hours), 1440) {
		t.Errorf("an empty day is empty: %+v", e)
	}
	tot := ada.Total
	if !near(minutes(tot.AgentHours), 36) || !near(minutes(tot.Hours), 2880) || tot.Peak != 2 || !near(tot.Width, 36.0/30) || tot.Items != 2 || tot.Answer == nil || *tot.Answer != 10 {
		t.Errorf("total = %+v", tot)
	}
}

// A day the clocks move is as long as it is.
func TestOrchestrationDaysFollowTheZone(t *testing.T) {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no zone data:", err)
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, loc)
	rows := []Row{{Machine: "node-1", Conversation: "claude:s", Role: Lead, Minute: from.Add(3 * time.Hour).UTC()}}
	o := BuildOrchestration(rows, nil, nil, nil, from, from.AddDate(0, 0, 1), loc)
	if len(o.People) != 1 || o.People[0].Days[0].Hours != 25 {
		t.Fatalf("the day the clocks fall back is 25 hours: %+v", o.People)
	}
}
