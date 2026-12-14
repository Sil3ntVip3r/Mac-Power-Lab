package server

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
)

var (
	errDiscoveryFileLockBusy = errors.New("discovery file lock is busy")
	errDiscoveryInUse        = errors.New("another MacPowerLab server owns this token path")

	discoveryProcessLocks = struct {
		sync.Mutex
		held map[string]struct{}
	}{held: make(map[string]struct{})}
)

// acquireDiscoveryLock combines a process-local reservation with the
// platform's cross-process file lock. Some flock implementations permit a
// process to reacquire its own lock through another descriptor, so both layers
// are required to keep concurrent Serve calls single-owner as well.
func acquireDiscoveryLock(path string) (func() error, error) {
	canonical, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve API discovery lock: %w", err)
	}
	canonical = filepath.Clean(canonical)
	physicalParent, err := filepath.EvalSymlinks(filepath.Dir(canonical))
	if err != nil {
		return nil, fmt.Errorf("resolve API discovery lock parent: %w", err)
	}
	canonical = filepath.Join(physicalParent, filepath.Base(canonical))

	discoveryProcessLocks.Lock()
	if _, exists := discoveryProcessLocks.held[canonical]; exists {
		discoveryProcessLocks.Unlock()
		return nil, errDiscoveryInUse
	}
	discoveryProcessLocks.held[canonical] = struct{}{}
	discoveryProcessLocks.Unlock()

	releaseFile, err := acquireDiscoveryFileLock(canonical)
	if err != nil {
		discoveryProcessLocks.Lock()
		delete(discoveryProcessLocks.held, canonical)
		discoveryProcessLocks.Unlock()
		if errors.Is(err, errDiscoveryFileLockBusy) {
			return nil, errDiscoveryInUse
		}
		return nil, fmt.Errorf("lock API discovery path: %w", err)
	}

	var (
		once       sync.Once
		releaseErr error
	)
	return func() error {
		once.Do(func() {
			releaseErr = releaseFile()
			discoveryProcessLocks.Lock()
			delete(discoveryProcessLocks.held, canonical)
			discoveryProcessLocks.Unlock()
		})
		return releaseErr
	}, nil
}
