package agents

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestDevicesKnownByIDAloneAreCarriedOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE devices (device TEXT PRIMARY KEY, machine TEXT NOT NULL UNIQUE, person TEXT NOT NULL, took TEXT NOT NULL, behind INTEGER NOT NULL, seen_at INTEGER NOT NULL);
		INSERT INTO devices VALUES ('device-a', 'demo-mac', 'user@example.com', 'p7', 2, 1700000000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		d, known, err := s.Device(context.Background(), "device-a", "User@example.com")
		if err != nil || !known || d.Machine != "demo-mac" || d.Took != "p7" || d.Behind != 2 || !d.SeenAt.Equal(time.Unix(1700000000, 0)) {
			t.Fatalf("%+v %v %v", d, known, err)
		}
		s.Close()
	}
}
