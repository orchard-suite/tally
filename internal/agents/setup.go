package agents

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"
)

// Setup is what one session loaded when it began: the harness, its system
// text, its tools, the skills it listed, the instruction files it read, the
// hooks that ran, and the tool servers' instructions. It is an upsert by
// conversation. It carries digests and sizes, never the text.
type Setup struct {
	Conversation string      `json:"conversation"`
	Minute       time.Time   `json:"minute"`
	Digest       string      `json:"digest"`
	Parts        []SetupPart `json:"parts"`
}

// SetupPart is one thing a session loaded, with a digest of what it was and
// the tokens it takes in every request.
type SetupPart struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Tokens int64  `json:"tokens"`
}

// Kinds of setup part.
const (
	// PartHarness is the agent's own program; its digest is its version.
	PartHarness = "harness"
	// PartSystem is the system text the harness sends.
	PartSystem = "system"
	// PartTool is one tool the session was given in full.
	PartTool = "tool"
	// PartSkill is one skill or command the session listed.
	PartSkill = "skill"
	// PartInstructions is one instruction file, named by its path.
	PartInstructions = "instructions"
	// PartHook is one hook that ran as the session began, named by its event
	// and command; its tokens are what it wrote into the session.
	PartHook = "hook"
	// PartServer is one tool server's instructions.
	PartServer = "server"
)

var partKinds = map[string]bool{PartHarness: true, PartSystem: true, PartTool: true, PartSkill: true, PartInstructions: true, PartHook: true, PartServer: true}

// gone are the kinds a machine loads in every session, so one no session
// loads any more has gone. An instruction file loads only in its own
// repository, and the harness and its system text are always there.
var gone = map[string]bool{PartTool: true, PartSkill: true, PartHook: true, PartServer: true}

// MaxParts is the most parts one setup may hold.
const MaxParts = 1000

func (s Setup) validate() error {
	if err := id("setup conversation", s.Conversation); err != nil {
		return err
	}
	if s.Minute.IsZero() || !s.Minute.Equal(s.Minute.Truncate(time.Minute)) {
		return fmt.Errorf("setup %s: minute %s is not a whole minute", s.Conversation, s.Minute)
	}
	if s.Digest == "" || len(s.Digest) > 64 {
		return fmt.Errorf("setup %s: digest out of bounds", s.Conversation)
	}
	if len(s.Parts) > MaxParts {
		return fmt.Errorf("setup %s: %d parts, more than %d", s.Conversation, len(s.Parts), MaxParts)
	}
	for _, p := range s.Parts {
		if !partKinds[p.Kind] {
			return fmt.Errorf("setup %s: part kind %q is not known", s.Conversation, p.Kind)
		}
		if p.Name == "" || len(p.Name) > maxName || len(p.Digest) > 64 || p.Tokens < 0 {
			return fmt.Errorf("setup %s: part %q out of bounds", s.Conversation, p.Name)
		}
	}
	return nil
}

// SessionSetup is one session's setup as the store keeps it.
type SessionSetup struct {
	Machine      string
	Conversation string
	Minute       time.Time
	Parts        []SetupPart
}

// Change is one thing a machine's sessions began loading, loaded
// differently, or stopped loading.
type Change struct {
	Time    time.Time `json:"time"`
	Machine string    `json:"machine"`
	Kind    string    `json:"kind"`
	Name    string    `json:"name"`
	// Change is added, changed, or gone.
	Change string `json:"change"`
	// Tokens is what the part takes now; Delta how much that moved.
	Tokens int64 `json:"tokens"`
	Delta  int64 `json:"delta"`
	// Share is Delta as a share of everything a session loaded, the
	// larger of before and after the change.
	Share float64 `json:"share"`
	// Notable is a change of at least NotableShare: one that can move what
	// every request carries enough to show in the score.
	Notable bool `json:"notable"`
}

// Changes.
const (
	Added   = "added"
	Changed = "changed"
	Gone    = "gone"
)

// GoneFor is how long a machine must work without a part before it has
// gone: sessions of several kinds (an editor's, a script's, another
// repository's) interleave, and each loads its own.
const GoneFor = 72 * time.Hour

// NotableShare is the smallest share of a session's setup a notable
// change moves.
const NotableShare = 0.01

// sized are the kinds known by size as well as by digest: the system text
// names the day and the folder, and a hook's words change each run, so
// their size is what a change of theirs can be told by.
var sized = map[string]bool{PartSystem: true, PartHook: true}

// version is what a part is, for telling a change: its digest, and for a
// sized kind the band its size falls in, each band a tenth wider than the
// one below.
func version(p SetupPart) string {
	if !sized[p.Kind] {
		return p.Digest
	}
	band := 0
	if p.Tokens > 0 {
		band = int(math.Round(math.Log(float64(p.Tokens)) / math.Log(1.1)))
	}
	return p.Digest + "~" + strconv.Itoa(band)
}

