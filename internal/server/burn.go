package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/burn"
	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/promapi"
)

const (
	// burnOver is how far back the burn rates are fitted.
	burnOver = 28 * 24 * time.Hour
	// burnStep is the span the readings and the tokens are lined up in.
	burnStep = 15 * time.Minute
	// burnFor is how long one fit is reused.
	burnFor = 15 * time.Minute
)

// The Prometheus questions a fit asks. Each account's id comes from the
// subscriptions collector, and Claude Code's tokens carry the same id, so a
// token counts only against the account that spent it. A reading is pushed
// about every quarter hour, so each step takes the last one within two.
const (
	burnIDs    = `max by (account, account_id) (last_over_time(llm_account_info{provider="claude"}[28d]))`
	burnUsed   = `max by (account, plan, window, scope) (last_over_time(llm_quota_used_percent{provider="claude"}[30m]))`
	burnResets = `max by (account, plan, window, scope) (last_over_time(llm_quota_resets_at_seconds{provider="claude"}[30m]))`
	burnTokens = `sum by (user_account_uuid, model, type) (increase(claude_code_token_usage_tokens_total{user_account_uuid!=""}[15m]))`
	burnMix    = `sum by (model, type) (increase(claude_code_token_usage_tokens_total[7d]))`
)

// burnFit is one fit of the burn rates, with what an answer needs beside
// them.
type burnFit struct {
	rates    []burn.Rate
	mix      []promapi.Sample
	share    float64
	unpriced []string
}

var errBurnOff = errors.New("burn needs Prometheus and the agents collector")

// readBurn fits the burn rates, reusing a fit for burnFor.
func (s *Server) readBurn(ctx context.Context) (burnFit, error) {
	if s.prom == nil || s.cfg.Agents == nil {
		return burnFit{}, errBurnOff
	}
	s.burnMu.Lock()
	defer s.burnMu.Unlock()
	if time.Since(s.burnAt) < burnFor && s.burnData.rates != nil {
		return s.burnData, nil
	}
	f, err := s.fitBurn(ctx)
	if err != nil {
		s.inst.Upstream(ctx, "prometheus", collect.Failed)
		return burnFit{}, err
	}
	s.inst.Upstream(ctx, "prometheus", collect.OK)
	s.burnAt, s.burnData = time.Now(), f
	return f, nil
}

func (s *Server) fitBurn(ctx context.Context) (burnFit, error) {
	to := time.Now().Truncate(burnStep)
	from := to.Add(-burnOver)
	idSamples, err := s.prom.Query(ctx, burnIDs)
	if err != nil {
		return burnFit{}, fmt.Errorf("account ids: %w", err)
	}
	ids := map[string]string{}
	for _, x := range idSamples {
		if id := x.Labels["account_id"]; id != "" {
			ids[id] = strings.ToLower(x.Labels["account"])
		}
	}
	used, err := s.prom.QueryRange(ctx, burnUsed, from, to, burnStep)
	if err != nil {
		return burnFit{}, fmt.Errorf("limit readings: %w", err)
	}
	resets, err := s.prom.QueryRange(ctx, burnResets, from, to, burnStep)
	if err != nil {
		return burnFit{}, fmt.Errorf("limit resets: %w", err)
	}
	tokens, err := s.prom.QueryRange(ctx, burnTokens, from, to, burnStep)
	if err != nil {
		return burnFit{}, fmt.Errorf("tokens: %w", err)
	}
	mix, err := s.prom.Query(ctx, burnMix)
	if err != nil {
		return burnFit{}, fmt.Errorf("token mix: %w", err)
	}
	// With no cache writes to go by, every write is priced as kept for an
	// hour, the dearer of the two.
	share, ok, err := s.cfg.Agents.Store().HourShare(ctx, from, to)
	if err != nil {
		return burnFit{}, fmt.Errorf("cache write share: %w", err)
	}
	if !ok {
		share = 1
	}
	spent, unpriced := burn.Priced(tokens, ids, s.cfg.Agents.Prices(), share)
	known := map[string]bool{}
	for _, a := range ids {
		known[a] = true
	}
	limitKey := func(l map[string]string) string {
		return strings.Join([]string{strings.ToLower(l["account"]), l["plan"], l["window"], l["scope"]}, "\x00")
	}
	resetsBy := map[string][]promapi.Point{}
	for _, r := range resets {
		resetsBy[limitKey(r.Labels)] = r.Points
	}
	var limits []burn.Limit
	for _, u := range used {
		account := strings.ToLower(u.Labels["account"])
		if !known[account] {
			continue
		}
		limits = append(limits, burn.Limit{
			Account: account, Plan: u.Labels["plan"], Window: u.Labels["window"], Scope: u.Labels["scope"],
			Used: u.Points, Resets: resetsBy[limitKey(u.Labels)],
		})
	}
	// A token point covers the step before it, so the fit starts one step
	// before the first token known by account.
	since := to
	for _, x := range spent {
		if x.At.Before(since) {
			since = x.At
		}
	}
	rates := burn.Fit(limits, spent, since.Add(-burnStep))
	if rates == nil {
		rates = []burn.Rate{}
	}
	if unpriced == nil {
		unpriced = []string{}
	}
	return burnFit{rates: rates, mix: mix, share: share, unpriced: unpriced}, nil
}

