//go:build unix

package server

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func acquireDiscoveryFileLock(path string) (func() error, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular() || !discoveryLockFileHasSingleLink(info):
		return nil, errors.New("API discovery lock target is not a single-link regular file")
	}

	file, err := os.OpenFile(
		path,
		os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK,
		0o600,
	)
	if err != nil {
		return nil, err
	}
	if err := validateOpenedDiscoveryLock(path, file); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errDiscoveryFileLockBusy
		}
		return nil, err
	}
	if err := validateOpenedDiscoveryLock(path, file); err != nil {
		return nil, errors.Join(err, releaseDiscoveryFileLock(file))
	}
	if err := file.Chmod(0o600); err != nil {
		return nil, errors.Join(err, releaseDiscoveryFileLock(file))
	}
	if err := validateOpenedDiscoveryLock(path, file); err != nil {
		return nil, errors.Join(err, releaseDiscoveryFileLock(file))
	}

	return func() error {
		return releaseDiscoveryFileLock(file)
	}, nil
}

func validateOpenedDiscoveryLock(path string, file *os.File) error {
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !current.Mode().IsRegular() ||
		!discoveryLockFileHasSingleLink(opened) || !discoveryLockFileHasSingleLink(current) ||
		!os.SameFile(opened, current) {
		return errors.New("API discovery lock target is not a stable single-link regular file")
	}
	return nil
}

func discoveryLockFileHasSingleLink(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}

func releaseDiscoveryFileLock(file *os.File) error {
	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	return errors.Join(
		wrapDiscoveryLockError("unlock", unlockErr),
		wrapDiscoveryLockError("close", closeErr),
	)
}

func wrapDiscoveryLockError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s API discovery lock: %w", operation, err)
}
