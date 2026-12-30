//go:build !windows

package ship

import (
	"os"
	"syscall"
)

// Again becomes the program that is now at path, in this process, so the
// operating system's service manager sees one run go on. It returns only
// when it cannot.
func Again(path string) error {
	return syscall.Exec(path, os.Args, os.Environ())
}
