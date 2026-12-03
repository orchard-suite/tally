package ship

import (
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Claude Code deletes a transcript a month after its last line, by
// default. The archive keeps a gzipped copy of every transcript gone quiet,
// at the same path under its own folder, so the shipper can read a
// conversation again after Claude Code deleted it: a new shipper, a reset,
// or a new rule reads the machine's whole history. Several shippers on one
// machine share one archive.

// ArchiveIdle is how long a transcript goes unwritten before it is copied:
// one still being written would be copied again each round.
const ArchiveIdle = time.Hour

// ArchiveBudget is the most transcripts one round copies, so the first
// round on a machine with a long history stays short.
const ArchiveBudget = 200

// Archive is a folder of gzipped transcripts, mirroring the projects
// folder.
type Archive struct {
	Dir  string
	Root string
}

// path is where src is kept.
func (a Archive) path(src string) (string, bool) {
	rel, err := filepath.Rel(a.Root, src)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", false
	}
	if strings.HasSuffix(rel, ".jsonl") {
		return filepath.Join(a.Dir, rel+".gz"), true
	}
	return filepath.Join(a.Dir, rel), true
}

// Keep copies each transcript in paths that went quiet and changed since
// it was last copied, up to the budget, with a subagent's meta file
// beside it. It says how many it copied.
func (a Archive) Keep(paths []string, now time.Time, budget int) (int, error) {
	n := 0
	for _, src := range paths {
		if n == budget {
			break
		}
		fi, err := os.Stat(src)
		if err != nil || now.Sub(fi.ModTime()) < ArchiveIdle {
			continue
		}
		dst, ok := a.path(src)
		if !ok {
			continue
		}
		if kept, err := os.Stat(dst); err == nil && kept.ModTime().Equal(fi.ModTime()) {
			continue
		}
		if err := a.copy(src, dst, fi); err != nil {
			return n, err
		}
		if meta := strings.TrimSuffix(src, ".jsonl") + ".meta.json"; filepath.Base(filepath.Dir(src)) == "subagents" {
			if b, err := os.ReadFile(meta); err == nil {
				if to, ok := a.path(meta); ok {
					if err := writeAtomic(to, b, fi.ModTime()); err != nil {
						return n, err
					}
				}
			}
		}
		n++
	}
	return n, nil
}

func (a Archive) copy(src, dst string, fi fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".keep-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	zw, err := gzip.NewWriterLevel(tmp, gzip.BestCompression)
	if err != nil {
		tmp.Close()
		return err
	}
	// The header carries the size it was copied at, so a reader knows
	// whether it has read it all without unzipping it.
	zw.Comment = strconv.FormatInt(fi.Size(), 10)
	zw.ModTime = fi.ModTime()
	if _, err := io.CopyN(zw, in, fi.Size()); err != nil {
		tmp.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(tmp.Name(), fi.ModTime(), fi.ModTime()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

func writeAtomic(path string, b []byte, at time.Time) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Chtimes(tmp, at, at); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Gone are the transcripts the archive keeps whose source Claude Code
// deleted, by their source path.
func (a Archive) Gone() ([]string, error) {
	var out []string
	err := filepath.WalkDir(a.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".jsonl.gz") {
			return nil
		}
		rel, err := filepath.Rel(a.Dir, strings.TrimSuffix(p, ".gz"))
		if err != nil {
			return nil
		}
		src := filepath.Join(a.Root, rel)
		if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
			out = append(out, src)
		}
		return nil
	})
	return out, err
}

// Open opens the kept copy of src, and the size src had when it was kept.
func (a Archive) Open(src string) (io.ReadCloser, int64, error) {
	p, ok := a.path(src)
	if !ok {
		return nil, 0, fs.ErrNotExist
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, 0, err
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	size, err := strconv.ParseInt(zr.Comment, 10, 64)
	if err != nil {
		f.Close()
		return nil, 0, errors.New(p + ": no size in its header")
	}
	return struct {
		io.Reader
		io.Closer
	}{zr, f}, size, nil
}

// Meta reads a subagent's meta file, from where Claude Code keeps it or,
// once it is gone, from the archive.
func (a Archive) Meta(transcript string) ([]byte, error) {
	meta := strings.TrimSuffix(transcript, ".jsonl") + ".meta.json"
	b, err := os.ReadFile(meta)
	if err == nil || a.Dir == "" {
		return b, err
	}
	p, ok := a.path(meta)
	if !ok {
		return nil, fs.ErrNotExist
	}
	return os.ReadFile(p)
}
