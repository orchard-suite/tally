// Package ledgertest gives each test a database of its own on a Postgres
// the package's tests share: the server TALLY_TEST_DATABASE_URL names, or
// a throwaway one started from the Postgres binaries on this machine and
// stopped when the tests end.
package ledgertest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/orchard-suite/tally/internal/ledger"
)

var (
	mu      sync.Mutex
	server  string
	started bool
	stopFn  func()
)

// Main runs a package's tests with a Postgres beside them. Call it from
// the package's TestMain: os.Exit(ledgertest.Main(m)).
func Main(m *testing.M) int {
	mu.Lock()
	started = true
	mu.Unlock()
	code := m.Run()
	mu.Lock()
	if stopFn != nil {
		stopFn()
	}
	mu.Unlock()
	return code
}

// URL is a fresh, empty database's address, dropped when the test ends.
func URL(t testing.TB) string {
	t.Helper()
	base := admin(t)
	name := "tally_" + random()
	db, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer db.Close()
		_, _ = db.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
	})
	u, _ := url.Parse(base)
	u.Path = "/" + name
	return u.String()
}

// Open is a store on a fresh database, closed when the test ends.
func Open(t testing.TB) *ledger.Store {
	t.Helper()
	st, err := ledger.Open(context.Background(), ledger.Options{URL: URL(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func random() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// admin is the shared server's maintenance database, started once.
func admin(t testing.TB) string {
	mu.Lock()
	defer mu.Unlock()
	if server != "" {
		return server
	}
	if u := os.Getenv("TALLY_TEST_DATABASE_URL"); u != "" {
		server = u
		return server
	}
	if !started {
		t.Fatal("ledgertest: call ledgertest.Main from the package's TestMain, so the Postgres it starts stops with the tests")
	}
	u, stop, err := start()
	if err != nil {
		t.Fatalf("ledgertest: no Postgres: set TALLY_TEST_DATABASE_URL, or put Postgres's binaries (initdb, postgres) on PATH: %v", err)
	}
	server, stopFn = u, stop
	return server
}

// bindir finds Postgres's server binaries: on PATH, where pg_config says,
// or where a Debian or Ubuntu package puts them.
func bindir() (string, error) {
	if p, err := exec.LookPath("initdb"); err == nil {
		return filepath.Dir(p), nil
	}
	if out, err := exec.Command("pg_config", "--bindir").Output(); err == nil {
		dir := strings.TrimSpace(string(out))
		if _, err := os.Stat(filepath.Join(dir, "initdb")); err == nil {
			return dir, nil
		}
	}
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	sort.Strings(found)
	if len(found) > 0 {
		return filepath.Dir(found[len(found)-1]), nil
	}
	return "", fmt.Errorf("initdb not found")
}

// start runs a throwaway server that listens only on a socket in a folder
// of its own, with nothing kept past it.
func start() (string, func(), error) {
	bin, err := bindir()
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "tally-pg-")
	if err != nil {
		return "", nil, err
	}
	data := filepath.Join(dir, "data")
	initdb := exec.Command(filepath.Join(bin, "initdb"), "-D", data, "-U", "tally", "-A", "trust", "-E", "UTF8", "--no-sync", "--no-locale")
	if out, err := initdb.CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		return "", nil, fmt.Errorf("initdb: %v: %s", err, out)
	}
	pg := exec.Command(filepath.Join(bin, "postgres"), "-D", data, "-k", dir, "-c", "listen_addresses=", "-c", "fsync=off",
		"-c", "synchronous_commit=off", "-c", "full_page_writes=off", "-c", "max_connections=300")
	pg.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logf, _ := os.Create(filepath.Join(dir, "postgres.log"))
	pg.Stdout, pg.Stderr = logf, logf
	if err := pg.Start(); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	stop := func() {
		_ = pg.Process.Signal(syscall.SIGINT)
		done := make(chan struct{})
		go func() { _ = pg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = pg.Process.Kill()
		}
		logf.Close()
		os.RemoveAll(dir)
	}
	u := "postgres://tally@/postgres?host=" + url.QueryEscape(dir) + "&sslmode=disable"
	db, err := sql.Open("pgx", u)
	if err != nil {
		stop()
		return "", nil, err
	}
	defer db.Close()
	for deadline := time.Now().Add(30 * time.Second); ; {
		if err = db.Ping(); err == nil {
			return u, stop, nil
		}
		if time.Now().After(deadline) {
			stop()
			return "", nil, fmt.Errorf("postgres did not start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
