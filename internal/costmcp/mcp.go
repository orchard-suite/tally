// Package costmcp is Tally's MCP server for the cost ledger: the tools an
// agent calls to read what a scope cost, by day and by line, and what
// moved between two periods. It runs on the API port behind a cost token,
// stateless, so each call stands alone. Every answer is the ledger's own
// data; a tool judges nothing.
package costmcp

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/orchard-suite/tally/internal/explain"
	"github.com/orchard-suite/tally/internal/ledger"
)

const instructions = `Tally keeps each cloud account's cost as daily rows, down to the meter, and answers questions about a scope. A scope is a provider id (an Azure subscription, /subscriptions/<id>, or a resource group, /subscriptions/<id>/resourceGroups/<name>, or a resource), a catalog entity (blueprint:key), or program:<key>. A month is YYYY-MM, or current or last. Costs are effective (amortized) unless cost=billed. A month is final once the provider has closed it; until then its numbers can still move. Use cost_explain for why each moved line moved: the changes the change record holds for it, the commitments that started or ended, and one state, matched, priced, committed, unexplained, or blind, where blind means nobody reads the writes to its thing and is never the same as unexplained. Use cost_days for a scope's cost each day of a month, by service, group, resource, or meter; cost_forecast for a scope's month-end cost forecast, with its range, each line's part, and the budget the catalog holds on the scope, if any (Tally keeps no budget of its own and judges none); cost_diff for what moved between two periods, each line split into price and quantity and marked new, gone, moved, or held; cost_months for which months are final.`

// Handler is the streamable HTTP endpoint. The caller mounts it at /mcp
// and checks the cost token first.
func Handler(a *ledger.Answers, x *explain.Explainer, version string) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return NewServer(a, x, version) }, &mcp.StreamableHTTPOptions{Stateless: true})
}

// NewServer builds the server with every cost tool.
func NewServer(a *ledger.Answers, x *explain.Explainer, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "tally", Title: "Tally", Version: version}, &mcp.ServerOptions{Instructions: instructions})
	t := &tools{a: a, x: x}
	mcp.AddTool(s, &mcp.Tool{Name: "cost_days", Description: "A scope's cost each day of one month, split by service, group, resource, or meter (the default: one meter on one resource), with the month's totals and whether it is final."}, t.days)
	mcp.AddTool(s, &mcp.Tool{Name: "cost_forecast", Description: "A scope's effective cost forecast to the end of a month: what is charged so far, recurring charges still to be billed, usage at its last week's run rate, a low and a high, each line's part by service (the default), group, resource, or meter, and the budget the catalog holds on the scope beside it. A month that is over forecasts its actual."}, t.forecast)
	mcp.AddTool(s, &mcp.Tool{Name: "cost_diff", Description: "What moved between two periods of a scope: the total change, and each line by service, group, resource, or meter, with what its price moved and what its quantity moved, marked new, gone, moved, or held, largest first."}, t.diff)
	mcp.AddTool(s, &mcp.Tool{Name: "cost_explain", Description: "Why each moved line of a difference moved: for every new, gone, or moved line, largest first, the changes the change record holds for its thing, its group, and its account in both periods (stated changes with their run and effects, and writes nobody stated), the commitments that started or ended on it, the open right-sizing advice on it, and one state: committed, priced (its price moved and its quantity held), matched (changes touched it), unexplained (its thing is watched for writes and nothing touched it), or blind (nobody reads the writes to its thing, so nothing can be said). A stated costs effect is set beside its subject's cost over the next whole month. Evidence only: it judges nothing."}, t.explain)
	mcp.AddTool(s, &mcp.Tool{Name: "cost_months", Description: "Each month the ledger holds for an account, newest first: whether the provider has closed it, how many rows it has, and when it was read."}, t.months)
	return s
}

type tools struct {
	a *ledger.Answers
	x *explain.Explainer
}

// DaysIn is cost_days's input.
type DaysIn struct {
	Scope string `json:"scope" jsonschema:"an account, group, or resource id, a catalog entity as blueprint:key, or program:<key>"`
	Month string `json:"month,omitempty" jsonschema:"YYYY-MM, current (the default), or last"`
	By    string `json:"by,omitempty" jsonschema:"service, group, resource, or meter (the default)"`
}

func (t *tools) days(ctx context.Context, _ *mcp.CallToolRequest, in DaysIn) (*mcp.CallToolResult, ledger.Days, error) {
	scope, m, by, err := ParseMonth(t.a, in.Scope, in.Month, in.By, ledger.ByMeter)
	if err != nil {
		return nil, ledger.Days{}, err
	}
	out, err := t.a.Days(ctx, scope, m, by)
	if err != nil {
		return nil, ledger.Days{}, err
	}
	return text(fmt.Sprintf("%s %s: %.2f %s effective, %.2f billed, %d lines, final %v.", out.Scope, out.Month, out.Effective, out.Currency, out.Billed, len(out.Lines), out.Final)), out, nil
}