// Changes are the changes in sessions, machine by machine and in time
// order. A machine's first session is its baseline. A part is added when a
// session loads it for the first time, or again after it had gone; changed
// when a session loads a version of it the machine never loaded before, so
// sessions that switch between known versions change nothing; and gone
// (a tool, skill, hook, or tool server) once the machine worked GoneFor
// without it, at the first session that lacked it. A part whose version
// the machine already loaded under another name is not added.
func Changes(sessions []SessionSetup) []Change {
	byMachine := map[string][]SessionSetup{}
	for _, s := range sessions {
		byMachine[s.Machine] = append(byMachine[s.Machine], s)
	}
	type key struct{ kind, name string }
	type held struct {
		part     SetupPart
		versions map[string]bool
		last     time.Time
		// lacked is the first session after last that did not load it, and
		// lackedTotal what that session loaded.
		lacked      time.Time
		lackedTotal int64
		gone        bool
	}
	var out []Change
	for machine, ss := range byMachine {
		sort.SliceStable(ss, func(a, b int) bool { return ss[a].Minute.Before(ss[b].Minute) })
		state := map[key]*held{}
		// seen is every kind and version the machine loaded, under any
		// name: a new worktree's copy of a known file is not new.
		seen := map[string]bool{}
		for i, s := range ss {
			var total int64
			for _, p := range s.Parts {
				total += p.Tokens
			}
			note := func(c Change, of int64) {
				// The share is of the larger setup, before or after.
				of = max(of, of-c.Delta)
				if of > 0 {
					c.Share = float64(c.Delta) / float64(of)
				}
				c.Notable = math.Abs(c.Share) >= NotableShare
				out = append(out, c)
			}
			here := map[key]bool{}
			kinds := map[string]bool{}
			for _, p := range s.Parts {
				k := key{p.Kind, p.Name}
				here[k] = true
				kinds[p.Kind] = true
				v := version(p)
				known := seen[p.Kind+"\x00"+v]
				seen[p.Kind+"\x00"+v] = true
				h := state[k]
				switch {
				case h == nil:
					state[k] = &held{part: p, versions: map[string]bool{v: true}, last: s.Minute}
					if i > 0 && !known {
						note(Change{Time: s.Minute, Machine: machine, Kind: p.Kind, Name: p.Name, Change: Added, Tokens: p.Tokens, Delta: p.Tokens}, total)
					}
					continue
				case h.gone:
					note(Change{Time: s.Minute, Machine: machine, Kind: p.Kind, Name: p.Name, Change: Added, Tokens: p.Tokens, Delta: p.Tokens}, total)
					h.gone = false
				case !h.versions[v]:
					note(Change{Time: s.Minute, Machine: machine, Kind: p.Kind, Name: p.Name, Change: Changed, Tokens: p.Tokens, Delta: p.Tokens - h.part.Tokens}, total)
				}
				h.versions[v] = true
				h.part, h.last, h.lacked = p, s.Minute, time.Time{}
			}
			for k, h := range state {
				// A session that loaded nothing of a kind says nothing about
				// it: one with no request shape has no tools to lack.
				if here[k] || h.gone || !gone[k.kind] || !kinds[k.kind] {
					continue
				}
				if h.lacked.IsZero() {
					h.lacked, h.lackedTotal = s.Minute, total
				}
				if s.Minute.Sub(h.last) >= GoneFor {
					note(Change{Time: h.lacked, Machine: machine, Kind: k.kind, Name: k.name, Change: Gone, Delta: -h.part.Tokens}, h.lackedTotal)
					h.gone = true
				}
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if !out[a].Time.Equal(out[b].Time) {
			return out[a].Time.Before(out[b].Time)
		}
		if out[a].Machine != out[b].Machine {
			return out[a].Machine < out[b].Machine
		}
		return out[a].Kind+out[a].Name < out[b].Kind+out[b].Name
	})
	return out
}

// Setups are every session setup the machines posted, oldest first, each
// with its parts.
func (s *Store) Setups(ctx context.Context, machines []string) ([]SessionSetup, error) {
	if len(machines) == 0 {
		return nil, nil
	}
	args := make([]any, len(machines))
	marks := ""
	for i, m := range machines {
		args[i] = m
		if i > 0 {
			marks += ", "
		}
		marks += "?"
	}
	r, err := s.db.QueryContext(ctx, `
SELECT x.machine, x.conversation, x.minute, p.kind, p.name, p.digest, p.tokens
FROM setups x JOIN setup_parts p ON p.setup = x.digest
WHERE x.machine IN (`+marks+`)
ORDER BY x.minute, x.machine, x.conversation`, args...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []SessionSetup
	for r.Next() {
		var machine, conv string
		var minute int64
		var p SetupPart
		if err := r.Scan(&machine, &conv, &minute, &p.Kind, &p.Name, &p.Digest, &p.Tokens); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Machine != machine || out[n-1].Conversation != conv {
			out = append(out, SessionSetup{Machine: machine, Conversation: conv, Minute: time.Unix(minute, 0).UTC()})
		}
		last := &out[len(out)-1]
		last.Parts = append(last.Parts, p)
	}
	return out, r.Err()
}
