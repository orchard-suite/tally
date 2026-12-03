package agents

import "strings"

// SkillCost is what one skill, or one plugin's skills together, cost over a
// span, in two parts. Driven is the replies the agent made while the skill
// was loaded. Listing is its name and description, which ride in every
// request of a session that has its plugin, used or not.
type SkillCost struct {
	DrivenTokens  int64   `json:"driven_tokens"`
	DrivenCost    float64 `json:"driven_cost"`
	ListingTokens int64   `json:"listing_tokens"`
	ListingCost   float64 `json:"listing_cost"`
}

// Cost is both parts together.
func (c SkillCost) Cost() float64 { return c.DrivenCost + c.ListingCost }

func (c *SkillCost) add(o SkillCost) {
	c.DrivenTokens += o.DrivenTokens
	c.DrivenCost += o.DrivenCost
	c.ListingTokens += o.ListingTokens
	c.ListingCost += o.ListingCost
}

// SkillCosts prices each skill, by its name as the agent calls it
// (<plugin>:<skill> for a plugin's), and sums each plugin's skills under
// the plugin's name. Every day is priced at its own rate. A listing rides
// in each request as a cache read, which nearly every request of a session
// is. A model the table cannot price adds tokens and no cost.
func SkillCosts(days []SkillDay, listings map[string]int64, requests []PluginRequests, t Table) (skills, plugins map[string]SkillCost) {
	skills = map[string]SkillCost{}
	for _, d := range days {
		c := skills[d.Skill]
		c.DrivenTokens += d.Total()
		if r, ok := t.Rate(d.Model, d.Day); ok {
			c.DrivenCost += r.Cost(d.Tokens)
		}
		skills[d.Skill] = c
	}
	byPlugin := map[string][]string{}
	for name, n := range listings {
		plugin, _, _ := strings.Cut(name, ":")
		byPlugin[plugin] = append(byPlugin[plugin], name)
		c := skills[name]
		c.ListingTokens = n
		skills[name] = c
	}
	for _, q := range requests {
		r, ok := t.Rate(q.Model, q.Day)
		if !ok {
			continue
		}
		for _, name := range byPlugin[q.Plugin] {
			c := skills[name]
			c.ListingCost += r.Cost(Tokens{CacheRead: listings[name] * q.Requests})
			skills[name] = c
		}
	}
	plugins = map[string]SkillCost{}
	for name, c := range skills {
		plugin, _, ok := strings.Cut(name, ":")
		if !ok {
			continue
		}
		p := plugins[plugin]
		p.add(c)
		plugins[plugin] = p
	}
	return skills, plugins
}
