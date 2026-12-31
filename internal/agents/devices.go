package agents

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// deviceSchema keeps one row for each person a device reported as, so a
// computer that is handed on starts a machine of its own.
const deviceSchema = `
CREATE TABLE IF NOT EXISTS device_people (
  device    TEXT NOT NULL,
  person    TEXT NOT NULL COLLATE NOCASE,
  machine   TEXT NOT NULL UNIQUE,
  took      TEXT NOT NULL,
  behind    INTEGER NOT NULL,
  seen_at   INTEGER NOT NULL,
  PRIMARY KEY (device, person)
);
`

// carryDevices moves the rows of the table that knew a device by its id
// alone, once.
func carryDevices(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'devices'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`INSERT OR IGNORE INTO device_people (device, person, machine, took, behind, seen_at) SELECT device, person, machine, took, behind, seen_at FROM devices`,
		`DROP TABLE devices`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Device is a machine that reports through Tender, as its device
// certificate names it and its person: the machine its work is kept under,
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

// Device is the device with id as person reported from it, if they ever
// did. When only somebody else did, it answers false, with nothing but the
// last part taken from the device.
func (s *Store) Device(ctx context.Context, id, person string) (Device, bool, error) {
	d := Device{ID: id}
	var seen int64
	var same bool
	err := s.db.QueryRowContext(ctx, `SELECT machine, person, took, behind, seen_at, person = ? FROM device_people WHERE device = ? ORDER BY person = ? DESC, seen_at DESC LIMIT 1`, person, id, person).
		Scan(&d.Machine, &d.Person, &d.Took, &d.Behind, &seen, &same)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, false, nil
	}
	if err != nil {
		return Device{}, false, err
	}
	if !same {
		return Device{ID: id, Took: d.Took}, false, nil
	}
	d.SeenAt = time.Unix(seen, 0).UTC()
	return d, true, nil
}

// Enlist names the machine of a device and its person the first time they
// report. A device says its own host name, so the name is only its own when
// nobody else's work is under it: no device holds it, and no machine posted
// under it with a token, unless owner, who the estate says that machine
// belongs to, is this person. Otherwise it is the host and the start of the
// device's id.
func (s *Store) Enlist(ctx context.Context, id, host, person, owner string, now time.Time) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A host name is the same in any case; Windows says it in capitals, and a
	// machine's history from its token shipper is kept in lower case.
	host = strings.ToLower(host)
	short := id
	if len(short) > 8 {
		short = short[:8]
	}
	name := host
	for n := 1; ; n++ {
		var device, posted bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM device_people WHERE machine = ?), EXISTS (SELECT 1 FROM machines WHERE machine = ?)`, name, name).Scan(&device, &posted); err != nil {
			return Device{}, err
		}
		if !device && (!posted || (name == host && owner != "" && strings.EqualFold(owner, person))) {
			break
		}
		name = host + "-" + short
		if n > 1 {
			name += "-" + strconv.Itoa(n)
		}
	}
	d := Device{ID: id, Machine: name, Person: person, SeenAt: now.UTC()}
	_, err := s.db.ExecContext(ctx, `INSERT INTO device_people (device, person, machine, took, behind, seen_at) VALUES (?, ?, ?, '', 0, ?)`, id, person, name, now.Unix())
	return d, err
}

// Took records the part a device's reader sent last and how many wait
// behind it.
func (s *Store) Took(ctx context.Context, id, person, part string, behind int, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE device_people SET took = ?, behind = ?, seen_at = ? WHERE device = ? AND person = ?`, part, behind, now.Unix(), id, person)
	return err
}

// Reported says whether machine is one a device reports, so nobody's token
// may write under it.
func (s *Store) Reported(ctx context.Context, machine string) (bool, error) {
	var held bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM device_people WHERE machine = ?)`, machine).Scan(&held)
	return held, err
}

// People are each device's machine and person.
func (s *Store) People(ctx context.Context) (map[string]string, error) {
	r, err := s.db.QueryContext(ctx, `SELECT machine, person FROM device_people`)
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
