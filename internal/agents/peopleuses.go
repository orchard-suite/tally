package agents

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/orchard-suite/tally/usage"
)

// PersonUses is what one person's agents used on their machines over a
// span. A person is listed only when a machine of theirs shipped any use
// in it, so a tool missing here was not used, and a person missing here is
// one tally knows nothing of.
type PersonUses struct {
	// Person is named as PersonMonth names one.
	Person string    `json:"person"`
	Uses   []ToolUse `json:"uses"`
}

// ToolUse is one plugin, skill, or MCP server, with every use of its
// parts, and the last day it was used.
type ToolUse struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Count int64  `json:"count"`
	Last  string `json:"last"`
}

// Kinds of tool a use counts toward, as an estate's shed names them.
const (
	toolPlugin = "plugin"
	toolSkill  = "skill"
	toolServer = "mcp_server"
)

// toolOf is the tool a use counts toward: its plugin, else the skill of no
// plugin it names, else the MCP server it called. A harness's own tool, such as
// a shell, is none.
func toolOf(u Use) (kind, name string) {
	if p := u.Plugin(); p != "" {
		return toolPlugin, p
	}
	if u.Kind != usage.UseTool {
		return toolSkill, u.Name
	}
	if rest, ok := strings.CutPrefix(u.Name, "mcp__"); ok {
		if server, _, ok := strings.Cut(rest, "__"); ok {
			return toolServer, server
		}
	}
	return "", ""
}

// PeopleUses is what each person's agents used from from up to to, days
// in loc.
func (c *Collector) PeopleUses(ctx context.Context, from, to time.Time, loc *time.Location) ([]PersonUses, error) {
	rows, err := c.store.LastUses(ctx, from, to)
	if err != nil {
		return nil, err
	}
	devices, err := c.store.People(ctx)
	if err != nil {
		return nil, err
	}
	return BuildPeopleUses(rows, devices, c.owners, loc), nil
}

// BuildPeopleUses adds rows up by person and tool. A machine no one is
// named for is left out: its uses are nobody's to show.
func BuildPeopleUses(rows []LastUse, devices, owners map[string]string, loc *time.Location) []PersonUses {
	type tool struct{ kind, name string }
	type sum struct {
		count int64
		last  time.Time
	}
	by := map[string]map[tool]sum{}
	for _, r := range rows {
		person := devices[r.Machine]
		if person == "" {
			person = owners[r.Machine]
		}
		if person == "" {
			continue
		}
		if by[person] == nil {
			by[person] = map[tool]sum{}
		}
		kind, name := toolOf(r.Use)
		if kind == "" {
			continue
		}
		s := by[person][tool{kind, name}]
		s.count += r.Count
		if r.Last.After(s.last) {
			s.last = r.Last
		}
		by[person][tool{kind, name}] = s
	}
	out := make([]PersonUses, 0, len(by))
	for person, tools := range by {
		p := PersonUses{Person: person, Uses: []ToolUse{}}
		for t, s := range tools {
			p.Uses = append(p.Uses, ToolUse{Kind: t.kind, Name: t.name, Count: s.count, Last: s.last.In(loc).Format(time.DateOnly)})
		}
		sort.Slice(p.Uses, func(i, j int) bool {
			a, b := p.Uses[i], p.Uses[j]
			return a.Count > b.Count || a.Count == b.Count && a.Kind+a.Name < b.Kind+b.Name
		})
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Person < out[j].Person })
	return out
}
