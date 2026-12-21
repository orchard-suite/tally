package tender

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/orchard-suite/platformkit/v3/device"
	"github.com/orchard-suite/platformkit/v3/device/devicetest"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/reader"
	"github.com/orchard-suite/tally/usage"
)

func TestADeviceKeepsItsHostsHistoryAndTheAnswerNamesThePartTaken(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := agents.OpenStore(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ca := devicetest.New(t)
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	door, err := device.New(device.Config{Audience: srv.URL, Roots: ca.Roots, HTTP: ca.Server.Client()}, log)
	if err != nil {
		t.Fatal(err)
	}
	h = door.Wrap(Handler(Options{Store: store, Every: time.Hour, Log: log}))

	call := func(dev devicetest.Issued, method string, body []byte) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+Path, bytes.NewReader(body))
		if err := devicetest.Sign(req, dev.Key, dev.Chain, srv.URL); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	post := func(dev devicetest.Issued, rep reader.Report) {
		t.Helper()
		raw, _ := json.Marshal(rep)
		env, _ := json.Marshal(map[string]any{"reader": reader.Name, "version": reader.Version, "at": time.Now().UTC(), "report": json.RawMessage(raw)})
		if status, b := call(dev, http.MethodPost, env); status != http.StatusNoContent {
			t.Fatalf("post: %d %s", status, b)
		}
	}
	minute := time.Date(2026, 12, 1, 15, 4, 0, 0, time.UTC)
	batch := usage.Batch{Buckets: []usage.Bucket{{Conversation: "claude:one", Model: "claude-opus-5-5", Minute: minute, Tokens: usage.Tokens{Requests: 1, Output: 10}}}}

	// A machine that posted with a token as demo-mac keeps that name, though it says its host in capitals, as Windows does.
	if err := store.Apply(context.Background(), "demo-mac", batch, minute); err != nil {
		t.Fatal(err)
	}
	laptop := ca.Issue(t, devicetest.Leaf{CN: "device-aaaaaaaaaaaa", Email: "user@example.com"})
	post(laptop, reader.Report{Host: "DEMO-MAC", Part: "p1", Behind: 2, Batch: batch})
	status, b := call(laptop, http.MethodGet, nil)
	var ans answer
	if err := json.Unmarshal(b, &ans); status != http.StatusOK || err != nil {
		t.Fatalf("ask: %d %s", status, b)
	}
	if ans.Look.Took != "p1" || ans.Every != Behind.String() {
		t.Fatalf("the answer names the part taken, and asks again soon while parts wait: %+v", ans)
	}

	// Another device that says the same host name is a machine of its own.
	other := ca.Issue(t, devicetest.Leaf{CN: "device-bbbbbbbbbbbb", Email: "other@example.com"})
	post(other, reader.Report{Host: "demo-mac", Part: "q1", Batch: batch})

	rows, err := store.Rows(context.Background(), minute, minute.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	machines := map[string]int64{}
	for _, r := range rows {
		machines[r.Machine] += r.Output
	}
	if len(machines) != 2 || machines["demo-mac"] != 10 || machines["demo-mac-device-b"] != 10 {
		t.Fatalf("a minute sent again is stored once, and a second device is not the first: %v", machines)
	}
	people, err := store.People(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if people["demo-mac"] != "user@example.com" || people["demo-mac-device-b"] != "other@example.com" {
		t.Fatalf("each machine's person is its certificate's: %v", people)
	}
}
