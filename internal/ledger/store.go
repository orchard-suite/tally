package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Store is the ledger in Postgres (ORC-3002). Every copy of Tally opens
// the same database; only the copy that holds the lead reads providers
// and sends events.
type Store struct {
	db   *sql.DB
	lead *sql.Conn
}

// Options say where the database is and how Tally signs in to it.
type Options struct {
	// URL is a Postgres connection URL.
	URL string
	// Password, when set, gives the password for each new connection: a
	// workload identity's token.
	Password func(context.Context) (string, error)
}

// Open connects and brings the schema up to date; copies that start
// together migrate one at a time.
func Open(ctx context.Context, o Options) (*Store, error) {
	cfg, err := pgx.ParseConfig(o.URL)
	if err != nil {
		return nil, fmt.Errorf("database url: %w", err)
	}
	var opts []stdlib.OptionOpenDB
	if o.Password != nil {
		opts = append(opts, stdlib.OptionBeforeConnect(func(ctx context.Context, c *pgx.ConnConfig) error {
			p, err := o.Password(ctx)
			if err != nil {
				return fmt.Errorf("database password: %w", err)
			}
			c.Password = p
			return nil
		}))
	}
	db := stdlib.OpenDB(*cfg, opts...)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.lead != nil {
		s.lead.Close()
	}
	return s.db.Close()
}

// migrations run in order, once each. A shipped migration is never
// edited; add the next one.
var migrations = []string{
	`CREATE TABLE cost_rows (
  provider TEXT NOT NULL,
  billing_account_id TEXT NOT NULL,
  sub_account_id TEXT NOT NULL,
  sub_account_name TEXT NOT NULL,
  charge_period_start DATE NOT NULL,
  x_group_id TEXT NOT NULL,
  resource_id TEXT NOT NULL,
  resource_name TEXT NOT NULL,
  service_name TEXT NOT NULL,
  service_category TEXT NOT NULL,
  sku_id TEXT NOT NULL,
  sku_meter TEXT NOT NULL,
  charge_category TEXT NOT NULL,
  charge_frequency TEXT NOT NULL,
  commitment_discount_id TEXT NOT NULL,
  commitment_discount_type TEXT NOT NULL,
  pricing_unit TEXT NOT NULL,
  consumed_quantity DOUBLE PRECISION NOT NULL,
  billed_cost DOUBLE PRECISION NOT NULL,
  effective_cost DOUBLE PRECISION NOT NULL,
  contracted_unit_price DOUBLE PRECISION NOT NULL,
  list_unit_price DOUBLE PRECISION NOT NULL,
  billing_currency TEXT NOT NULL,
  region_id TEXT NOT NULL,
  x_entity TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (provider, sub_account_id, charge_period_start, resource_id, service_name, sku_id, sku_meter, charge_category, commitment_discount_id, pricing_unit, billing_currency)
);
CREATE INDEX cost_rows_group ON cost_rows (x_group_id, charge_period_start);
CREATE INDEX cost_rows_resource ON cost_rows (resource_id, charge_period_start);
CREATE INDEX cost_rows_entity ON cost_rows (x_entity, charge_period_start);
CREATE TABLE cost_months (
  provider TEXT NOT NULL,
  sub_account_id TEXT NOT NULL,
  month DATE NOT NULL,
  final BOOLEAN NOT NULL,
  rows INTEGER NOT NULL,
  read_at TIMESTAMPTZ NOT NULL,
  final_at TIMESTAMPTZ,
  PRIMARY KEY (provider, sub_account_id, month)
);
CREATE TABLE cost_entities (
  provider_id TEXT PRIMARY KEY,
  entity TEXT NOT NULL,
  read_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX cost_entities_entity ON cost_entities (entity);
CREATE TABLE cost_outbox (
  id BIGSERIAL PRIMARY KEY,
  event_key TEXT NOT NULL UNIQUE,
  body JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  sent_at TIMESTAMPTZ,
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX cost_outbox_waiting ON cost_outbox (id) WHERE sent_at IS NULL;`,
}

