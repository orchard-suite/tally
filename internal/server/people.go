package server

import (
	"net/http"
	"strconv"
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

// AgentPeopleUses is GET /v1/agents/people/uses: the plugins, skills, and
// MCP servers each person's agents used on their machines.
type AgentPeopleUses struct {
	Days   int                 `json:"days"`
	People []agents.PersonUses `json:"people"`
}

// agentPeopleUses names people, so it answers only a gateway key reader.
func (s *Server) agentPeopleUses(w http.ResponseWriter, r *http.Request) {
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 90 {
			http.Error(w, "days is not a number from 1 to 90", http.StatusBadRequest)
			return
		}
		days = n
	}
	loc, _ := s.zone("")
	to := time.Now().Add(time.Minute)
	people, err := s.cfg.Agents.PeopleUses(r.Context(), to.AddDate(0, 0, -days), to, loc)
	if err != nil {
		s.log.ErrorContext(r.Context(), "agent people uses not read", "error", err)
		http.Error(w, "not read", http.StatusInternalServerError)
		return
	}
	writeJSON(w, AgentPeopleUses{Days: days, People: people})
}
