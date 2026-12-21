package server

import (
	"net/http"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
)

// AgentPeople is GET /v1/agents/people: each person's agent work in one
// month, as their machines reported it, by day in tally's zone.
type AgentPeople struct {
	Month  string               `json:"month"`
	People []agents.PersonMonth `json:"people"`
}

// agentPeople names people, so it answers only a gateway key reader: the
// reader that already sees each person's gateway keys.
func (s *Server) agentPeople(w http.ResponseWriter, r *http.Request) {
	loc, _ := s.zone("")
	month := r.URL.Query().Get("month")
	if month == "" {
		month = time.Now().In(loc).Format("2006-01")
	}
	start, err := time.ParseInLocation("2006-01", month, loc)
	if err != nil {
		http.Error(w, "month is not a year and month, such as 2026-10", http.StatusBadRequest)
		return
	}
	people, err := s.cfg.Agents.People(r.Context(), start, start.AddDate(0, 1, 0), loc)
	if err != nil {
		s.log.ErrorContext(r.Context(), "agent people not read", "month", month, "error", err)
		http.Error(w, "not read", http.StatusInternalServerError)
		return
	}
	writeJSON(w, AgentPeople{Month: month, People: people})
}