func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(7310421)`); err != nil {
		return err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(7310421)`)
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS ledger_migrations (n INTEGER NOT NULL)`); err != nil {
		return err
	}
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) FROM ledger_migrations`).Scan(&n); err != nil {
		return err
	}
	for i := n; i < len(migrations); i++ {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_migrations (n) VALUES ($1)`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Lead says whether this copy holds the ledger's background work. The
// first copy to ask takes it and keeps it while its connection lives.
func (s *Store) Lead(ctx context.Context) (bool, error) {
	if s.lead != nil {
		if err := s.lead.PingContext(ctx); err == nil {
			return true, nil
		}
		s.lead.Close()
		s.lead = nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(7310422)`).Scan(&got); err != nil {
		conn.Close()
		return false, err
	}
	if !got {
		conn.Close()
		return false, nil
	}
	s.lead = conn
	return true, nil
}

// MonthState is what the ledger knows of one account's month.
type MonthState struct {
	Provider string     `json:"provider"`
	Account  string     `json:"account"`
	Month    Month      `json:"-"`
	Final    bool       `json:"final"`
	Rows     int        `json:"rows"`
	ReadAt   time.Time  `json:"read_at"`
	FinalAt  *time.Time `json:"final_at,omitempty"`
}

// Closed is what a provider closing an account's month turns into: the
// event the ledger saves with the month and sends on the broker.
type Closed struct {
	Key  string
	Body json.RawMessage
}

