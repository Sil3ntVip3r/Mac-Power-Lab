//go:build unix

package execx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNormalizeSignalErrorPreservesSuccess(t *testing.T) {
	if err := normalizeSignalError(nil); err != nil {
		t.Fatalf("nil signal error became %v", err)
	}
}

func TestRunInteractiveInheritsForegroundProcessGroup(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_INTERACTIVE_PGRP_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		_, _ = fmt.Fprint(os.Stdout, syscall.Getpgrp())
		os.Exit(0)
	}

	t.Setenv(helperEnvironment, "1")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = writer
	runErr := RunInteractive(
		context.Background(),
		os.Args[0],
		"-test.run=^TestRunInteractiveInheritsForegroundProcessGroup$",
	)
	os.Stdout = oldStdout
	if closeErr := writer.Close(); closeErr != nil && runErr == nil {
		runErr = closeErr
	}
	defer reader.Close()
	if runErr != nil {
		t.Fatal(runErr)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	childGroup, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse child process group %q: %v", data, err)
	}
	if childGroup != syscall.Getpgrp() {
		t.Fatalf("child process group=%d want foreground caller group=%d", childGroup, syscall.Getpgrp())
	}
}

func TestRunInteractiveCancellationReapsOwnedChild(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_INTERACTIVE_CANCEL_HELPER"
	const helperPIDFile = "MACPOWERLAB_INTERACTIVE_CANCEL_PID_FILE"
	if os.Getenv(helperEnvironment) == "1" {
		_ = os.WriteFile(os.Getenv(helperPIDFile), []byte(strconv.Itoa(os.Getpid())), 0o600)
		for {
			time.Sleep(time.Hour)
		}
	}

	pidPath := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv(helperEnvironment, "1")
	t.Setenv(helperPIDFile, pidPath)
	outerCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(outerCtx)
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- RunInteractive(
			ctx,
			os.Args[0],
			"-test.run=^TestRunInteractiveCancellationReapsOwnedChild$",
		)
	}()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	pid := 0
	for pid == 0 {
		data, readErr := os.ReadFile(pidPath)
		if readErr == nil {
			parsedPID, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr == nil && parsedPID > 1 {
				pid = parsedPID
				break
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			t.Fatalf("read interactive child PID: %v", readErr)
		}

		select {
		case runErr := <-runDone:
			t.Fatalf("interactive command exited before publishing its PID: %v", runErr)
		case <-outerCtx.Done():
			t.Fatalf("wait for interactive child PID: %v", outerCtx.Err())
		case <-ticker.C:
		}
	}

	cancel()
	select {
	case runErr := <-runDone:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("error=%v want cancellation", runErr)
		}
	case <-outerCtx.Done():
		t.Fatalf("wait for interactive cancellation: %v", outerCtx.Err())
	}
	assertProcessGone(t, pid)
}

