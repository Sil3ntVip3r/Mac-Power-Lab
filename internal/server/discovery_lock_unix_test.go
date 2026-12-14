//go:build unix

package server

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDiscoveryLockTreatsPhysicalParentAliasesAsOneOwner(t *testing.T) {
	root := t.TempDir()
	realDirectory := filepath.Join(root, "real")
	if err := os.Mkdir(realDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasDirectory := filepath.Join(root, "alias")
	if err := os.Symlink(realDirectory, aliasDirectory); err != nil {
		t.Fatal(err)
	}

	aliasPath := filepath.Join(aliasDirectory, "api.token.lock")
	realPath := filepath.Join(realDirectory, "api.token.lock")
	release, err := acquireDiscoveryLock(aliasPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()

	resolvedDirectory, err := filepath.EvalSymlinks(aliasDirectory)
	if err != nil {
		t.Fatal(err)
	}
	expectedKey := filepath.Join(resolvedDirectory, filepath.Base(aliasPath))
	discoveryProcessLocks.Lock()
	_, heldByPhysicalPath := discoveryProcessLocks.held[expectedKey]
	discoveryProcessLocks.Unlock()
	if !heldByPhysicalPath {
		t.Fatalf("process lock is not keyed by physical path %q", expectedKey)
	}

	if _, err := acquireDiscoveryLock(realPath); !errors.Is(err, errDiscoveryInUse) {
		t.Fatalf("alias acquisition error=%v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}

	releaseAgain, err := acquireDiscoveryLock(realPath)
	if err != nil {
		t.Fatalf("reacquire through physical path: %v", err)
	}
	if err := releaseAgain(); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveryFileLockRejectsFinalSymlinkWithoutMutatingTarget(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	contents := []byte("unrelated\n")
	if err := os.WriteFile(target, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(directory, "api.token.lock")
	if err := os.Symlink(target, lockPath); err != nil {
		t.Fatal(err)
	}

	release, err := acquireDiscoveryFileLock(lockPath)
	if release != nil {
		_ = release()
	}
	if err == nil {
		t.Error("symlink lock target was accepted")
	}
	info, statErr := os.Stat(target)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("target permissions=%#o, want 0644", got)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, contents) {
		t.Errorf("target contents=%q, want %q", got, contents)
	}
}

func TestDiscoveryFileLockRejectsHardLinkWithoutMutatingTarget(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	contents := []byte("unrelated\n")
	if err := os.WriteFile(target, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(directory, "api.token.lock")
	if err := os.Link(target, lockPath); err != nil {
		t.Fatal(err)
	}

	release, err := acquireDiscoveryFileLock(lockPath)
	if release != nil {
		_ = release()
	}
	if err == nil {
		t.Error("hard-linked lock target was accepted")
	}
	info, statErr := os.Stat(target)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("target permissions=%#o, want 0644", got)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, contents) {
		t.Errorf("target contents=%q, want %q", got, contents)
	}
}

func TestDiscoveryFileLockRejectsNonRegularTargetWithoutMutatingIt(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "api.token.lock")
	if err := syscall.Mkfifo(lockPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockPath, 0o644); err != nil {
		t.Fatal(err)
	}

	release, err := acquireDiscoveryFileLock(lockPath)
	if release != nil {
		_ = release()
	}
	if err == nil {
		t.Error("FIFO lock target was accepted")
	}
	info, statErr := os.Lstat(lockPath)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if info.Mode().IsRegular() {
		t.Error("FIFO unexpectedly became a regular file")
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("FIFO permissions=%#o, want 0644", got)
	}
}

func TestDiscoveryFileLockReusesStaleRegularFile(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "api.token.lock")
	contents := []byte("stale\n")
	if err := os.WriteFile(lockPath, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockPath, 0o644); err != nil {
		t.Fatal(err)
	}

	release, err := acquireDiscoveryFileLock(lockPath)
	if err != nil {
		t.Fatalf("reuse stale lock file: %v", err)
	}
	info, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("lock mode=%v, want regular 0600", info.Mode())
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, contents) {
		t.Errorf("stale contents=%q, want %q", got, contents)
	}
}

func TestDiscoveryFileLockDoesNotMutateBusyFile(t *testing.T) {
	if os.Getenv("MACPOWERLAB_DISCOVERY_RAW_LOCK_HELPER") == "1" {
		file, err := os.OpenFile(os.Getenv("MACPOWERLAB_DISCOVERY_LOCK_PATH"), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		if err := os.WriteFile(os.Getenv("MACPOWERLAB_DISCOVERY_LOCK_READY"), []byte("ready\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	directory := t.TempDir()
	lockPath := filepath.Join(directory, "api.token.lock")
	if err := os.WriteFile(lockPath, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockPath, 0o644); err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(directory, "ready")
	command := exec.Command(os.Args[0], "-test.run=^TestDiscoveryFileLockDoesNotMutateBusyFile$")
	command.Env = append(
		os.Environ(),
		"MACPOWERLAB_DISCOVERY_RAW_LOCK_HELPER=1",
		"MACPOWERLAB_DISCOVERY_LOCK_PATH="+lockPath,
		"MACPOWERLAB_DISCOVERY_LOCK_READY="+readyPath,
	)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stdout = io.Discard
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- command.Wait() }()
	childStopped := false
	defer func() {
		if childStopped {
			return
		}
		_ = stdin.Close()
		select {
		case <-childDone:
		case <-time.After(5 * time.Second):
			_ = command.Process.Kill()
			<-childDone
		}
	}()

	waitForFile(t, readyPath)
	release, err := acquireDiscoveryFileLock(lockPath)
	if release != nil {
		_ = release()
	}
	if !errors.Is(err, errDiscoveryFileLockBusy) {
		t.Fatalf("busy lock error=%v", err)
	}
	info, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("busy lock permissions=%#o, want 0644", got)
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-childDone:
		childStopped = true
		if err != nil {
			t.Fatalf("raw lock helper failed: %v: %s", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("raw lock helper did not stop")
	}
}

func TestDiscoveryLockAcrossProcesses(t *testing.T) {
	if os.Getenv("MACPOWERLAB_DISCOVERY_LOCK_HELPER") == "1" {
		release, err := acquireDiscoveryLock(os.Getenv("MACPOWERLAB_DISCOVERY_LOCK_PATH"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := release(); err != nil {
				t.Error(err)
			}
		}()
		if err := os.WriteFile(os.Getenv("MACPOWERLAB_DISCOVERY_LOCK_READY"), []byte("ready\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	directory := t.TempDir()
	lockPath := filepath.Join(directory, "api.token.lock")
	readyPath := filepath.Join(directory, "ready")
	command := exec.Command(os.Args[0], "-test.run=^TestDiscoveryLockAcrossProcesses$")
	command.Env = append(
		os.Environ(),
		"MACPOWERLAB_DISCOVERY_LOCK_HELPER=1",
		"MACPOWERLAB_DISCOVERY_LOCK_PATH="+lockPath,
		"MACPOWERLAB_DISCOVERY_LOCK_READY="+readyPath,
	)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stdout = io.Discard
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- command.Wait() }()
	childStopped := false
	defer func() {
		if childStopped {
			return
		}
		_ = stdin.Close()
		select {
		case <-childDone:
		case <-time.After(5 * time.Second):
			_ = command.Process.Kill()
			<-childDone
		}
	}()

	waitForFile(t, readyPath)
	if _, err := acquireDiscoveryLock(lockPath); !errors.Is(err, errDiscoveryInUse) {
		t.Fatalf("cross-process acquisition error=%v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-childDone:
		childStopped = true
		if err != nil {
			t.Fatalf("lock helper failed: %v: %s", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("lock helper did not stop")
	}

	release, err := acquireDiscoveryLock(lockPath)
	if err != nil {
		t.Fatalf("reacquire after helper exit: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}