// ReplaceMonth swaps one account's month for the rows read now, whole, and
// records whether the provider closed it. When the month turns final, the
// event closed builds is saved in the same step, so it is sent even if
// Tally stops before the broker takes it. A final month is never read
// again into an open one.
func (s *Store) ReplaceMonth(ctx context.Context, provider string, account string, m Month, rows []Row, final bool, at time.Time, closed func(MonthState) (Closed, error)) (MonthState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MonthState{}, err
	}
	defer tx.Rollback()
	var was sql.NullBool
	if err := tx.QueryRowContext(ctx, `SELECT final FROM cost_months WHERE provider = $1 AND sub_account_id = $2 AND month = $3 FOR UPDATE`, provider, account, m.Time).Scan(&was); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return MonthState{}, err
	}
	if was.Valid && was.Bool && !final {
		return MonthState{}, fmt.Errorf("%s %s: the month is final, and the provider now says it is open", account, m)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cost_rows WHERE provider = $1 AND sub_account_id = $2 AND charge_period_start >= $3 AND charge_period_start < $4`, provider, account, m.Time, m.End()); err != nil {
		return MonthState{}, err
	}
	if err := insertRows(ctx, tx, rows); err != nil {
		return MonthState{}, err
	}
	if err := nameEntities(ctx, tx, "r.provider = $1 AND r.sub_account_id = $2 AND r.charge_period_start >= $3 AND r.charge_period_start < $4", provider, account, m.Time, m.End()); err != nil {
		return MonthState{}, err
	}
	st := MonthState{Provider: provider, Account: account, Month: m, Final: final, Rows: len(rows), ReadAt: at.UTC()}
	var finalAt any
	if final {
		t := at.UTC()
		st.FinalAt = &t
		finalAt = t
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO cost_months (provider, sub_account_id, month, final, rows, read_at, final_at) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (provider, sub_account_id, month) DO UPDATE SET final = EXCLUDED.final, rows = EXCLUDED.rows, read_at = EXCLUDED.read_at,
  final_at = COALESCE(cost_months.final_at, EXCLUDED.final_at)`, provider, account, m.Time, final, len(rows), at.UTC(), finalAt); err != nil {
		return MonthState{}, err
	}
	if final && !(was.Valid && was.Bool) && closed != nil {
		ev, err := closed(st)
		if err != nil {
			return MonthState{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO cost_outbox (event_key, body, created_at) VALUES ($1, $2, $3) ON CONFLICT (event_key) DO NOTHING`, ev.Key, []byte(ev.Body), at.UTC()); err != nil {
			return MonthState{}, err
		}
	}
	return st, tx.Commit()
}

var rowColumns = []string{"provider", "billing_account_id", "sub_account_id", "sub_account_name", "charge_period_start", "x_group_id", "resource_id", "resource_name", "service_name", "service_category", "sku_id", "sku_meter", "charge_category", "charge_frequency", "commitment_discount_id", "commitment_discount_type", "pricing_unit", "consumed_quantity", "billed_cost", "effective_cost", "contracted_unit_price", "list_unit_price", "billing_currency", "region_id", "x_entity"}

func insertRows(ctx context.Context, tx *sql.Tx, rows []Row) error {
	const batch = 500
	for start := 0; start < len(rows); start += batch {
		end := min(start+batch, len(rows))
		var b strings.Builder
		b.WriteString("INSERT INTO cost_rows (" + strings.Join(rowColumns, ", ") + ") VALUES ")
		args := make([]any, 0, (end-start)*len(rowColumns))
		for i, r := range rows[start:end] {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("(")
			for j := range rowColumns {
				if j > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(&b, "$%d", len(args)+j+1)
			}
			b.WriteString(")")
			args = append(args, r.Provider, r.BillingAccountID, r.SubAccountID, r.SubAccountName, r.Day, r.GroupID, r.ResourceID, r.ResourceName, r.ServiceName, r.ServiceCategory, r.SkuID, r.SkuMeter, r.ChargeCategory, r.ChargeFrequency, r.CommitmentDiscountID, r.CommitmentDiscountType, r.PricingUnit, r.ConsumedQuantity, r.BilledCost, r.EffectiveCost, r.ContractedUnitPrice, r.ListUnitPrice, r.BillingCurrency, r.RegionID, r.Entity)
		}
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("rows: %w", err)
		}
	}
	return nil
}

// Months is what the ledger knows of each account's months, newest first.
func (s *Store) Months(ctx context.Context, account string) ([]MonthState, error) {
	q := `SELECT provider, sub_account_id, month, final, rows, read_at, final_at FROM cost_months`
	var args []any
	if account != "" {
		q += ` WHERE sub_account_id = $1`
		args = append(args, account)
	}
	rs, err := s.db.QueryContext(ctx, q+` ORDER BY month DESC, sub_account_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []MonthState
	for rs.Next() {
		var m MonthState
		var month time.Time
		var finalAt sql.NullTime
		if err := rs.Scan(&m.Provider, &m.Account, &month, &m.Final, &m.Rows, &m.ReadAt, &finalAt); err != nil {
			return nil, err
		}
		m.Month = MonthOf(month)
		if finalAt.Valid {
			t := finalAt.Time.UTC()
			m.FinalAt = &t
		}
		out = append(out, m)
	}
	return out, rs.Err()
}

// Resolve keeps the catalog's map from each provider id to its entity,
// read whole, and names each row's entity by it.
func (s *Store) Resolve(ctx context.Context, byID map[string]string, at time.Time) (mapped, unmapped int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM cost_entities`); err != nil {
		return 0, 0, err
	}
	for id, entity := range byID {
		if _, err := tx.ExecContext(ctx, `INSERT INTO cost_entities (provider_id, entity, read_at) VALUES ($1, $2, $3)`, strings.ToLower(id), entity, at.UTC()); err != nil {
			return 0, 0, err
		}
	}
	if err := nameEntities(ctx, tx, "TRUE"); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE x_entity <> ''), COUNT(*) FILTER (WHERE x_entity = '') FROM cost_rows`).Scan(&mapped, &unmapped); err != nil {
		return 0, 0, err
	}
	return mapped, unmapped, tx.Commit()
}

// nameEntities names each row's entity from the catalog's map, for the
// rows where holds.
func nameEntities(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `UPDATE cost_rows r SET x_entity = e.entity FROM cost_entities e
WHERE e.provider_id = r.resource_id AND r.x_entity <> e.entity AND `+where, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE cost_rows r SET x_entity = '' WHERE r.x_entity <> ''
AND NOT EXISTS (SELECT 1 FROM cost_entities e WHERE e.provider_id = r.resource_id) AND `+where, args...)
	return err
}

// EntityOf is the entity the catalog holds for a provider id, or "".
func (s *Store) EntityOf(ctx context.Context, id string) (string, error) {
	var e string
	err := s.db.QueryRowContext(ctx, `SELECT entity FROM cost_entities WHERE provider_id = $1`, strings.ToLower(id)).Scan(&e)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return e, err
}

// IDOf is the provider id a catalog entity stands for, or "".
func (s *Store) IDOf(ctx context.Context, entity string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT provider_id FROM cost_entities WHERE entity = $1 ORDER BY provider_id LIMIT 1`, entity).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Accounts lists the accounts whose rows a scope's ids fall in.
func (s *Store) Accounts(ctx context.Context, within Within) ([]string, error) {
	rs, err := s.db.QueryContext(ctx, `SELECT DISTINCT sub_account_id FROM cost_rows
WHERE sub_account_id = ANY($1) OR x_group_id = ANY($1) OR resource_id = ANY($1) ORDER BY sub_account_id`, []string(within))
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var a string
		if err := rs.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rs.Err()
}

// Waiting is one saved event the broker has not taken yet.
type Waiting struct {
	ID   int64
	Key  string
	Body json.RawMessage
}

// Outbox is the saved events not yet sent, oldest first.
func (s *Store) Outbox(ctx context.Context, limit int) ([]Waiting, error) {
	rs, err := s.db.QueryContext(ctx, `SELECT id, event_key, body FROM cost_outbox WHERE sent_at IS NULL ORDER BY id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Waiting
	for rs.Next() {
		var w Waiting
		var body []byte
		if err := rs.Scan(&w.ID, &w.Key, &body); err != nil {
			return nil, err
		}
		w.Body = body
		out = append(out, w)
	}
	return out, rs.Err()
}

// Sent marks a saved event taken, or counts a failed try with its error.
func (s *Store) Sent(ctx context.Context, id int64, at time.Time, failed error) error {
	if failed != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE cost_outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1`, id, failed.Error())
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE cost_outbox SET attempts = attempts + 1, sent_at = $2, last_error = '' WHERE id = $1`, id, at.UTC())
	return err
}

// WaitingCount is how many saved events the broker has not taken.
func (s *Store) WaitingCount(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cost_outbox WHERE sent_at IS NULL`).Scan(&n)
	return n, err
}

