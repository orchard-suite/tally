// Package ledger keeps cloud cost as rows (ORC-4015): one row per day,
// account, resource, service, and meter, in the columns of FOCUS, the
// FinOps Foundation's open billing specification, in Tally's own Postgres
// database. Each cloud is a Source that maps its own export to a Row; no
// provider's field name reaches this package. The ledger answers what a
// scope cost by the day, what moved between two periods, and what a month
// will end at; it sends cost.period_closed when a provider closes an
// account's month.
package ledger

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Row is one day of one meter on one resource, in FOCUS columns. Names
// that FOCUS does not define carry its x_ prefix.
type Row struct {
	Provider         string `json:"provider"`
	BillingAccountID string `json:"billing_account_id"`
	// SubAccountID is the account the provider bills under, by the
	// provider's own id, lower case: an Azure subscription's resource id.
	SubAccountID   string `json:"sub_account_id"`
	SubAccountName string `json:"sub_account_name"`
	// Day is the charge period's start, a UTC midnight.
	Day time.Time `json:"charge_period_start"`
	// GroupID is the provider's container between account and resource,
	// by its id, lower case, or empty: an Azure resource group.
	GroupID      string `json:"x_group_id"`
	ResourceID   string `json:"resource_id"`
	ResourceName string `json:"resource_name"`
	// ServiceName is what the provider sells, such as Storage.
	ServiceName     string `json:"service_name"`
	ServiceCategory string `json:"service_category"`
	// SkuID is the meter's id; SkuMeter is its name.
	SkuID    string `json:"sku_id"`
	SkuMeter string `json:"sku_meter"`
	// ChargeCategory is Usage, Purchase, Tax, Credit, or Adjustment.
	ChargeCategory string `json:"charge_category"`
	// ChargeFrequency is One-Time, Recurring, or Usage-Based.
	ChargeFrequency string `json:"charge_frequency"`
	// CommitmentDiscountID names the reservation or savings plan that
	// covered the row, lower case, or is empty.
	CommitmentDiscountID   string  `json:"commitment_discount_id"`
	CommitmentDiscountType string  `json:"commitment_discount_type"`
	PricingUnit            string  `json:"pricing_unit"`
	ConsumedQuantity       float64 `json:"consumed_quantity"`
	// BilledCost is what the invoice charges; EffectiveCost is the
	// amortized cost, a commitment's price spread over the days it covers.
	BilledCost          float64 `json:"billed_cost"`
	EffectiveCost       float64 `json:"effective_cost"`
	ContractedUnitPrice float64 `json:"contracted_unit_price"`
	ListUnitPrice       float64 `json:"list_unit_price"`
	BillingCurrency     string  `json:"billing_currency"`
	RegionID            string  `json:"region_id"`
	// Entity is the catalog entity the row bills, blueprint:key, or empty
	// when the catalog does not hold it (unmapped).
	Entity string `json:"x_entity,omitempty"`
}

// key is what makes a row one row.
type key struct {
	provider, account, resource, service, sku, meter, category, commitment, unit, currency string
	day                                                                                    time.Time
}

func (r Row) key() key {
	return key{r.Provider, r.SubAccountID, r.ResourceID, r.ServiceName, r.SkuID, r.SkuMeter, r.ChargeCategory, r.CommitmentDiscountID, r.PricingUnit, r.BillingCurrency, r.Day}
}

// Fold sums the rows that share a key into one, so an adapter may hand
// over a provider's export line by line. A unit price keeps the first one
// that is not zero.
func Fold(rows []Row) []Row {
	at := map[key]int{}
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		k := r.key()
		i, ok := at[k]
		if !ok {
			at[k] = len(out)
			out = append(out, r)
			continue
		}
		o := &out[i]
		o.ConsumedQuantity += r.ConsumedQuantity
		o.BilledCost += r.BilledCost
		o.EffectiveCost += r.EffectiveCost
		if o.ContractedUnitPrice == 0 {
			o.ContractedUnitPrice = r.ContractedUnitPrice
		}
		if o.ListUnitPrice == 0 {
			o.ListUnitPrice = r.ListUnitPrice
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.Day.Equal(b.Day) {
			return a.Day.Before(b.Day)
		}
		return a.ResourceID+a.SkuID+a.ChargeCategory+a.CommitmentDiscountID < b.ResourceID+b.SkuID+b.ChargeCategory+b.CommitmentDiscountID
	})
	return out
}

// Month is a calendar month in UTC, named by its first day.
type Month struct{ time.Time }

// MonthOf is the month a time falls in, in UTC.
func MonthOf(t time.Time) Month {
	t = t.UTC()
	return Month{time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)}
}

// ParseMonth reads 2006-01.
func ParseMonth(s string) (Month, error) {
	t, err := time.Parse("2006-01", strings.TrimSpace(s))
	if err != nil {
		return Month{}, fmt.Errorf("month %q: want YYYY-MM", s)
	}
	return Month{t}, nil
}

func (m Month) String() string { return m.Format("2006-01") }
func (m Month) End() time.Time { return m.AddDate(0, 1, 0) }
func (m Month) Next() Month    { return Month{m.AddDate(0, 1, 0)} }
func (m Month) Prev() Month    { return Month{m.AddDate(0, -1, 0)} }
func (m Month) Days() int      { return int(m.End().Sub(m.Time).Hours() / 24) }
func (m Month) Has(t time.Time) bool {
	return !t.Before(m.Time) && t.Before(m.End())
}

// Period is a half-open range of whole UTC days.
type Period struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// MonthPeriod is a whole month.
func MonthPeriod(m Month) Period { return Period{From: m.Time, To: m.End()} }

// ParsePeriod reads a month (2006-01) or a range of days
// (2006-01-02..2006-01-31, the last day included).
func ParsePeriod(s string) (Period, error) {
	if from, to, ok := strings.Cut(s, ".."); ok {
		f, err1 := time.Parse(time.DateOnly, strings.TrimSpace(from))
		t, err2 := time.Parse(time.DateOnly, strings.TrimSpace(to))
		if err1 != nil || err2 != nil || t.Before(f) {
			return Period{}, fmt.Errorf("period %q: want YYYY-MM or YYYY-MM-DD..YYYY-MM-DD", s)
		}
		return Period{From: f, To: t.AddDate(0, 0, 1)}, nil
	}
	m, err := ParseMonth(s)
	if err != nil {
		return Period{}, fmt.Errorf("period %q: want YYYY-MM or YYYY-MM-DD..YYYY-MM-DD", s)
	}
	return MonthPeriod(m), nil
}

func (p Period) String() string {
	if p.From.Day() == 1 && p.To.Equal(p.From.AddDate(0, 1, 0)) {
		return p.From.Format("2006-01")
	}
	return p.From.Format(time.DateOnly) + ".." + p.To.AddDate(0, 0, -1).Format(time.DateOnly)
}

// Account is one account a source reads.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Read is one account's month as a source read it.
type Read struct {
	Rows []Row
	// Final is true once the provider has closed the month: it bills
	// nothing more for it.
	Final bool
}
