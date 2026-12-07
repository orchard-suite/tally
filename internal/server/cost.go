package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/orchard-suite/tally/internal/costmcp"
	"github.com/orchard-suite/tally/internal/ledger"
)

// ParseCostTokens reads COST_TOKENS: name=hex sha256 of a cost token,
// comma separated, one for each reader, such as a budget agent. A cost
// token reads the cost ledger on the API port and nothing else. Cost
// names no person, so every token reads every scope.
func ParseCostTokens(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		name, hash, ok := strings.Cut(part, "=")
		hash = strings.ToLower(strings.TrimSpace(hash))
		if b, err := hex.DecodeString(hash); !ok || strings.TrimSpace(name) == "" || err != nil || len(b) != sha256.Size {
			return nil, fmt.Errorf("COST_TOKENS: want name=<sha256 hex>, got an entry for %q", name)
		}
		out[hash] = strings.TrimSpace(name)
	}
	return out, nil
}

// costReader lets in a request that carries a cost token, and names its
// reader in the log either way.
func (s *Server) costReader(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
		reader := s.cfg.CostTokens[hex.EncodeToString(sum[:])]
		if token == "" || reader == "" {
			s.log.WarnContext(r.Context(), "cost read refused", "path", r.URL.Path, "reason", "no token or an unknown token")
			http.Error(w, "unknown token", http.StatusUnauthorized)
			return
		}
		s.log.InfoContext(r.Context(), "cost read let in", "path", r.URL.Path, "reader", reader)
		next(w, r)
	}
}

func (s *Server) costMCP() http.Handler {
	h := costmcp.Handler(s.cfg.Ledger, s.cfg.Explain, s.cfg.Version)
	return s.costReader(h.ServeHTTP)
}

// costError answers a ledger error: a question it cannot read is the
// asker's, a scope it holds nothing for is not found, and the rest are
// its own.
func (s *Server) costError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ledger.ErrUnknownScope) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.log.ErrorContext(r.Context(), "cost answer failed", "path", r.URL.Path, "error", err)
	http.Error(w, "cost answer failed", http.StatusInternalServerError)
}

func (s *Server) ledgerOff(w http.ResponseWriter) bool {
	if s.cfg.Ledger == nil {
		http.Error(w, "the cost ledger is off", http.StatusNotFound)
		return true
	}
	return false
}

// costDays is GET /v1/cost/days?scope=&month=&by=: a scope's cost each
// day of a month.
func (s *Server) costDays(w http.ResponseWriter, r *http.Request) {
	if s.ledgerOff(w) {
		return
	}
	q := r.URL.Query()
	scope, m, by, err := costmcp.ParseMonth(s.cfg.Ledger, q.Get("scope"), q.Get("month"), q.Get("by"), ledger.ByMeter)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, err := s.cfg.Ledger.Days(r.Context(), scope, m, by)
	if err != nil {
		s.costError(w, r, err)
		return
	}
	writeJSON(w, out)
}

// costForecast is GET /v1/cost/forecast?scope=&month=&by=: a scope's
// month-end forecast, beside the budget the catalog holds on it.
func (s *Server) costForecast(w http.ResponseWriter, r *http.Request) {
	if s.ledgerOff(w) {
		return
	}
	q := r.URL.Query()
	scope, m, by, err := costmcp.ParseMonth(s.cfg.Ledger, q.Get("scope"), q.Get("month"), q.Get("by"), ledger.ByService)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, err := s.cfg.Ledger.Forecast(r.Context(), scope, m, by)
	if err != nil {
		s.costError(w, r, err)
		return
	}
	writeJSON(w, out)
}

// costDiff is GET /v1/cost/diff?scope=&before=&after=&by=&cost=: what
// moved between two periods of a scope.
func (s *Server) costDiff(w http.ResponseWriter, r *http.Request) {
	if s.ledgerOff(w) {
		return
	}
	q := r.URL.Query()
	scope, before, after, by, basis, err := costmcp.ParseDiff(s.cfg.Ledger, q.Get("scope"), q.Get("before"), q.Get("after"), q.Get("by"), q.Get("cost"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d, err := s.cfg.Ledger.Diff(r.Context(), scope, before, after, by, basis)
	if err != nil {
		s.costError(w, r, err)
		return
	}
	writeJSON(w, d)
}

// costExplain is GET /v1/cost/explain?scope=&before=&after=&by=&cost=&limit=:
// what moved between two periods of a scope, and why each moved line
// moved.
func (s *Server) costExplain(w http.ResponseWriter, r *http.Request) {
	if s.ledgerOff(w) {
		return
	}
	q := r.URL.Query()
	scope, before, after, by, basis, err := costmcp.ParseDiff(s.cfg.Ledger, q.Get("scope"), q.Get("before"), q.Get("after"), q.Get("by"), q.Get("cost"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	limit := costmcp.ExplainLimit
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 0 {
			http.Error(w, "limit must be a whole number, 0 for every line", http.StatusBadRequest)
			return
		}
	}
	out, err := s.cfg.Explain.Explain(r.Context(), scope, before, after, by, basis, limit)
	if err != nil {
		s.costError(w, r, err)
		return
	}
	writeJSON(w, out)
}

// costMonths is GET /v1/cost/months?account=: which months are final.
func (s *Server) costMonths(w http.ResponseWriter, r *http.Request) {
	if s.ledgerOff(w) {
		return
	}
	out, err := costmcp.Months(r.Context(), s.cfg.Ledger, r.URL.Query().Get("account"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, out)
}