// Prune drops rows of days before keep, so the ledger holds what the
// estate keeps and no more.
func (s *Store) Prune(ctx context.Context, keep time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM cost_rows WHERE charge_period_start < $1`, keep)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM cost_months WHERE month < $1`, MonthOf(keep).Time); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// AccountMonth is one account's cost in one month.
type AccountMonth struct {
	Provider  string
	Account   string
	Month     Month
	Billed    float64
	Effective float64
	Currency  string
	Final     bool
}

// AccountMonths sums an account's months from a month on, or every
// account's when account is empty.
func (s *Store) AccountMonths(ctx context.Context, from Month, account string) ([]AccountMonth, error) {
	rs, err := s.db.QueryContext(ctx, `SELECT r.provider, r.sub_account_id, date_trunc('month', r.charge_period_start)::date, SUM(r.billed_cost), SUM(r.effective_cost), MAX(r.billing_currency), COALESCE(bool_and(m.final), false)
FROM cost_rows r LEFT JOIN cost_months m ON m.provider = r.provider AND m.sub_account_id = r.sub_account_id AND m.month = date_trunc('month', r.charge_period_start)::date
WHERE r.charge_period_start >= $1 AND ($2 = '' OR r.sub_account_id = $2)
GROUP BY 1, 2, 3 ORDER BY 2, 3`, from.Time, account)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []AccountMonth
	for rs.Next() {
		var a AccountMonth
		var m time.Time
		if err := rs.Scan(&a.Provider, &a.Account, &m, &a.Billed, &a.Effective, &a.Currency, &a.Final); err != nil {
			return nil, err
		}
		a.Month = MonthOf(m)
		out = append(out, a)
	}
	return out, rs.Err()
}
