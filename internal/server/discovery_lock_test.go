package server

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestDiscoveryLockIsSingleOwnerForLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.token.lock")
	release, err := acquireDiscoveryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireDiscoveryLock(path); !errors.Is(err, errDiscoveryInUse) {
		t.Fatalf("second acquisition error=%v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatalf("idempotent release: %v", err)
	}

	releaseAgain, err := acquireDiscoveryLock(path)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	if err := releaseAgain(); err != nil {
		t.Fatal(err)
	}
}
