package ledger

import (
	"math"
	"sort"
)

// The states of a line between two periods.
const (
	LineNew   = "new"
	LineGone  = "gone"
	LineMoved = "moved"
	LineHeld  = "held"
)

// Change is one line's cost in two periods, and what moved it: what its
// price moved and what its quantity moved, which add up to the change.
// Quantities and unit prices are set at the meter level alone.
type Change struct {
	Service      string `json:"service,omitempty"`
	Group        string `json:"group,omitempty"`
	Resource     string `json:"resource,omitempty"`
	ResourceName string `json:"resource_name,omitempty"`
	Entity       string `json:"entity,omitempty"`
	Meter        string `json:"meter,omitempty"`
	Unit         string `json:"unit,omitempty"`
	Currency     string `json:"currency"`
	// State is new, gone, moved, or held.
	State          string   `json:"state"`
	Before         float64  `json:"before"`
	After          float64  `json:"after"`
	Change         float64  `json:"change"`
	PriceEffect    float64  `json:"price_effect"`
	QuantityEffect float64  `json:"quantity_effect"`
	BeforeQuantity *float64 `json:"before_quantity,omitempty"`
	AfterQuantity  *float64 `json:"after_quantity,omitempty"`
	BeforePrice    *float64 `json:"before_unit_price,omitempty"`
	AfterPrice     *float64 `json:"after_unit_price,omitempty"`
	// Commitments are those that covered the line in each period.
	CommitmentsBefore []string `json:"commitments_before,omitempty"`
	CommitmentsAfter  []string `json:"commitments_after,omitempty"`
}

// Difference is what moved between two periods of one scope.
type Difference struct {
	Scope          string   `json:"scope"`
	Before         Period   `json:"before_period"`
	After          Period   `json:"after_period"`
	By             string   `json:"by"`
	Basis          string   `json:"cost"`
	BeforeTotal    float64  `json:"before"`
	AfterTotal     float64  `json:"after"`
	Change         float64  `json:"change"`
	PriceEffect    float64  `json:"price_effect"`
	QuantityEffect float64  `json:"quantity_effect"`
	Lines          []Change `json:"lines"`
	// Final says, for each month either period touches, whether the
	// provider has closed it for every account in the scope.
	Final map[string]bool `json:"final"`
}

// cent is the least change a line must make to be listed.
const cent = 0.005

// Diff sets two periods' meter lines side by side and splits each change
// into price and quantity, then rolls them up to the level asked for. A
// meter used in both periods splits as (new price - old price) x new
// quantity, and (new quantity - old quantity) x old price; a meter in one
// period alone, or with no quantity on one side, moved by quantity; a
// charge with no quantity on either side (a fixed fee) moved by price.
func Diff(before, after []Line, by, basis string) Difference {
	type pair struct {
		a, b *Line
	}
	pairs := map[string]*pair{}
	var order []string
	for i := range before {
		k := before[i].Key()
		if pairs[k] == nil {
			pairs[k] = &pair{}
			order = append(order, k)
		}
		pairs[k].a = &before[i]
	}
	for i := range after {
		k := after[i].Key()
		if pairs[k] == nil {
			pairs[k] = &pair{}
			order = append(order, k)
		}
		pairs[k].b = &after[i]
	}
	d := Difference{By: by, Basis: basis}
	rolled := map[string]*Change{}
	var keys []string
	for _, k := range order {
		p := pairs[k]
		c := meterChange(p.a, p.b, basis)
		d.BeforeTotal += c.Before
		d.AfterTotal += c.After
		d.PriceEffect += c.PriceEffect
		d.QuantityEffect += c.QuantityEffect
		rk := rollKey(c, by)
		r := rolled[rk]
		if r == nil {
			r = &Change{Currency: c.Currency}
			setLevel(r, c, by)
			rolled[rk] = r
			keys = append(keys, rk)
		}
		r.Before += c.Before
		r.After += c.After
		r.PriceEffect += c.PriceEffect
		r.QuantityEffect += c.QuantityEffect
		r.CommitmentsBefore = union(r.CommitmentsBefore, c.CommitmentsBefore)
		r.CommitmentsAfter = union(r.CommitmentsAfter, c.CommitmentsAfter)
		if by == ByMeter {
			r.BeforeQuantity, r.AfterQuantity, r.BeforePrice, r.AfterPrice = c.BeforeQuantity, c.AfterQuantity, c.BeforePrice, c.AfterPrice
		}
	}
	d.Change = d.AfterTotal - d.BeforeTotal
	for _, k := range keys {
		r := rolled[k]
		r.Change = r.After - r.Before
		r.State = state(r.Before, r.After)
		if math.Abs(r.Change) < cent && r.State == LineHeld {
			continue
		}
		d.Lines = append(d.Lines, *r)
	}
	sort.SliceStable(d.Lines, func(i, j int) bool { return math.Abs(d.Lines[i].Change) > math.Abs(d.Lines[j].Change) })
	if d.Lines == nil {
		d.Lines = []Change{}
	}
	return d
}

