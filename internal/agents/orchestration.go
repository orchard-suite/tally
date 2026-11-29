package agents

import (
	"context"
	"sort"
	"time"
)

// Orchestration is how each person kept agents working over a span of
// days: how much of each day agents ran, how many at once, how long they
// sat waiting on the person, and what work they were for. A person is a
// machine's owner, or the machine when it has none, so it is the detail
// tier's, as spend by user is.
//
// An agent works from the turn that starts it, a prompt or a notice, to
// its last reply before the next turn, so a long tool call counts. A turn
// no reply follows is no work. A conversation that posted no turns works
// the minutes it replied, bridged as the timeline bridges them. A lead
// waits on its person from its last reply to the person's next prompt. The
// person was there from their first prompt of a day that started work to
// their last.
type Orchestration struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Zone   string    `json:"zone"`
	People []Pace    `json:"people"`
}

// Pace is one person's span: the whole of it, and each day.
type Pace struct {
	Person   string    `json:"person"`
	Machines []string  `json:"machines"`
	Total    PaceDay   `json:"total"`
	Days     []PaceDay `json:"days"`
}

// PaceDay is one day of a person's agents, or the whole span when Day is
// empty.
type PaceDay struct {
	Day string `json:"day,omitempty"`
	// Hours is how long the day is: 24, or 23 or 25 when the clocks move.
	Hours float64 `json:"hours"`
	// BusyHours is the time at least one agent worked.
	BusyHours float64 `json:"busy_hours"`
	// AgentHours is every agent's working time added up, so agents
	// working at once each count.
	AgentHours float64 `json:"agent_hours"`
	// Width is how many agents worked at once, on average, while any did.
	Width float64 `json:"width"`
	// Peak is the most agents working in one minute.
	Peak int `json:"peak"`
	// PresentHours is the time from the person's first prompt of the day
	// that started work to their last.
	PresentHours float64 `json:"present_hours"`
	// AwayHours is the time agents worked outside it.
	AwayHours float64 `json:"away_hours"`
	// WaitingHours is lead agents' time waiting on the person inside it,
	// added up.
	WaitingHours float64 `json:"waiting_hours"`
	// Answer is the median minutes from a lead going quiet to the
	// person's next prompt in it, for the prompts of the day.
	Answer *float64 `json:"answer_minutes,omitempty"`
	// Prompts are the person's prompts that started work.
	Prompts int64 `json:"prompts"`
	// Items is how many Vantage items the person's agent runs worked.
	Items int `json:"items"`
}

// Lookback is how far before a span's start its turns and replies are
// read, so a turn begun before midnight still starts the work after it.
const Lookback = 24 * time.Hour

// MaxPaceDays is the longest span an orchestration covers.
const MaxPaceDays = 31

