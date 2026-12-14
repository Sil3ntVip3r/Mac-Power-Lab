//go:build !unix

package server

import (
	"errors"
	"os"
)

// Platforms without flock use an exclusive lock file. The file identity check
// prevents cleanup from deleting a replacement created by another process.
func acquireDiscoveryFileLock(path string) (func() error, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, errDiscoveryFileLockBusy
		}
		return nil, err
	}
	info, statErr := file.Stat()
	closeErr := file.Close()
	if err := errors.Join(statErr, closeErr); err != nil {
		_ = os.Remove(path)
		return nil, err
	}

	return func() error {
		current, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			return err
		case !os.SameFile(info, current):
			return nil
		default:
			return os.Remove(path)
		}
	}, nil
}