// ParseMonth reads a question about one month of a scope; by is
// fallback when empty.
func ParseMonth(a *ledger.Answers, scopeIn, monthIn, byIn, fallback string) (ledger.Scope, ledger.Month, string, error) {
	scope, err := ledger.ParseScope(scopeIn)
	if err != nil {
		return scope, ledger.Month{}, "", err
	}
	m, err := a.MonthOrCurrent(monthIn)
	if err != nil {
		return scope, m, "", err
	}
	if byIn == "" {
		byIn = fallback
	}
	by, err := ledger.ParseLevel(byIn)
	return scope, m, by, err
}

// ForecastIn is cost_forecast's input.
type ForecastIn struct {
	Scope string `json:"scope" jsonschema:"an account, group, or resource id, a catalog entity as blueprint:key, or program:<key>"`
	Month string `json:"month,omitempty" jsonschema:"YYYY-MM, current (the default), or last"`
	By    string `json:"by,omitempty" jsonschema:"service (the default), group, resource, or meter"`
	Limit int    `json:"limit,omitempty" jsonschema:"the most lines, largest forecast first; every line when zero"`
}

func (t *tools) forecast(ctx context.Context, _ *mcp.CallToolRequest, in ForecastIn) (*mcp.CallToolResult, ledger.Forecast, error) {
	scope, m, by, err := ParseMonth(t.a, in.Scope, in.Month, in.By, ledger.ByService)
	if err != nil {
		return nil, ledger.Forecast{}, err
	}
	f, err := t.a.Forecast(ctx, scope, m, by)
	if err != nil {
		return nil, ledger.Forecast{}, err
	}
	if in.Limit > 0 && len(f.Lines) > in.Limit {
		f.Lines = f.Lines[:in.Limit]
	}
	msg := fmt.Sprintf("%s %s: forecast %.2f %s (%.2f to %.2f), %.2f so far, %d days left.", f.Scope, f.Month, f.Forecast, f.Currency, f.Low, f.High, f.Actual, f.DaysLeft)
	if f.Budget != nil {
		msg += fmt.Sprintf(" Budget %.2f: the forecast is %.2f over it.", f.Budget.Amount, f.Budget.Forecast)
	}
	return text(msg), f, nil
}

// DiffIn is cost_diff's input.
type DiffIn struct {
	Scope  string `json:"scope" jsonschema:"an account, group, or resource id, a catalog entity as blueprint:key, or program:<key>"`
	Before string `json:"before,omitempty" jsonschema:"the earlier period: YYYY-MM, last, or YYYY-MM-DD..YYYY-MM-DD; the month before after when empty"`
	After  string `json:"after,omitempty" jsonschema:"the later period: YYYY-MM, current, last, or YYYY-MM-DD..YYYY-MM-DD; last month when empty"`
	By     string `json:"by,omitempty" jsonschema:"service, group, resource, or meter (the default)"`
	Cost   string `json:"cost,omitempty" jsonschema:"effective (amortized, the default) or billed"`
	Limit  int    `json:"limit,omitempty" jsonschema:"the most lines, largest change first; every line when zero"`
}

func (t *tools) diff(ctx context.Context, _ *mcp.CallToolRequest, in DiffIn) (*mcp.CallToolResult, ledger.Difference, error) {
	scope, before, after, by, basis, err := ParseDiff(t.a, in.Scope, in.Before, in.After, in.By, in.Cost)
	if err != nil {
		return nil, ledger.Difference{}, err
	}
	d, err := t.a.Diff(ctx, scope, before, after, by, basis)
	if err != nil {
		return nil, ledger.Difference{}, err
	}
	if in.Limit > 0 && len(d.Lines) > in.Limit {
		d.Lines = d.Lines[:in.Limit]
	}
	return text(fmt.Sprintf("%s %s to %s: %.2f to %.2f, change %.2f (price %.2f, quantity %.2f), %d lines.", d.Scope, d.Before, d.After, d.BeforeTotal, d.AfterTotal, d.Change, d.PriceEffect, d.QuantityEffect, len(d.Lines))), d, nil
}

