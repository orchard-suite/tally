package ship

import (
	"os"
	"testing"
	"time"
)

func claimOnce() Claim {
	seen := map[uint64]bool{}
	return func(k uint64) bool {
		if seen[k] {
			return false
		}
		seen[k] = true
		return true
	}
}

// A person's line, a block of text, and a typed command are prompts; a
// background task's notice and a script's line are notices; a tool's result, a meta line, and a
// compaction's summary are no turn.
func TestReadCountsTurnsByWhoStartedTheWork(t *testing.T) {
	fh, err := os.Open("testdata/turns.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	c := NewConv()
	claim := claimOnce()
	if _, err := Read(fh, c, &Info{}, claim); err != nil {
		t.Fatal(err)
	}
	want := map[int64]Turns{
		minute("2026-11-15T10:00:00Z").Unix(): {Prompts: 1},
		minute("2026-11-15T10:05:00Z").Unix(): {Notices: 1},
		minute("2026-11-15T10:07:00Z").Unix(): {Prompts: 2},
		minute("2026-11-15T10:09:00Z").Unix(): {Notices: 1},
	}
	if len(c.Turns) != len(want) {
		t.Fatalf("turns = %v, want %v", c.Turns, want)
	}
	for m, w := range want {
		if c.Turns[m] != w {
			t.Errorf("%s = %+v, want %+v", time.Unix(m, 0).UTC(), c.Turns[m], w)
		}
		if _, ok := c.DirtyTurns[m]; !ok {
			t.Errorf("%s is not marked to post", time.Unix(m, 0).UTC())
		}
	}
	// The same lines read again count nothing more.
	fh.Seek(0, 0)
	if _, err := Read(fh, c, &Info{}, claim); err != nil {
		t.Fatal(err)
	}
	if c.Turns[minute("2026-11-15T10:07:00Z").Unix()].Prompts != 2 {
		t.Error("a line read twice is counted once")
	}
}

func TestReadIonCountsTurns(t *testing.T) {
	fh, err := os.Open("testdata/ion-turns.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	c := NewConv()
	if _, _, err := ReadIon(fh, c, IonHeader{}, claimOnce()); err != nil {
		t.Fatal(err)
	}
	m0, m1 := minute("2026-11-15T10:20:00Z").Unix(), minute("2026-11-15T10:21:00Z").Unix()
	if c.Turns[m0] != (Turns{Prompts: 1}) || c.Turns[m1] != (Turns{Prompts: 1, Notices: 1}) || len(c.Turns) != 2 {
		t.Fatalf("turns = %v", c.Turns)
	}
}

// A turn goes where its conversation's replies go: off the route, it waits
// for the conversation's first reply on it.
func TestChangesSendTurnsWithTheirConversation(t *testing.T) {
	s := &Shipper{convs: map[string]*Conv{}, known: map[string]Known{}, sent: map[string]string{}}
	c := NewConv()
	turn(c, false, time.Date(2026, 11, 15, 10, 0, 5, 0, time.UTC))
	s.convs["claude:s"] = c
	s.known["claude:s"] = Known{}
	if b, _, _ := s.changes(nil, nil, Route{Host: "gateway.example.com"}); len(b.Turns) != 0 {
		t.Fatalf("a turn of a conversation off the route left: %+v", b.Turns)
	}
	b, _, _ := s.changes(nil, nil, Route{})
	if len(b.Turns) != 1 || b.Turns[0].Conversation != "claude:s" || b.Turns[0].Prompts != 1 || !b.Turns[0].Minute.Equal(time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("turns = %+v", b.Turns)
	}
	if err := b.Validate(); err != nil {
		t.Fatalf("the batch is one tally takes: %v", err)
	}
}