func meterChange(a, b *Line, basis string) Change {
	var c Change
	ref := b
	if ref == nil {
		ref = a
	}
	c.Service, c.Group, c.Resource, c.ResourceName, c.Entity, c.Meter, c.Unit, c.Currency = ref.Service, ref.Group, ref.Resource, ref.ResourceName, ref.Entity, ref.Meter, ref.Unit, ref.Currency
	var qa, qb float64
	if a != nil {
		c.Before, qa = a.Cost(basis), a.Quantity
		c.BeforeQuantity = ptr(qa)
		c.CommitmentsBefore = a.Commitments
		if qa != 0 {
			c.BeforePrice = ptr(c.Before / qa)
		}
	}
	if b != nil {
		c.After, qb = b.Cost(basis), b.Quantity
		c.AfterQuantity = ptr(qb)
		c.CommitmentsAfter = b.Commitments
		if qb != 0 {
			c.AfterPrice = ptr(c.After / qb)
		}
	}
	change := c.After - c.Before
	switch {
	case a == nil || b == nil:
		c.QuantityEffect = change
	case qa == 0 && qb == 0:
		c.PriceEffect = change
	case qa == 0 || qb == 0:
		c.QuantityEffect = change
	case qa == qb:
		c.PriceEffect = change
	case c.Before*qb == c.After*qa:
		c.QuantityEffect = change
	default:
		pa, pb := c.Before/qa, c.After/qb
		c.PriceEffect = (pb - pa) * qb
		c.QuantityEffect = change - c.PriceEffect
	}
	return c
}

func state(before, after float64) string {
	switch {
	case before == 0 && after != 0:
		return LineNew
	case before != 0 && after == 0:
		return LineGone
	case math.Abs(after-before) < cent:
		return LineHeld
	}
	return LineMoved
}

func rollKey(c Change, by string) string {
	switch by {
	case ByService:
		return c.Currency + "\x00" + c.Service
	case ByGroup:
		return c.Currency + "\x00" + c.Group
	case ByResource:
		return c.Currency + "\x00" + c.Group + "\x00" + c.Resource
	}
	return c.Currency + "\x00" + c.Service + "\x00" + c.Group + "\x00" + c.Resource + "\x00" + c.Meter + "\x00" + c.Unit
}

func setLevel(r *Change, c Change, by string) {
	switch by {
	case ByService:
		r.Service = c.Service
	case ByGroup:
		r.Group = c.Group
	case ByResource:
		r.Group, r.Resource, r.ResourceName, r.Entity = c.Group, c.Resource, c.ResourceName, c.Entity
	default:
		r.Service, r.Group, r.Resource, r.ResourceName, r.Entity, r.Meter, r.Unit = c.Service, c.Group, c.Resource, c.ResourceName, c.Entity, c.Meter, c.Unit
	}
}

func union(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func ptr(f float64) *float64 { return &f }
