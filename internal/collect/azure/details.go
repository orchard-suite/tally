package azure

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/ledger"
)

// Details is the Azure adapter of the cost ledger (ORC-4015): it reads
// each subscription's cost details report from Cost Management, actual
// and amortized, and maps its lines to FOCUS rows. A month is final when
// every line names the invoice that billed it, which Azure writes once
// the invoice is issued. It signs in as the pod's Azure identity, which
// needs Cost Management Reader on each subscription.
type Details struct {
	identity Identity
	only     []string
	http     *http.Client
	log      *slog.Logger
	inst     *collect.Instruments
	// poll is the longest wait between two looks at a report.
	poll time.Duration
	arm  string
}

// DetailsFromEnv builds the adapter with COST_AZURE=on and the identity's
// environment, or nil without it. AZURE_SUBSCRIPTIONS names the
// subscriptions to read; empty reads every one the identity can see.
func DetailsFromEnv(log *slog.Logger, inst *collect.Instruments) (*Details, error) {
	if os.Getenv("COST_AZURE") != "on" {
		log.Info("azure cost rows off: COST_AZURE=on is not set")
		return nil, nil
	}
	id, err := FromIdentityEnv()
	if err != nil {
		return nil, fmt.Errorf("azure cost rows: %w", err)
	}
	d := &Details{identity: id, http: &http.Client{Timeout: 5 * time.Minute}, log: log, inst: inst, poll: time.Minute, arm: ARM}
	for _, s := range strings.Split(os.Getenv("AZURE_SUBSCRIPTIONS"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			d.only = append(d.only, s)
		}
	}
	return d, nil
}

func (d *Details) Provider() string { return "azure" }

// Accounts lists the subscriptions, each by its resource id.
func (d *Details) Accounts(ctx context.Context) ([]ledger.Account, error) {
	ids := d.only
	if len(ids) == 0 {
		token, err := d.token(ctx)
		if err != nil {
			return nil, err
		}
		c := &Collector{http: d.http, inst: d.inst}
		if ids, err = c.subscriptions(ctx, token); err != nil {
			return nil, err
		}
	}
	out := make([]ledger.Account, 0, len(ids))
	for _, id := range ids {
		out = append(out, ledger.Account{ID: AccountID(id)})
	}
	return out, nil
}

// AccountID is a subscription's resource id, lower case.
func AccountID(subscription string) string {
	return "/subscriptions/" + strings.ToLower(strings.TrimSpace(subscription))
}

func (d *Details) token(ctx context.Context) (string, error) {
	token, err := SignIn(ctx, d.identity)
	if err != nil {
		d.inst.Upstream(ctx, "azure-signin", collect.Failed)
		return "", err
	}
	d.inst.Upstream(ctx, "azure-signin", collect.OK)
	return token, nil
}

// Read reads one subscription's month to today: both reports, shaped.
func (d *Details) Read(ctx context.Context, account ledger.Account, m ledger.Month, now time.Time) (ledger.Read, error) {
	token, err := d.token(ctx)
	if err != nil {
		return ledger.Read{}, err
	}
	last := m.End().AddDate(0, 0, -1)
	if today := now.UTC().Truncate(24 * time.Hour); today.Before(last) {
		last = today
	}
	var blobs [2][][]byte
	for i, metric := range []string{"ActualCost", "AmortizedCost"} {
		if blobs[i], err = d.report(ctx, token, account.ID, metric, m.Time, last); err != nil {
			return ledger.Read{}, fmt.Errorf("%s %s %s: %w", account.ID, m, metric, err)
		}
	}
	return ShapeDetails(blobs[0], blobs[1], m, now)
}

// report asks for one cost details report and waits for it.
func (d *Details) report(ctx context.Context, token, scope, metric string, from, to time.Time) ([][]byte, error) {
	body, _ := json.Marshal(map[string]any{"metric": metric, "timePeriod": map[string]string{"start": from.Format(time.DateOnly), "end": to.Format(time.DateOnly)}})
	endpoint := d.arm + scope + "/providers/Microsoft.CostManagement/generateCostDetailsReport?api-version=2023-11-01"
	var location string
	for attempt := 0; ; attempt++ {
		res, raw, err := d.do(ctx, http.MethodPost, endpoint, token, body)
		if err != nil {
			return nil, err
		}
		if wait := RetryAfter(res.Header); res.StatusCode == http.StatusTooManyRequests && attempt < 3 && wait <= maxWait {
			if err := sleep(ctx, wait); err != nil {
				return nil, err
			}
			continue
		}
		if res.StatusCode == http.StatusNoContent {
			return nil, nil
		}
		if res.StatusCode != http.StatusAccepted && res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("cost details: %s: %s", res.Status, firstLine(raw))
		}
		if location = res.Header.Get("Location"); location == "" {
			return manifestBlobs(ctx, d, raw)
		}
		if err := sleep(ctx, min(RetryAfter(res.Header), d.poll)); err != nil {
			return nil, err
		}
		break
	}
	for range 120 {
		res, raw, err := d.do(ctx, http.MethodGet, location, token, nil)
		if err != nil {
			return nil, err
		}
		switch res.StatusCode {
		case http.StatusOK:
			return manifestBlobs(ctx, d, raw)
		case http.StatusAccepted, http.StatusTooManyRequests:
			if err := sleep(ctx, min(RetryAfter(res.Header), d.poll)); err != nil {
				return nil, err
			}
		case http.StatusNoContent:
			return nil, nil
		default:
			return nil, fmt.Errorf("cost details report: %s: %s", res.Status, firstLine(raw))
		}
	}
	return nil, errors.New("cost details report: still not ready")
}