// BuildOrchestration reads rows and turns from Lookback before from up to
// to, and gives each person's days from from up to to in loc. owners names
// a machine's person; claims are the Vantage claims, for the items.
func BuildOrchestration(rows []Row, turns []TurnRow, claims []Claim, owners map[string]string, from, to time.Time, loc *time.Location) Orchestration {
	out := Orchestration{From: from, To: to, Zone: loc.String(), People: []Pace{}}
	start := from.Add(-Lookback)
	n := int(to.Sub(start) / time.Minute)
	if n <= 0 {
		return out
	}
	at := func(t time.Time) int { return int(t.Sub(start) / time.Minute) }
	person := func(machine string) string {
		if o := owners[machine]; o != "" {
			return o
		}
		return machine
	}

	type convKey struct{ machine, id string }
	type conv struct {
		person  string
		lead    bool
		replies map[int]struct{}
		prompts map[int]int64
		notices map[int]int64
	}
	convs := map[convKey]*conv{}
	get := func(machine, id, role string) *conv {
		k := convKey{machine, id}
		c := convs[k]
		if c == nil {
			c = &conv{person: person(machine), lead: role != Child, replies: map[int]struct{}{}, prompts: map[int]int64{}, notices: map[int]int64{}}
			convs[k] = c
		}
		return c
	}
	people := map[string]*paceAcc{}
	pacc := func(p string) *paceAcc {
		a := people[p]
		if a == nil {
			a = &paceAcc{machines: map[string]struct{}{}, working: make([]int, n), waiting: make([]int, n), prompts: map[int]int64{}, items: map[int]map[string]struct{}{}}
			people[p] = a
		}
		return a
	}

	byRun := map[string][]Claim{}
	for _, c := range claims {
		byRun[c.Run] = append(byRun[c.Run], c)
	}
	for run := range byRun {
		cs := byRun[run]
		sort.Slice(cs, func(a, b int) bool { return cs[a].At.Before(cs[b].At) })
	}

	for _, r := range rows {
		i := at(r.Minute)
		if i < 0 || i >= n {
			continue
		}
		c := get(r.Machine, r.Conversation, r.Role)
		c.replies[i] = struct{}{}
		a := pacc(c.person)
		a.machines[r.Machine] = struct{}{}
		if cs := byRun[RunOf(r.Conversation)]; len(cs) > 0 && !r.Minute.Before(from) {
			if a.items[i] == nil {
				a.items[i] = map[string]struct{}{}
			}
			a.items[i][itemAt(cs, r.Minute).Item] = struct{}{}
		}
	}
	for _, t := range turns {
		i := at(t.Minute)
		if i < 0 || i >= n {
			continue
		}
		c := get(t.Machine, t.Conversation, t.Role)
		pacc(c.person).machines[t.Machine] = struct{}{}
		if t.Prompts > 0 {
			c.prompts[i] += t.Prompts
		}
		if t.Notices > 0 {
			c.notices[i] += t.Notices
		}
	}

	for _, c := range convs {
		a := pacc(c.person)
		replies := sorted(c.replies)
		starts := map[int]struct{}{}
		for i := range c.prompts {
			starts[i] = struct{}{}
		}
		for i := range c.notices {
			starts[i] = struct{}{}
		}
		if len(starts) == 0 {
			for _, s := range spans(c.replies) {
				for i := s.Start; i < s.End; i++ {
					a.working[i]++
				}
			}
			continue
		}
		bounds := sorted(starts)
		// Replies before the first turn belong to one the read did not reach.
		segs := []Span{}
		if len(replies) > 0 && replies[0] < bounds[0] {
			last := replies[0]
			for _, r := range replies {
				if r >= bounds[0] {
					break
				}
				last = r
			}
			segs = append(segs, Span{Start: replies[0], End: last + 1})
		}
		for b, s := range bounds {
			next := n
			if b+1 < len(bounds) {
				next = bounds[b+1]
			}
			// The last reply in [s, next), if any.
			j := sort.SearchInts(replies, next) - 1
			if j >= 0 && replies[j] >= s {
				segs = append(segs, Span{Start: s, End: replies[j] + 1})
				// Only a prompt that started work says the person was there.
				if c.lead {
					a.prompts[s] += c.prompts[s]
				}
			}
			if !c.lead || c.prompts[s] == 0 {
				continue
			}
			// The person answered: the lead waited from its last reply before.
			k := sort.SearchInts(replies, s) - 1
			if k < 0 {
				continue
			}
			quiet := replies[k] + 1
			if quiet < s {
				for i := quiet; i < s; i++ {
					a.waiting[i]++
				}
			}
			a.answers = append(a.answers, answer{at: s, minutes: float64(s - replies[k])})
		}
		for _, sg := range segs {
			for i := sg.Start; i < sg.End; i++ {
				a.working[i]++
			}
		}
	}

	type day struct {
		name   string
		lo, hi int
	}
	var days []day
	for d := from.In(loc); d.Before(to); d = d.AddDate(0, 0, 1) {
		lo, hi := at(d), at(d.AddDate(0, 0, 1))
		days = append(days, day{d.Format(time.DateOnly), lo, min(hi, n)})
	}
	for p, a := range people {
		pace := Pace{Person: p, Machines: []string{}, Days: []PaceDay{}}
		for m := range a.machines {
			pace.Machines = append(pace.Machines, m)
		}
		sort.Strings(pace.Machines)
		var all []float64
		items := map[string]struct{}{}
		lo, hi := at(from), min(at(to), n)
		for _, d := range days {
			pd := a.day(d.lo, d.hi)
			pd.Day = d.name
			var ans []float64
			for _, x := range a.answers {
				if x.at >= d.lo && x.at < d.hi {
					ans = append(ans, x.minutes)
				}
			}
			all = append(all, ans...)
			pd.Answer = median(ans)
			seen := map[string]struct{}{}
			for i := d.lo; i < d.hi; i++ {
				for it := range a.items[i] {
					seen[it] = struct{}{}
					items[it] = struct{}{}
				}
			}
			pd.Items = len(seen)
			pace.Days = append(pace.Days, pd)
			pace.Total.add(pd)
		}
		pace.Total.Peak = 0
		for i := lo; i < hi; i++ {
			pace.Total.Peak = max(pace.Total.Peak, a.working[i])
		}
		if pace.Total.BusyHours > 0 {
			pace.Total.Width = pace.Total.AgentHours / pace.Total.BusyHours
		}
		pace.Total.Answer = median(all)
		pace.Total.Items = len(items)
		if pace.Total.AgentHours == 0 && pace.Total.Prompts == 0 {
			continue
		}
		out.People = append(out.People, pace)
	}
	sort.Slice(out.People, func(x, y int) bool {
		a, b := out.People[x].Total, out.People[y].Total
		if a.AgentHours != b.AgentHours {
			return a.AgentHours > b.AgentHours
		}
		return out.People[x].Person < out.People[y].Person
	})
	return out
}

