package cli

import (
	"errors"
	"os"
)

// restrictFileMode sets path to owner-only (0600). SQLite creates database
// sidecars (-wal, -shm) lazily, so a call site that runs before the first write
// may find the file absent; that is not an error. Other failures are returned
// so the caller can choose between warning (daemon) and failing (backup).
//
// umask is deliberately not used: it is inherited by the monitor and
// notification child processes, which must keep their own defaults.
func restrictFileMode(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}
