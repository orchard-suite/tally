package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
)

// RecordCost is a run's cost as a Vantage run record holds it.
type RecordCost struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
	Tokens   int64   `json:"tokens"`
	// Seconds is how long the run worked, from the time asked; a Vantage run
	// record holds it as the run's time. Left out when tally did not say.
	Seconds *int64 `json:"seconds,omitempty"`
}

// CostConfig is where `tally ship cost` asks: the tally this machine posts
// to and the machine's token. TALLY_URL and TALLY_TOKEN or TALLY_TOKEN_FILE
// win; without them it reads the files `make install-ship` writes,
// ship-url and ship-token in ~/.config/tally, since an agent's bridge runs
// it with none of the shipper's settings.
func CostConfig() (url, token string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	dir := filepath.Join(home, ".config", "tally")
	url = os.Getenv("TALLY_URL")
	if url == "" {
		url, err = readTrim(filepath.Join(dir, "ship-url"))
		if err != nil {
			return "", "", fmt.Errorf("set TALLY_URL or write it to ~/.config/tally/ship-url: %w", err)
		}
	}
	token = os.Getenv("TALLY_TOKEN")
	if token == "" {
		f := os.Getenv("TALLY_TOKEN_FILE")
		if f == "" {
			f = filepath.Join(dir, "ship-token")
		}
		if token, err = readTrim(f); err != nil {
			return "", "", fmt.Errorf("the machine's token: %w", err)
		}
	}
	if url == "" || token == "" {
		return "", "", errors.New("the tally URL or the machine's token is empty")
	}
	return strings.TrimRight(url, "/"), token, nil
}

func readTrim(path string) (string, error) {
	b, err := os.ReadFile(path)
	return strings.TrimSpace(string(b)), err
}

// Cost asks tally what run cost of what this machine posted, and how long
// it worked from since (empty for all of it), and answers it as a run record
// holds them.
func Cost(ctx context.Context, base, token, run, since string) (RecordCost, error) {
	if !agents.ValidRun(run) {
		return RecordCost{}, fmt.Errorf("%q is not a run id", run)
	}
	q := ""
	if since != "" {
		if _, err := time.Parse(time.RFC3339, since); err != nil {
			return RecordCost{}, fmt.Errorf("%q is not an RFC 3339 time", since)
		}
		q = "?since=" + url.QueryEscape(since)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/runs/"+url.PathEscape(run)+q, nil)
	if err != nil {
		return RecordCost{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return RecordCost{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return RecordCost{}, fmt.Errorf("tally answered %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	// busy_seconds is read on its own, so a tally that does not say it is told apart from no work.
	var c struct {
		agents.RunCost
		Busy *int64 `json:"busy_seconds"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c); err != nil {
		return RecordCost{}, err
	}
	return RecordCost{Amount: c.Amount, Currency: c.Currency, Tokens: c.Tokens, Seconds: c.Busy}, nil
}
