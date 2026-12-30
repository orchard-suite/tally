package ship

import "errors"

// Again does nothing on Windows, where the installer that replaces the
// program starts it again.
func Again(string) error {
	return errors.New("on Windows the installer starts the new build")
}