// burnAsk is what an asker gave: a model and its tokens, or a run.
type burnAsk struct {
	model  string
	tokens burn.Tokens
	total  float64
	split  bool
	run    string
	runs   float64
}

// parseBurn reads a burn question from its query.
func parseBurn(r *http.Request) (burnAsk, error) {
	q := r.URL.Query()
	a := burnAsk{model: strings.TrimSpace(q.Get("model")), run: q.Get("run"), runs: 1}
	num := func(name string) (float64, error) {
		v := q.Get(name)
		if v == "" {
			return 0, nil
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%s is not a count", name)
		}
		return n, nil
	}
	var err error
	if v := q.Get("runs"); v != "" {
		if a.runs, err = strconv.ParseFloat(v, 64); err != nil || a.runs <= 0 {
			return burnAsk{}, errors.New("runs is not a positive number")
		}
	}
	for name, dst := range map[string]*float64{"input": &a.tokens.Input, "output": &a.tokens.Output, "cache_read": &a.tokens.CacheRead, "cache_write": &a.tokens.CacheWrite} {
		if *dst, err = num(name); err != nil {
			return burnAsk{}, err
		}
	}
	if a.total, err = num("tokens"); err != nil {
		return burnAsk{}, err
	}
	a.split = a.tokens.Total() > 0
	switch {
	case a.run != "":
		if !agents.ValidRun(a.run) {
			return burnAsk{}, errors.New("run is not a run id")
		}
		if a.model != "" || a.split || a.total > 0 {
			return burnAsk{}, errors.New("give a run or a model and its tokens, not both")
		}
	case a.model == "":
		return burnAsk{}, errors.New("give a model and its tokens, or a run")
	case a.split && a.total > 0:
		return burnAsk{}, errors.New("give the tokens by kind or as a total, not both")
	case !a.split && a.total <= 0:
		return burnAsk{}, errors.New("give the tokens, by kind or as a total")
	}
	return a, nil
}

