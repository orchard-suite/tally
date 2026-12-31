package tender

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/orchard-suite/platformkit/v3/device"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/orchard-suite/tally/internal/agents"
	"github.com/orchard-suite/tally/internal/collect"
)

// FromEnv is the tally reader's address behind the device door, or nil
// when DEVICE_CA_FILE is not set. PUBLIC_URL is the origin devices reach
// Tally at, which each assertion names; DEVICE_ID_FROM and
// DEVICE_PERSON_FROM say where the certificate names the device and the
// person (platformkit's device package); TENDER_EVERY_MINUTES is how
// often a caught-up device reports, 15 by default. owner is who a machine
// belongs to, or empty.
func FromEnv(store *agents.Store, owner func(machine string) string, log *slog.Logger) (http.Handler, error) {
	ca := os.Getenv("DEVICE_CA_FILE")
	if ca == "" {
		log.Info("tender.off", "component", "tender", "reason", "DEVICE_CA_FILE is not set, so no machine can report")
		return nil, nil
	}
	if store == nil {
		return nil, errors.New("DEVICE_CA_FILE: devices report agent work, which needs AGENTS_DB")
	}
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, fmt.Errorf("DEVICE_CA_FILE: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("DEVICE_CA_FILE: holds no PEM certificate")
	}
	audience := strings.TrimSuffix(os.Getenv("PUBLIC_URL"), "/")
	if audience == "" {
		return nil, errors.New("DEVICE_CA_FILE: the device door checks each post's audience against PUBLIC_URL; set it too")
	}
	door, err := device.New(device.Config{Audience: audience, Roots: roots, DeviceFrom: os.Getenv("DEVICE_ID_FROM"), PersonFrom: os.Getenv("DEVICE_PERSON_FROM")}, log)
	if err != nil {
		return nil, fmt.Errorf("device door: %w", err)
	}
	every := 15 * time.Minute
	if v := os.Getenv("TENDER_EVERY_MINUTES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("TENDER_EVERY_MINUTES %q: want a number of minutes, 1 or more", v)
		}
		every = time.Duration(n) * time.Minute
	}
	reports, err := collect.Meter().Int64Counter("tally.tender.reports", metric.WithDescription("Devices' agent-work reports through Tender, by outcome: kept, invalid, version, or failed."))
	if err != nil {
		return nil, err
	}
	seen := func(ctx context.Context, outcome string) {
		reports.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	log.Info("tender.on", "component", "tender", "audience", audience, "every", every.String())
	return door.Wrap(Handler(Options{Store: store, Every: every, Owner: owner, Seen: seen, Log: log})), nil
}
