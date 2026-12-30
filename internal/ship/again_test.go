package ship

import (
	"os"
	"path/filepath"
	"testing"
)

func TestANewBuildIsSeenAndAMissingOneIsNot(t *testing.T) {
	at := filepath.Join(t.TempDir(), "tally")
	put := func(body string) {
		next := at + ".new"
		if err := os.WriteFile(next, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, at); err != nil {
			t.Fatal(err)
		}
	}
	put("one")
	newer := Newer(at)
	if newer() {
		t.Fatal("the same build is not a newer one")
	}
	if err := os.Remove(at); err != nil {
		t.Fatal(err)
	}
	if newer() {
		t.Fatal("a program missing for a moment must not end the shipper")
	}
	put("build two")
	if !newer() {
		t.Fatal("the new build was not seen, so the old one would run on")
	}
}
