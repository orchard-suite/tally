package agents

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const deviceSchema = `
CREATE TABLE IF NOT EXISTS devices (
  device    TEXT PRIMARY KEY,
  machine   TEXT NOT NULL UNIQUE,
  person    TEXT NOT NULL,
  took      TEXT NOT NULL,
  behind    INTEGER NOT NULL,
  seen_at   INTEGER NOT NULL
);
`

// Device is a machine that reports through Tender, as its device
// certificate names it: the machine its work is kept under, its person,
// and the last part of its reader's spool Tally took.
type Device struct {
	ID      string
	Machine string
	Person  string
	Took    string
	// Behind is how many parts waited behind the last one taken.
	Behind int
	SeenAt time.Time
}

// Device is the device with id, if it ever reported.
func (s *Store) Device(ctx context.Context, id string) (Device, bool, error) {
	d := Device{ID: id}
	var seen int64
	err := s.db.QueryRowContext(ctx, `SELECT machine, person, took, behind, seen_at FROM devices WHERE device = ?`, id).Scan(&d.Machine, &d.Person, &d.Took, &d.Behind, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, false, nil
	}
	if err != nil {
		return Device{}, false, err
	}
	d.SeenAt = time.Unix(seen, 0).UTC()
	return d, true, nil
}

// Enlist names a device's machine the first time it reports: host, when
// no other device holds it, so a machine that posted with a token keeps
// its history under the same name; otherwise host and the start of the
// device's id.
func (s *Store) Enlist(ctx context.Context, id, host, person string, now time.Time) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A host name is the same in any case; Windows says it in capitals, and a
	// machine's history from its token shipper is kept in lower case.
	host = strings.ToLower(host)
	name := host
	var other string
	err := s.db.QueryRowContext(ctx, `SELECT device FROM devices WHERE machine = ?`, name).Scan(&other)
	switch {
	case err == nil && other != id:
		short := id
		if len(short) > 8 {
			short = short[:8]
		}
		name = host + "-" + short
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return Device{}, err
	}
	d := Device{ID: id, Machine: name, Person: person, SeenAt: now.UTC()}
	_, err = s.db.ExecContext(ctx, `INSERT INTO devices (device, machine, person, took, behind, seen_at) VALUES (?, ?, ?, '', 0, ?)`, id, name, person, now.Unix())
	return d, err
}

// Took records the part a device's reader sent last, how many wait behind
// it, and the person its certificate names now.
func (s *Store) Took(ctx context.Context, id, person, part string, behind int, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET person = ?, took = ?, behind = ?, seen_at = ? WHERE device = ?`, person, part, behind, now.Unix(), id)
	return err
}

// People are each device's machine and person.
func (s *Store) People(ctx context.Context) (map[string]string, error) {
	r, err := s.db.QueryContext(ctx, `SELECT machine, person FROM devices`)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := map[string]string{}
	for r.Next() {
		var m, p string
		if err := r.Scan(&m, &p); err != nil {
			return nil, err
		}
		out[m] = p
	}
	return out, r.Err()
}
