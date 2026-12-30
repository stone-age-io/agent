//go:build !windows

package utils

import (
	"fmt"
	"os"
)

// createTemp creates a temp file in dir with the given mode. It is set with
// Chmod, so the umask does not change it.
func createTemp(dir string, perm os.FileMode) (*os.File, error) {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return nil, err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()           // the chmod error is the one that matters
		_ = os.Remove(tmp.Name()) // best effort, it is empty
		return nil, fmt.Errorf("set mode on %s: %w", tmp.Name(), err)
	}
	return tmp, nil
}