// answerBurn works out the answer to a; machine is the asker's machine, or
// empty for a person, who cannot name a run.
func (s *Server) answerBurn(ctx context.Context, a burnAsk, machine string) (burn.Answer, int, error) {
	f, err := s.readBurn(ctx)
	if errors.Is(err, errBurnOff) {
		return burn.Answer{}, http.StatusNotFound, err
	}
	if err != nil {
		return burn.Answer{}, http.StatusBadGateway, err
	}
	now := time.Now()
	prices := s.cfg.Agents.Prices()
	ans := burn.Answer{Runs: a.runs, Currency: agents.Currency, HourShare: f.share, Unpriced: f.unpriced}
	switch {
	case a.run != "":
		if machine == "" {
			return burn.Answer{}, http.StatusBadRequest, errors.New("a run is asked of /v1/machine/burn, with the machine's token")
		}
		rows, err := s.cfg.Agents.Store().RunRows(ctx, machine, a.run)
		if err != nil {
			return burn.Answer{}, http.StatusInternalServerError, err
		}
		by := map[string]agents.Tokens{}
		var order []string
		for _, row := range rows {
			if agents.RunOf(row.Conversation) != a.run {
				continue
			}
			m := agents.Model(row.Model)
			if _, ok := by[m]; !ok {
				order = append(order, m)
			}
			t := by[m]
			t.Add(row.Tokens)
			by[m] = t
		}
		if len(order) == 0 {
			return burn.Answer{}, http.StatusNotFound, errors.New("this machine posted no conversation of that run")
		}
		ans.Mix = burn.MixRun
		for _, m := range order {
			t := by[m]
			model := burn.Model{Model: m, Tokens: burn.Tokens{
				Input: float64(t.Input), Output: float64(t.Output), CacheRead: float64(t.CacheRead), CacheWrite: float64(t.CacheWrite5m + t.CacheWrite1h),
			}}
			if rate, ok := prices.Rate(m, now); ok {
				model.ListPrice = rate.Cost(t)
			}
			ans.Models = append(ans.Models, model)
		}
	default:
		rate, ok := prices.Rate(a.model, now)
		if !ok {
			return burn.Answer{}, http.StatusBadRequest, fmt.Errorf("tally has no price for %s", a.model)
		}
		tokens := a.tokens
		ans.Mix = burn.MixGiven
		if !a.split {
			mix, ok := burn.Mix(f.mix, a.model)
			if !ok {
				return burn.Answer{}, http.StatusBadRequest, fmt.Errorf("the estate ran no %s this week, so give its tokens by kind", a.model)
			}
			tokens, ans.Mix = mix.Scale(a.total), burn.MixEstate
		}
		ans.Models = []burn.Model{{Model: agents.Model(a.model), Tokens: tokens, ListPrice: burn.Price(rate, tokens, f.share)}}
	}
	for _, m := range ans.Models {
		ans.ListPrice += m.ListPrice * a.runs
	}
	ans.Limits = burn.Estimate(f.rates, ans.Models, a.runs)
	return ans, http.StatusOK, nil
}

// burnPerson is GET /v1/burn on the session port: what a job of a model and
// its tokens takes of each Claude limit window, for a person. A person
// cannot name a run.
func (s *Server) burnPerson(w http.ResponseWriter, r *http.Request) {
	s.serveBurn(w, r, "")
}

// burnMachine is GET /v1/machine/burn on the API port, for a machine that
// shows its shipping token; it can also name one of the machine's runs.
func (s *Server) burnMachine(w http.ResponseWriter, r *http.Request) {
	machine := s.cfg.Agents.Machine(r)
	if machine == "" {
		s.log.WarnContext(r.Context(), "burn refused", "reason", "no token or an unknown token")
		http.Error(w, "unknown token", http.StatusUnauthorized)
		return
	}
	s.log.InfoContext(r.Context(), "burn let in", "machine", machine)
	s.serveBurn(w, r, machine)
}

func (s *Server) serveBurn(w http.ResponseWriter, r *http.Request, machine string) {
	ctx := r.Context()
	a, err := parseBurn(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ans, code, err := s.answerBurn(ctx, a, machine)
	if err != nil {
		s.log.WarnContext(ctx, "burn not answered", "machine", machine, "code", code, "error", err)
		http.Error(w, err.Error(), code)
		return
	}
	s.log.InfoContext(ctx, "burn answered", "machine", machine, "mix", ans.Mix, "runs", ans.Runs, "list_price", ans.ListPrice, "limits", len(ans.Limits))
	writeJSON(w, ans)
}
