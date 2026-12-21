package reader

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/orchard-suite/tally/usage"
)

// spool is a folder of parts a round read and tally has not taken yet,
// one file each, oldest first. A part leaves only when tally's answer
// names it as taken, so a post Tender loses is sent again.
type spool struct{ dir string }

// part is one post's worth of a round's batch, under an id tally names
// back once it took it.
type part struct {
	ID    string      `json:"id"`
	Batch usage.Batch `json:"batch"`
}

// add writes b as the newest part.
func (s spool) add(b usage.Batch) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	p := part{ID: hex.EncodeToString(raw[:]), Batch: b}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	// The name sorts by when it was written, and names its part.
	name := filepath.Join(s.dir, fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), p.ID))
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// files are the parts' files, oldest first.
func (s spool) files() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, filepath.Join(s.dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

// took drops the oldest part when it is the one tally took.
func (s spool) took(id string) error {
	if id == "" {
		return nil
	}
	files, err := s.files()
	if err != nil || len(files) == 0 {
		return err
	}
	if strings.HasSuffix(files[0], "-"+id+".json") {
		return os.Remove(files[0])
	}
	return nil
}

// head is the oldest part and how many wait behind it. ok is false when
// the spool is empty.
func (s spool) head() (p part, behind int, ok bool, err error) {
	files, err := s.files()
	if err != nil || len(files) == 0 {
		return part{}, 0, false, err
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		return part{}, 0, false, err
	}
	if err := json.Unmarshal(body, &p); err != nil {
		// A part that cannot be read is never sent; the next is.
		_ = os.Remove(files[0])
		return part{}, 0, false, fmt.Errorf("a spooled part could not be read and was dropped: %w", err)
	}
	return p, len(files) - 1, true, nil
}