// ParseDiff reads a difference's question: after defaults to last month,
// and before to the month before after.
func ParseDiff(a *ledger.Answers, scopeIn, beforeIn, afterIn, byIn, costIn string) (ledger.Scope, ledger.Period, ledger.Period, string, string, error) {
	var before, after ledger.Period
	scope, err := ledger.ParseScope(scopeIn)
	if err != nil {
		return scope, before, after, "", "", err
	}
	if after, err = period(a, afterIn, "last"); err != nil {
		return scope, before, after, "", "", err
	}
	if beforeIn == "" {
		before = ledger.MonthPeriod(ledger.MonthOf(after.From).Prev())
	} else if before, err = period(a, beforeIn, ""); err != nil {
		return scope, before, after, "", "", err
	}
	by, err := ledger.ParseLevel(byIn)
	if err != nil {
		return scope, before, after, "", "", err
	}
	basis, err := ledger.ParseBasis(costIn)
	return scope, before, after, by, basis, err
}

func period(a *ledger.Answers, s, fallback string) (ledger.Period, error) {
	if s == "" {
		s = fallback
	}
	if s == "current" || s == "last" || s == "previous" {
		m, err := a.MonthOrCurrent(s)
		return ledger.MonthPeriod(m), err
	}
	return ledger.ParsePeriod(s)
}

// ExplainLimit is how many moved lines an explanation carries unless it
// is asked for another number.
const ExplainLimit = 50

// ExplainIn is cost_explain's input.
type ExplainIn struct {
	Scope  string `json:"scope" jsonschema:"an account, group, or resource id, a catalog entity as blueprint:key, or program:<key>"`
	Before string `json:"before,omitempty" jsonschema:"the earlier period: YYYY-MM, last, or YYYY-MM-DD..YYYY-MM-DD; the month before after when empty"`
	After  string `json:"after,omitempty" jsonschema:"the later period: YYYY-MM, current, last, or YYYY-MM-DD..YYYY-MM-DD; last month when empty"`
	By     string `json:"by,omitempty" jsonschema:"service, group, resource, or meter (the default)"`
	Cost   string `json:"cost,omitempty" jsonschema:"effective (amortized, the default) or billed"`
	Limit  *int   `json:"limit,omitempty" jsonschema:"the most moved lines, largest change first; 50 when unset, every line when 0"`
}

func (t *tools) explain(ctx context.Context, _ *mcp.CallToolRequest, in ExplainIn) (*mcp.CallToolResult, explain.Explanation, error) {
	scope, before, after, by, basis, err := ParseDiff(t.a, in.Scope, in.Before, in.After, in.By, in.Cost)
	if err != nil {
		return nil, explain.Explanation{}, err
	}
	limit := ExplainLimit
	if in.Limit != nil {
		limit = *in.Limit
	}
	x, err := t.x.Explain(ctx, scope, before, after, by, basis, limit)
	if err != nil {
		return nil, explain.Explanation{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s to %s: change %.2f over %d moved lines.", x.Scope, x.Before, x.After, x.Change, len(x.Lines)+x.More)
	for _, s := range explain.States {
		fmt.Fprintf(&b, " %s %d.", s, x.States[s])
	}
	if !x.ChangesRead {
		b.WriteString(" Tally reads no change record, so no line is matched or unexplained.")
	}
	return text(b.String()), x, nil
}

// MonthsIn is cost_months's input.
type MonthsIn struct {
	Account string `json:"account,omitempty" jsonschema:"an account id, such as /subscriptions/<id>; every account when empty"`
}

// MonthsOut is cost_months's answer.
type MonthsOut struct {
	Months []Month `json:"months"`
}

// Month is one account's month as the ledger knows it.
type Month struct {
	ledger.MonthState
	Month string `json:"month"`
}

func (t *tools) months(ctx context.Context, _ *mcp.CallToolRequest, in MonthsIn) (*mcp.CallToolResult, MonthsOut, error) {
	out, err := Months(ctx, t.a, in.Account)
	if err != nil {
		return nil, MonthsOut{}, err
	}
	var b strings.Builder
	for _, m := range out.Months {
		fmt.Fprintf(&b, "%s %s final %v, %d rows\n", m.Account, m.Month, m.Final, m.Rows)
	}
	return text(b.String()), out, nil
}

// Months lists an account's months, or every account's.
func Months(ctx context.Context, a *ledger.Answers, account string) (MonthsOut, error) {
	if account != "" {
		s, err := ledger.ParseScope(account)
		if err != nil {
			return MonthsOut{}, err
		}
		account = s.ID
	}
	states, err := a.Store.Months(ctx, account)
	if err != nil {
		return MonthsOut{}, err
	}
	out := MonthsOut{Months: make([]Month, 0, len(states))}
	for _, s := range states {
		out.Months = append(out.Months, Month{MonthState: s, Month: s.Month.String()})
	}
	return out, nil
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}
