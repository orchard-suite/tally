// Package reader is Tally's agent-work reader: it reads the agent work a
// machine holds (Claude Code's transcripts and their kept copies, Ion's
// conversations, and T3 Code's threads) and reports each conversation's
// tokens by model and minute, as the shipper does. Tender carries it and
// posts what it reads to Tally, which keeps the machine's history.
//
// A report holds titles, ids, names, and counts. Never a prompt, a reply,
// or a file's contents.
//
// The reader keeps its place on the machine, under Config.Dir, and spools
// what it read until Tally says it took it: Tally's answer names the last
// part it took, and only then does that part leave. The first read on a
// machine reads its whole history, and Tally takes it a part at a time.
package reader

import (
	"context"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"

	"github.com/orchard-suite/tally/internal/ship"
	"github.com/orchard-suite/tally/usage"
)

// Name is the reader's name, in Tender's settings and in the address Tally
// serves it under.
const Name = "tally"

// Version is the newest report version Read writes.
const Version = 1

// Versions are the report versions Read writes.
var Versions = []int{1}

// MaxString is the longest string a report holds, in bytes; every string
// the batch carries is shorter (usage's limits).
const MaxString = 512

// Config says where to read and which work to report. Every path has a
// default under the person's home folder.
type Config struct {
	// Home is the person's home folder. Empty is the current user's.
	Home string
	// Dir is where the reader keeps its place and its spool. Empty is
	// tally/reader under the user's configuration folder.
	Dir string
	// Host is the machine's host name. Empty is the operating system's.
	Host string
	// Route is the AI gateway's host whose work alone is reported, such as
	// ai.example.com; empty reports every reply. Except turns it around.
	Route  string
	Except bool
	// ClaudeURL is where Claude Code sends its requests when its own
	// settings do not say, as ANTHROPIC_BASE_URL would.
	ClaudeURL string
	// Log is where the reader says what it read. Nil is slog's default.
	Log *slog.Logger
}

// Look is what Tally's answer tells the reader.
type Look struct {
	// Took is the id of the last part Tally took.
	Took string `json:"took"`
}

// Report is one part of what the machine read: the batch, the part's id
// for Tally to name back, and how many parts wait behind it.
type Report struct {
	Host string `json:"host"`
	// Part is empty when there was nothing new to send.
	Part string `json:"part,omitempty"`
	// Behind is how many more parts wait to be sent.
	Behind int `json:"behind,omitempty"`
	usage.Batch
}

var (
	mu       sync.Mutex
	shippers = map[string]*ship.Shipper{}
)

// Read reports the oldest part Tally has not taken. With none waiting, it
// reads what changed since the last read first.
func Read(ctx context.Context, c Config, look Look) (Report, error) {
	c, err := c.withDefaults()
	if err != nil {
		return Report{}, err
	}
	sp := spool{dir: filepath.Join(c.Dir, "spool")}
	if err := sp.took(look.Took); err != nil {
		return Report{}, err
	}
	p, behind, ok, err := sp.head()
	if err != nil {
		return Report{}, err
	}
	if !ok {
		if err := round(ctx, c, sp); err != nil {
			return Report{}, err
		}
		if p, behind, ok, err = sp.head(); err != nil {
			return Report{}, err
		}
	}
	r := Report{Host: c.Host}
	if ok {
		r.Part, r.Behind, r.Batch = p.ID, behind, p.Batch
	}
	return r, nil
}

// round reads what changed into the spool. The machine's shipper is kept
// between reads, so a read takes only what grew.
func round(ctx context.Context, c Config, sp spool) error {
	mu.Lock()
	defer mu.Unlock()
	s := shippers[c.Dir]
	if s == nil {
		var err error
		if s, err = ship.New(c.ship(), c.Log); err != nil {
			return err
		}
		s.DeliverTo(func(_ context.Context, b usage.Batch) error { return sp.add(b) })
		shippers[c.Dir] = s
	}
	if err := s.Round(ctx); err != nil {
		// What it holds in memory may be ahead of its place on disk.
		delete(shippers, c.Dir)
		return err
	}
	return nil
}

func (c Config) withDefaults() (Config, error) {
	if c.Home == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return c, err
		}
		c.Home = home
	}
	if c.Dir == "" {
		conf, err := os.UserConfigDir()
		if err != nil {
			return c, err
		}
		c.Dir = filepath.Join(conf, "tally", "reader")
	}
	if c.Host == "" {
		h, _ := os.Hostname()
		c.Host = strings.TrimSuffix(h, ".local")
	}
	c.Route = strings.ToLower(strings.TrimSpace(c.Route))
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return c, nil
}

// ship is the shipper's settings for this reader: the person's own
// folders, its place under Dir, and no copies kept.
func (c Config) ship() ship.Config {
	claude := filepath.Join(c.Home, ".claude")
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	env := map[string]string{}
	for _, k := range ship.ClaudeEnv {
		env[k] = os.Getenv(k)
	}
	if c.ClaudeURL != "" && env["ANTHROPIC_BASE_URL"] == "" {
		env["ANTHROPIC_BASE_URL"] = c.ClaudeURL
	}
	return ship.Config{
		Claude:         filepath.Join(claude, "projects"),
		Archive:        filepath.Join(c.Home, ".local", "share", "tally", "archive"),
		ReadOnly:       true,
		Plugins:        filepath.Join(claude, "plugins", "installed_plugins.json"),
		T3:             filepath.Join(c.Home, ".t3", "userdata", "statev2.sqlite"),
		Ion:            filepath.Join(c.Home, ".ion"),
		State:          filepath.Join(c.Dir, "place.json"),
		Route:          c.Route,
		Except:         c.Except,
		ClaudeSettings: ship.ClaudeSettings(claude, name),
		ClaudeEnv:      env,
	}
}