func manifestBlobs(ctx context.Context, d *Details, raw []byte) ([][]byte, error) {
	var op struct {
		Status   string `json:"status"`
		Manifest struct {
			Compressed bool `json:"compressData"`
			Blobs      []struct {
				Link string `json:"blobLink"`
			} `json:"blobs"`
		} `json:"manifest"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &op); err != nil {
		return nil, fmt.Errorf("cost details report: %w", err)
	}
	switch op.Status {
	case "Completed":
	case "NoDataFound":
		return nil, nil
	default:
		return nil, fmt.Errorf("cost details report %s: %s", op.Status, op.Error.Message)
	}
	var out [][]byte
	for _, b := range op.Manifest.Blobs {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.Link, nil)
		if err != nil {
			return nil, err
		}
		res, err := d.http.Do(req)
		if err != nil {
			d.inst.Upstream(ctx, "azure-cost-details", collect.Failed)
			return nil, err
		}
		var r io.Reader = io.LimitReader(res.Body, 4<<30)
		if op.Manifest.Compressed {
			gz, err := gzip.NewReader(r)
			if err != nil {
				res.Body.Close()
				return nil, err
			}
			r = gz
		}
		blob, err := io.ReadAll(r)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			d.inst.Upstream(ctx, "azure-cost-details", collect.Failed)
			return nil, fmt.Errorf("cost details blob: %s %v", res.Status, err)
		}
		d.inst.Upstream(ctx, "azure-cost-details", collect.OK)
		out = append(out, blob)
	}
	return out, nil
}

func (d *Details) do(ctx context.Context, method, url, token string, body []byte) (*http.Response, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.http.Do(req)
	if err != nil {
		d.inst.Upstream(ctx, "azure-cost-management", collect.Failed)
		return nil, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	switch {
	case err != nil:
		d.inst.Upstream(ctx, "azure-cost-management", collect.Failed)
	case res.StatusCode == http.StatusTooManyRequests:
		d.inst.Upstream(ctx, "azure-cost-management", collect.Refused)
	case res.StatusCode >= 300:
		d.inst.Upstream(ctx, "azure-cost-management", collect.Failed)
	default:
		d.inst.Upstream(ctx, "azure-cost-management", collect.OK)
	}
	return res, raw, err
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// detail names the columns of a cost details line by what they mean, each
// under every name the agreements spell it.
var detail = map[string][]string{
	"invoice":     {"invoiceid"},
	"date":        {"date", "usagedatetime"},
	"account":     {"subscriptionid", "subscriptionguid"},
	"accountName": {"subscriptionname"},
	"billing":     {"billingaccountid"},
	"group":       {"resourcegroupname", "resourcegroup"},
	"resource":    {"resourceid", "instancename"},
	"category":    {"metercategory"},
	"subcategory": {"metersubcategory"},
	"meter":       {"metername"},
	"meterId":     {"meterid"},
	"family":      {"servicefamily"},
	"chargeType":  {"chargetype"},
	"frequency":   {"frequency"},
	"model":       {"pricingmodel"},
	"benefit":     {"benefitid", "reservationid"},
	"quantity":    {"quantity"},
	"unit":        {"unitofmeasure"},
	"unitPrice":   {"unitprice"},
	"listPrice":   {"paygprice"},
	"cost":        {"costinbillingcurrency", "cost", "pretaxcost"},
	"currency":    {"billingcurrency", "billingcurrencycode"},
	"location":    {"resourcelocation"},
}

type columns map[string]int

func (c columns) get(rec []string, name string) string {
	if i, ok := c[name]; ok && i < len(rec) {
		return strings.TrimSpace(rec[i])
	}
	return ""
}

func (c columns) num(rec []string, name string) float64 {
	f, _ := strconv.ParseFloat(c.get(rec, name), 64)
	return f
}

// line is one cost details line with what the ledger needs of it.
type line struct {
	row     ledger.Row
	invoice string
}

// parseDetails reads one report's CSV. A report's first column may carry
// a byte order mark.
func parseDetails(blob []byte) ([]line, error) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(blob, []byte("\xef\xbb\xbf"))))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	head, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cost details: %w", err)
	}
	at := map[string]int{}
	for i, h := range head {
		at[strings.ToLower(strings.TrimSpace(h))] = i
	}
	cols := columns{}
	for name, spellings := range detail {
		for _, s := range spellings {
			if i, ok := at[s]; ok {
				cols[name] = i
				break
			}
		}
	}
	for _, need := range []string{"date", "account", "cost", "category", "meter", "quantity"} {
		if _, ok := cols[need]; !ok {
			return nil, fmt.Errorf("cost details: no %s column", need)
		}
	}
	var out []line
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("cost details: %w", err)
		}
		day, err := parseDay(cols.get(rec, "date"))
		if err != nil {
			return nil, err
		}
		account := AccountID(cols.get(rec, "account"))
		resource := strings.ToLower(cols.get(rec, "resource"))
		group := ""
		if g := cols.get(rec, "group"); g != "" {
			group = account + "/resourcegroups/" + strings.ToLower(g)
		}
		if resource == "" {
			resource = group
		}
		if resource == "" {
			resource = account
		}
		category, sub, meter := cols.get(rec, "category"), cols.get(rec, "subcategory"), cols.get(rec, "meter")
		if sub != "" && !strings.EqualFold(sub, category) && !strings.Contains(strings.ToLower(meter), strings.ToLower(sub)) {
			meter = sub + " " + meter
		}
		model := cols.get(rec, "model")
		commitment := strings.ToLower(cols.get(rec, "benefit"))
		out = append(out, line{invoice: cols.get(rec, "invoice"), row: ledger.Row{
			Provider:               "azure",
			BillingAccountID:       cols.get(rec, "billing"),
			SubAccountID:           account,
			SubAccountName:         cols.get(rec, "accountName"),
			Day:                    day,
			GroupID:                group,
			ResourceID:             resource,
			ResourceName:           lastSegment(resource),
			ServiceName:            category,
			ServiceCategory:        cols.get(rec, "family"),
			SkuID:                  strings.ToLower(cols.get(rec, "meterId")),
			SkuMeter:               meter,
			ChargeCategory:         chargeCategory(cols.get(rec, "chargeType")),
			ChargeFrequency:        chargeFrequency(cols.get(rec, "frequency")),
			CommitmentDiscountID:   commitment,
			CommitmentDiscountType: commitmentType(model, commitment),
			PricingUnit:            cols.get(rec, "unit"),
			ConsumedQuantity:       cols.num(rec, "quantity"),
			BilledCost:             cols.num(rec, "cost"),
			ContractedUnitPrice:    cols.num(rec, "unitPrice"),
			ListUnitPrice:          cols.num(rec, "listPrice"),
			BillingCurrency:        cols.get(rec, "currency"),
			RegionID:               strings.ToLower(cols.get(rec, "location")),
		}})
	}
}

// ShapeDetails turns one month's actual and amortized reports into rows:
// billed cost, quantity, and prices from the actual report, effective
// cost from the amortized one, summed by row. The month is final once it
// has ended and every actual line names its invoice.
func ShapeDetails(actual, amortized [][]byte, m ledger.Month, now time.Time) (ledger.Read, error) {
	var rows []ledger.Row
	final := !now.Before(m.End())
	seen := 0
	for _, blob := range actual {
		lines, err := parseDetails(blob)
		if err != nil {
			return ledger.Read{}, err
		}
		for _, l := range lines {
			if !m.Has(l.row.Day) {
				continue
			}
			seen++
			if l.invoice == "" {
				final = false
			}
			rows = append(rows, l.row)
		}
	}
	for _, blob := range amortized {
		lines, err := parseDetails(blob)
		if err != nil {
			return ledger.Read{}, err
		}
		for _, l := range lines {
			if !m.Has(l.row.Day) {
				continue
			}
			r := l.row
			r.EffectiveCost, r.BilledCost, r.ConsumedQuantity = r.BilledCost, 0, 0
			r.ContractedUnitPrice, r.ListUnitPrice = 0, 0
			rows = append(rows, r)
		}
	}
	return ledger.Read{Rows: ledger.Fold(rows), Final: final && seen > 0}, nil
}

func parseDay(s string) (time.Time, error) {
	for _, layout := range []string{"01/02/2006", time.DateOnly, "2006-01-02T15:04:05Z", "2006-01-02T15:04:05", "1/2/2006"} {
		if t, err := time.Parse(layout, s); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
		}
	}
	return time.Time{}, fmt.Errorf("cost details: date %q", s)
}

func chargeCategory(t string) string {
	switch strings.ToLower(t) {
	case "purchase":
		return "Purchase"
	case "tax":
		return "Tax"
	case "refund", "credit":
		return "Credit"
	case "roundingadjustment", "adjustment":
		return "Adjustment"
	}
	return "Usage"
}

func chargeFrequency(f string) string {
	switch strings.ToLower(f) {
	case "onetime":
		return "One-Time"
	case "recurring":
		return "Recurring"
	}
	return "Usage-Based"
}

func commitmentType(model, id string) string {
	if id == "" {
		return ""
	}
	switch strings.ToLower(model) {
	case "savingsplan":
		return "Savings Plan"
	}
	return "Reservation"
}

func lastSegment(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}
