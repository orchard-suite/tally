package ship

import (
	"os"
	"time"
)

// built says which build of this program is on disk at path: when its file
// was put there and how long it is. A program that cannot be read has none.
func built(path string) (time.Time, int64) {
	at, err := os.Stat(path)
	if err != nil {
		return time.Time{}, 0
	}
	return at.ModTime(), at.Size()
}

// Newer watches the program's own file. It answers true once whatever keeps
// this machine's tools has put another build in its place, and stays quiet
// while the file is missing, which it may be for a moment as it is replaced.
func Newer(path string) func() bool {
	when, size := built(path)
	return func() bool {
		w, s := built(path)
		return s != 0 && size != 0 && (s != size || !w.Equal(when))
	}
}