// answer is one prompt that answered a lead, and how long the lead had been
// quiet.
type answer struct {
	at      int
	minutes float64
}

// paceAcc is one person's minutes over the read: how many agents worked and
// waited in each, their prompts, their answers, and the items worked.
type paceAcc struct {
	machines map[string]struct{}
	working  []int
	waiting  []int
	prompts  map[int]int64
	answers  []answer
	items    map[int]map[string]struct{}
}

// day is the person's minutes from lo up to hi, without the answers and
// items.
func (a *paceAcc) day(lo, hi int) PaceDay {
	d := PaceDay{Hours: float64(hi-lo) / 60}
	first, last := -1, -1
	for i := lo; i < hi; i++ {
		if k := a.prompts[i]; k > 0 {
			d.Prompts += k
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	busy, agent := 0, 0
	away, waiting := 0, 0
	for i := lo; i < hi; i++ {
		w := a.working[i]
		agent += w
		d.Peak = max(d.Peak, w)
		present := first >= 0 && i >= first && i <= last
		if w > 0 {
			busy++
			if !present {
				away++
			}
		}
		if present {
			waiting += a.waiting[i]
		}
	}
	d.BusyHours, d.AgentHours = float64(busy)/60, float64(agent)/60
	d.AwayHours, d.WaitingHours = float64(away)/60, float64(waiting)/60
	if first >= 0 {
		d.PresentHours = float64(last-first+1) / 60
	}
	if busy > 0 {
		d.Width = float64(agent) / float64(busy)
	}
	return d
}

// add adds a day into a span's total. Width, Peak, Answer, and Items are
// the span's own and are set apart.
func (t *PaceDay) add(d PaceDay) {
	t.Hours += d.Hours
	t.BusyHours += d.BusyHours
	t.AgentHours += d.AgentHours
	t.PresentHours += d.PresentHours
	t.AwayHours += d.AwayHours
	t.WaitingHours += d.WaitingHours
	t.Prompts += d.Prompts
}

// sorted is a set's members, smallest first.
func sorted(set map[int]struct{}) []int {
	out := make([]int, 0, len(set))
	for i := range set {
		out = append(out, i)
	}
	sort.Ints(out)
	return out
}

// median is the middle of vs, or nil for none.
func median(vs []float64) *float64 {
	if len(vs) == 0 {
		return nil
	}
	s := append([]float64(nil), vs...)
	sort.Float64s(s)
	m := s[len(s)/2]
	if len(s)%2 == 0 {
		m = (s[len(s)/2-1] + s[len(s)/2]) / 2
	}
	return &m
}

// Orchestration is each person's days from from up to to in loc, from the
// store: replies and turns from Lookback before from, and every claim.
func (c *Collector) Orchestration(ctx context.Context, from, to time.Time, loc *time.Location) (Orchestration, error) {
	rows, err := c.store.Rows(ctx, from.Add(-Lookback), to)
	if err != nil {
		return Orchestration{}, err
	}
	turns, err := c.store.Turns(ctx, from.Add(-Lookback), to)
	if err != nil {
		return Orchestration{}, err
	}
	links, err := c.store.Links(ctx)
	if err != nil {
		return Orchestration{}, err
	}
	return BuildOrchestration(rows, turns, links.Claims, c.owners, from, to, loc), nil
}