func TestRunKillsDescendantAfterSuccessfulLeaderExit(t *testing.T) {
	const leaderEnvironment = "MACPOWERLAB_RUN_GROUP_LEADER_HELPER"
	const childEnvironment = "MACPOWERLAB_RUN_GROUP_CHILD_HELPER"
	const childPIDEnvironment = "MACPOWERLAB_RUN_GROUP_CHILD_PID_FILE"
	const childLockEnvironment = "MACPOWERLAB_RUN_GROUP_CHILD_LOCK_FILE"

	if os.Getenv(childEnvironment) == "1" {
		lockFile, err := os.OpenFile(
			os.Getenv(childLockEnvironment),
			os.O_CREATE|os.O_RDWR,
			0o600,
		)
		if err != nil {
			os.Exit(90)
		}
		defer lockFile.Close()
		if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
			os.Exit(91)
		}
		if err := os.WriteFile(
			os.Getenv(childPIDEnvironment),
			[]byte(strconv.Itoa(os.Getpid())),
			0o600,
		); err != nil {
			os.Exit(92)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Getenv(leaderEnvironment) == "1" {
		child := exec.Command(
			os.Args[0],
			"-test.run=^TestRunKillsDescendantAfterSuccessfulLeaderExit$",
		)
		child.Env = append(os.Environ(), childEnvironment+"=1")
		// The descendant must not retain os/exec's capture pipes: that exercises
		// the successful Wait path instead of WaitDelay's pipe timeout.
		child.Stdout = io.Discard
		child.Stderr = io.Discard
		if err := child.Start(); err != nil {
			os.Exit(93)
		}
		if _, err := waitForProcessPIDFile(
			os.Getenv(childPIDEnvironment),
			3*time.Second,
		); err != nil {
			_ = child.Process.Kill()
			os.Exit(94)
		}
		return
	}

	tempDir := t.TempDir()
	pidPath := filepath.Join(tempDir, "descendant.pid")
	lockPath := filepath.Join(tempDir, "descendant.lock")
	t.Setenv(leaderEnvironment, "1")
	t.Setenv(childPIDEnvironment, pidPath)
	t.Setenv(childLockEnvironment, lockPath)
	childPID := 0
	childGone := false
	t.Cleanup(func() {
		if !childGone && childPID > 1 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, runErr := Run(
		ctx,
		1<<20,
		os.Args[0],
		"-test.run=^TestRunKillsDescendantAfterSuccessfulLeaderExit$",
	)
	var err error
	childPID, err = waitForProcessPIDFile(pidPath, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	if err := waitForUnlockedFile(lockPath, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	childGone = true
}

func TestStopGroupKillsDescendantAfterLeaderExits(t *testing.T) {
	const leaderEnvironment = "MACPOWERLAB_STOP_GROUP_LEADER_HELPER"
	const childEnvironment = "MACPOWERLAB_STOP_GROUP_CHILD_HELPER"
	const childPIDEnvironment = "MACPOWERLAB_STOP_GROUP_CHILD_PID_FILE"

	if os.Getenv(childEnvironment) == "1" {
		signal.Ignore(syscall.SIGTERM)
		_ = os.WriteFile(
			os.Getenv(childPIDEnvironment),
			[]byte(strconv.Itoa(os.Getpid())),
			0o600,
		)
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Getenv(leaderEnvironment) == "1" {
		child := exec.Command(
			os.Args[0],
			"-test.run=^TestStopGroupKillsDescendantAfterLeaderExits$",
		)
		child.Env = append(os.Environ(), childEnvironment+"=1")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(91)
		}
		if _, err := waitForProcessPIDFile(
			os.Getenv(childPIDEnvironment),
			3*time.Second,
		); err != nil {
			os.Exit(92)
		}
		return
	}

	pidPath := filepath.Join(t.TempDir(), "descendant.pid")
	t.Setenv(leaderEnvironment, "1")
	t.Setenv(childPIDEnvironment, pidPath)
	cmd, stdout, stderr, err := Start(
		context.Background(),
		os.Args[0],
		"-test.run=^TestStopGroupKillsDescendantAfterLeaderExits$",
	)
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := waitForProcessPIDFile(pidPath, 3*time.Second)
	if err != nil {
		_ = StopGroup(cmd, 100*time.Millisecond)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	if err := StopGroup(cmd, 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	_ = stdout.Close()
	_ = stderr.Close()
	assertProcessGone(t, childPID)
}

func waitForProcessPIDFile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		value, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(value)))
			if parseErr == nil && pid > 1 {
				return pid, nil
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return 0, fmt.Errorf("PID file was not written: %s", path)
}

func waitForUnlockedFile(path string, timeout time.Duration) error {
	lockFile, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err = syscall.Flock(
			int(lockFile.Fd()),
			syscall.LOCK_EX|syscall.LOCK_NB,
		)
		if err == nil {
			_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("descendant retained its process lock after Run returned")
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) ||
			processIsZombie(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("descendant PID %d survived group shutdown", pid)
}

func processIsZombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	value, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(value))
	return len(fields) > 2 && fields[2] == "Z"
}
