package agents

import (
	"context"
	"fmt"
	"sort"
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
}

// Changes.
const (
	Added   = "added"
	Changed = "changed"
	Gone    = "gone"
)

// GoneAfter is how many later sessions on a machine must lack a part before
// it has gone: one session in a repository with its own tools is not enough.
const GoneAfter = 5

// Changes are the changes in sessions, machine by machine and in time
// order. A machine's first session is its baseline and changes nothing. A
// part changed when its digest did, or its size moved by at least 50 tokens
// and 5%.
func Changes(sessions []SessionSetup) []Change {
	byMachine := map[string][]SessionSetup{}
	for _, s := range sessions {
		byMachine[s.Machine] = append(byMachine[s.Machine], s)
	}
	type key struct{ kind, name string }
	type held struct {
		part    SetupPart
		missing int
		since   time.Time
	}
	var out []Change
	for machine, ss := range byMachine {
		sort.SliceStable(ss, func(a, b int) bool { return ss[a].Minute.Before(ss[b].Minute) })
		state := map[key]*held{}
		for i, s := range ss {
			here := map[key]bool{}
			for _, p := range s.Parts {
				k := key{p.Kind, p.Name}
				here[k] = true
				h := state[k]
				switch {
				case h == nil:
					state[k] = &held{part: p}
					if i > 0 {
						out = append(out, Change{Time: s.Minute, Machine: machine, Kind: p.Kind, Name: p.Name, Change: Added, Tokens: p.Tokens, Delta: p.Tokens})
					}
				case h.part.Digest != p.Digest || moved(h.part.Tokens, p.Tokens):
					out = append(out, Change{Time: s.Minute, Machine: machine, Kind: p.Kind, Name: p.Name, Change: Changed, Tokens: p.Tokens, Delta: p.Tokens - h.part.Tokens})
					h.part, h.missing = p, 0
				default:
					h.missing = 0
				}
			}
			for k, h := range state {
				if here[k] || !gone[k.kind] {
					continue
				}
				if h.missing == 0 {
					h.since = s.Minute
				}
				if h.missing++; h.missing == GoneAfter {
					out = append(out, Change{Time: h.since, Machine: machine, Kind: k.kind, Name: k.name, Change: Gone, Delta: -h.part.Tokens})
					delete(state, k)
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

func moved(was, now int64) bool {
	d := now - was
	if d < 0 {
		d = -d
	}
	return d >= 50 && d*20 >= was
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
