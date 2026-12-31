package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/guard/guardtest"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/collect/gateway"
	"github.com/orchard-suite/tally/internal/collect/promapi"
	"github.com/orchard-suite/tally/internal/estate"
	"github.com/orchard-suite/tally/internal/ledger"
	"github.com/orchard-suite/tally/internal/pool"
)

// everyRoute is a server with every optional route on, and a machine named
// laptop whose token is "secret".
func everyRoute(t *testing.T) *Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	inst, err := collect.NewInstruments()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("secret"))
	t.Setenv("AGENTS_DB", filepath.Join(t.TempDir(), "agents.db"))
	t.Setenv("SHIP_TOKENS", "laptop="+hex.EncodeToString(sum[:]))
	ag, err := agents.FromEnv(log, inst)
	if err != nil {
		t.Fatal(err)
	}
	// The device door judges a device; it stands here as its refusal alone.
	devices := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no device", http.StatusUnauthorized) })
	s, err := New(Config{Role: "Viewer", DetailRole: "Detail", Agents: ag, Devices: devices, Ledger: &ledger.Answers{}}, estate.Sources{Gateway: func() *gateway.Snapshot { return nil }}, inst, http.NotFoundHandler(), log)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEveryPortIsShut(t *testing.T) {
	s := everyRoute(t)
	guardtest.Shut(t, s.Session())
	guardtest.Shut(t, s.API())
}

func TestATokenNeverWritesWhatADeviceReports(t *testing.T) {
	s := everyRoute(t)
	if _, err := s.cfg.Agents.Store().Enlist(context.Background(), "device-a", "laptop", "user@example.com", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		r := httptest.NewRequest(method, "/v1/usage", strings.NewReader(`{"works":[{"id":"w"}]}`))
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		s.API().ServeHTTP(w, r)
		if w.Code != http.StatusConflict {
			t.Errorf("%s: %d %s", method, w.Code, w.Body)
		}
	}
}

func TestWhoUsedAPoolIsTheDetailTiers(t *testing.T) {
	s := everyRoute(t)
	s.prom, s.poolsAt = &promapi.Client{}, time.Now()
	s.poolsData = []pool.Pool{{Provider: "claude", Consumers: []pool.Consumer{{Name: "demo-mac", Cost: 5}}}}
	for role, named := range map[string]bool{"Viewer": false, "Detail": true, "Viewer,Detail": true} {
		r := httptest.NewRequest(http.MethodGet, "/v1/pools", nil)
		r.Header.Set("X-Forwarded-Email", "user@example.com")
		r.Header.Set("X-Forwarded-Groups", role)
		w := httptest.NewRecorder()
		s.Session().ServeHTTP(w, r)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "demo-mac") != named {
			t.Errorf("%s: %d %s", role, w.Code, w.Body)
		}
	}
	if len(s.poolsData[0].Consumers) != 1 {
		t.Error("the pools kept for the next reader lost who used them")
	}
}
