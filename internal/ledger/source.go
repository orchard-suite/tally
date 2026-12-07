package ledger

import (
	"context"
	"time"
)

// Source is one cloud's adapter: it lists the accounts it reads and reads
// one account's month as rows. A source fails a read it cannot make whole,
// and never answers part of a month.
type Source interface {
	Provider() string
	Accounts(ctx context.Context) ([]Account, error)
	Read(ctx context.Context, account Account, m Month, now time.Time) (Read, error)
}
