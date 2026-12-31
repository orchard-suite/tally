// Package tender is Tally's side of Tender, the suite's device agent: the
// two calls a device makes to the tally reader's address, behind
// platformkit's device door. A device asks what Tally took last, then
// posts the next part of its agent work; every record in a part is an
// upsert, so a part sent twice is stored once.
package tender

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/orchard-suite/platformkit/v3/device"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/reader"
)

// Path is the address Tender reaches the tally reader at.
const Path = "/tender/v1/readers/" + reader.Name

// MaxBody is the largest report Tally takes: the device door reads no
// more.
const MaxBody = device.MaxBody

// Behind is how often a device is asked to report while parts of its
// history still wait on it.
const Behind = time.Minute

// Options are what the routes need.
type Options struct {
	Store *agents.Store
	// Every is how often a device that is caught up is asked to report.
	Every time.Duration
	// Owner is who the estate says a machine belongs to, or empty. That
	// person's device takes over what the machine posted with a token.
	Owner func(machine string) string
	// Seen is told each report's outcome.
	Seen func(ctx context.Context, outcome string)
	Log  *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Handler answers the ask and takes the post. It expects the device door
// in front of it: a request with no device in its context is refused.
func Handler(o Options) http.Handler {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Seen == nil {
		o.Seen = func(context.Context, string) {}
	}
	if o.Owner == nil {
		o.Owner = func(string) string { return "" }
	}
	if o.Every <= 0 {
		o.Every = 15 * time.Minute
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dev, ok := device.From(r.Context())
		if !ok {
			http.Error(w, "A device signs its request with its certificate's key.", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			ask(w, r, dev, o)
		case http.MethodPost:
			take(w, r, dev, o)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

// answer is what a device's ask gets.
type answer struct {
	Accept  bool        `json:"accept"`
	Version int         `json:"version"`
	Every   string      `json:"every"`
	Look    reader.Look `json:"look"`
}

func ask(w http.ResponseWriter, r *http.Request, dev device.Device, o Options) {
	d, _, err := o.Store.Device(r.Context(), dev.ID, dev.Person)
	if err != nil {
		o.Log.ErrorContext(r.Context(), "device not read", "component", "tender", "device", dev.ID, "error", err.Error())
		http.Error(w, "not read", http.StatusInternalServerError)
		return
	}
	every := o.Every
	if d.Behind > 0 {
		every = Behind
	}
	writeJSON(w, answer{Accept: true, Version: reader.Version, Every: every.String(), Look: reader.Look{Took: d.Took}})
}

// envelope is what Tender posts around a reader's report.
type envelope struct {
	Reader  string          `json:"reader"`
	Version int             `json:"version"`
	At      time.Time       `json:"at"`
	Report  json.RawMessage `json:"report"`
}

func take(w http.ResponseWriter, r *http.Request, dev device.Device, o Options) {
	ctx := r.Context()
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	if err != nil || len(body) > MaxBody {
		refuse(w, r, o, dev, http.StatusRequestEntityTooLarge, fmt.Sprintf("A report is at most %d bytes.", MaxBody), err)
		return
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		refuse(w, r, o, dev, http.StatusBadRequest, "The body is not a report envelope.", err)
		return
	}
	if env.Reader != reader.Name {
		refuse(w, r, o, dev, http.StatusBadRequest, "This address takes the tally reader's reports.", fmt.Errorf("reader %q", env.Reader))
		return
	}
	if !slices.Contains(reader.Versions, env.Version) {
		o.Seen(ctx, "version")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]int{"version": reader.Version})
		return
	}
	var rep reader.Report
	dec := json.NewDecoder(bytes.NewReader(env.Report))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		refuse(w, r, o, dev, http.StatusBadRequest, "The report is not the tally reader's.", err)
		return
	}
	// A report with no part says the machine is caught up and read nothing
	// new; a part is one batch the store takes whole.
	if rep.Part != "" {
		if err := rep.Batch.Validate(); err != nil {
			refuse(w, r, o, dev, http.StatusBadRequest, "The report's batch is not one the store takes.", err)
			return
		}
	}
	now := o.Now()
	d, known, err := o.Store.Device(ctx, dev.ID, dev.Person)
	if err == nil && !known {
		host := rep.Host
		if host == "" {
			host = dev.Name
		}
		d, err = o.Store.Enlist(ctx, dev.ID, host, dev.Person, o.Owner(strings.ToLower(host)), now)
		if err == nil && d.Machine != strings.ToLower(host) {
			o.Log.WarnContext(ctx, "device.name_held", "component", "tender", "device", dev.ID, "host", host, "machine", d.Machine,
				"note", "work is already kept under this host name; name its person in MACHINE_OWNERS before their device first reports to join the two")
		}
	}
	if err == nil && rep.Part != "" {
		err = o.Store.Apply(ctx, d.Machine, rep.Batch, now)
	}
	if err == nil {
		err = o.Store.Took(ctx, dev.ID, dev.Person, rep.Part, rep.Behind, now)
	}
	if err != nil {
		o.Seen(ctx, "failed")
		o.Log.ErrorContext(ctx, "report.failed", "component", "tender", "device", dev.ID, "error", err.Error())
		http.Error(w, "not stored", http.StatusInternalServerError)
		return
	}
	o.Seen(ctx, "kept")
	o.Log.InfoContext(ctx, "report.kept", "component", "tender", "device", dev.ID, "machine", d.Machine, "part", rep.Part, "behind", rep.Behind,
		"works", len(rep.Works), "conversations", len(rep.Conversations), "buckets", len(rep.Buckets), "certificate_expires", dev.NotAfter.UTC().Format(time.RFC3339))
	w.WriteHeader(http.StatusNoContent)
}

func refuse(w http.ResponseWriter, r *http.Request, o Options, dev device.Device, status int, msg string, err error) {
	o.Seen(r.Context(), "invalid")
	attrs := []any{"component", "tender", "device", dev.ID, "reason", msg}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	o.Log.WarnContext(r.Context(), "report.refused", attrs...)
	http.Error(w, msg, status)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}
