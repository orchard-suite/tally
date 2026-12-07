package explain

import (
	"context"
	"log/slog"
	"os"

	"github.com/orchard-suite/platformkit/v3/annals"

	"github.com/orchard-suite/tally/internal/collect"
	"github.com/orchard-suite/tally/internal/ledger"
)

// Upstream is the name Annals's reads are counted under.
const Upstream = "annals"

// Annals is the change record as Annals keeps it, read with a reader
// token, so a person is a ref and never a name.
type Annals struct {
	Client *annals.Client
	Inst   *collect.Instruments
}

// AnnalsFromEnv reads ANNALS_URL and ANNALS_TOKEN, or nil when either is
// unset.
func AnnalsFromEnv(log *slog.Logger, inst *collect.Instruments) *Annals {
	base, token := os.Getenv("ANNALS_URL"), os.Getenv("ANNALS_TOKEN")
	if base == "" || token == "" {
		log.Info("change record off", "reason", "ANNALS_URL and ANNALS_TOKEN are not both set")
		return nil
	}
	return &Annals{Client: annals.New(base, token, collect.Service), Inst: inst}
}

// Changes reads every record that names any of the things over a period,
// a thousand things a read, each page counted.
func (a *Annals) Changes(ctx context.Context, things []string, p ledger.Period) ([]annals.Event, error) {
	var out []annals.Event
	for start := 0; start < len(things); start += 1000 {
		q := annals.Query{Things: things[start:min(start+1000, len(things))], Since: p.From, Until: p.To, Limit: 500}
		for {
			page, err := a.Client.Events(ctx, q)
			if err != nil {
				a.Inst.Upstream(ctx, Upstream, "failed")
				return nil, err
			}
			a.Inst.Upstream(ctx, Upstream, "ok")
			out = append(out, page.Events...)
			if page.Next == "" {
				break
			}
			q.Cursor = page.Next
		}
	}
	return out, nil
}
