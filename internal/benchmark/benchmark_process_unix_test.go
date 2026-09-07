//go:build unix

package benchmark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/priority"
)

const (
	workloadGroupHelperEnvironment = "MACPOWERLAB_WORKLOAD_GROUP_HELPER"
	workloadGroupLeaderPIDFile     = "MACPOWERLAB_WORKLOAD_GROUP_LEADER_PID_FILE"
	workloadGroupChildPIDFile      = "MACPOWERLAB_WORKLOAD_GROUP_CHILD_PID_FILE"
	workloadGroupNoisyEnvironment  = "MACPOWERLAB_WORKLOAD_GROUP_NOISY"
)

func TestWorkloadGroupLeaderHelper(t *testing.T) {
	if os.Getenv(workloadGroupHelperEnvironment) != "1" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	if err := writeHelperPID(os.Getenv(workloadGroupLeaderPIDFile)); err != nil {
		os.Exit(91)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestWorkloadGroupDescendantHelper$")
	child.Env = os.Environ()
	if err := child.Start(); err != nil {
		os.Exit(92)
	}
	if os.Getenv(workloadGroupNoisyEnvironment) == "1" {
		payload := make([]byte, 256<<10)
		for index := range payload {
			payload[index] = 'x'
		}
		_, _ = os.Stdout.Write(payload)
		_, _ = os.Stderr.Write(payload)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestWorkloadGroupDescendantHelper(t *testing.T) {
	if os.Getenv(workloadGroupHelperEnvironment) != "1" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	if err := writeHelperPID(os.Getenv(workloadGroupChildPIDFile)); err != nil {
		os.Exit(93)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestWorkloadGroupEarlyExitHelper(t *testing.T) {
	if os.Getenv(workloadGroupHelperEnvironment) != "1" {
		return
	}
	if err := writeHelperPID(os.Getenv(workloadGroupLeaderPIDFile)); err != nil {
		os.Exit(94)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestWorkloadGroupDescendantHelper$")
	child.Env = os.Environ()
	if err := child.Start(); err != nil {
		os.Exit(95)
	}
	if _, err := waitForHelperPID(os.Getenv(workloadGroupChildPIDFile), 3*time.Second); err != nil {
		os.Exit(96)
	}
}

func TestRunCommandsKillsIgnoringDescendantAfterPartialStart(t *testing.T) {
	starter, childPIDFile := configureWorkloadGroupHelper(t)
	err := runCommandsWithLifecycle(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{
			{os.Args[0], "-test.run=^TestWorkloadGroupLeaderHelper$"},
			{},
		},
		5*time.Second,
		0,
		nil,
		starter,
		100*time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "workload command 2 is empty") {
		t.Fatalf("err=%v", err)
	}
	assertHelperTerminated(t, childPIDFile)
}

func TestRunCommandsCapsOutputAndKillsDescendantAfterPartialStart(t *testing.T) {
	starter, childPIDFile := configureWorkloadGroupHelper(t)
	t.Setenv(workloadGroupNoisyEnvironment, "1")
	const limit = int64(64)
	sessionDir := t.TempDir()
	err := runCommandsWithLifecycleAndLogLimit(
		context.Background(),
		sessionDir,
		"run",
		"phase",
		[][]string{
			{os.Args[0], "-test.run=^TestWorkloadGroupLeaderHelper$"},
			{},
		},
		5*time.Second,
		0,
		nil,
		starter,
		100*time.Millisecond,
		limit,
	)
	if err == nil || !strings.Contains(err.Error(), "workload command 2 is empty") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "Wait was already called") {
		t.Fatalf("cleanup used more than one Wait owner: %v", err)
	}
	var limitErr *workloadOutputLimitError
	if !errors.As(err, &limitErr) || limitErr.Limit != limit {
		t.Fatalf("error=%v want %d-byte workloadOutputLimitError", err, limit)
	}
	assertHelperTerminated(t, childPIDFile)
	data, readErr := os.ReadFile(sessionDir + "/workloads/run/phase_1.log")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.HasSuffix(string(data), workloadTruncationMarker(limit)) {
		t.Fatalf("combined cleanup log lacks truncation marker: %q", data)
	}
}

func TestRunCommandsKillsIgnoringDescendantAfterEarlyExit(t *testing.T) {
	starter, childPIDFile := configureWorkloadGroupHelper(t)
	err := runCommandsWithLifecycle(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{{os.Args[0], "-test.run=^TestWorkloadGroupEarlyExitHelper$"}},
		5*time.Second,
		0,
		nil,
		starter,
		100*time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "exited successfully") {
		t.Fatalf("early exit was accepted: %v", err)
	}
	assertHelperTerminated(t, childPIDFile)
}

func TestRunCommandsKillsIgnoringDescendantAfterSiblingEarlyExit(t *testing.T) {
	starter, childPIDFile := configureWorkloadGroupHelper(t)
	err := runCommandsWithLifecycle(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{
			{os.Args[0], "-test.run=^TestWorkloadGroupLeaderHelper$"},
			{"/usr/bin/true"},
		},
		5*time.Second,
		0,
		nil,
		starter,
		100*time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "exited successfully") {
		t.Fatalf("sibling early exit was accepted: %v", err)
	}
	assertHelperTerminated(t, childPIDFile)
}

func configureWorkloadGroupHelper(t *testing.T) (workloadStarter, string) {
	t.Helper()
	tempDir := t.TempDir()
	leaderPIDFile := tempDir + "/leader.pid"
	childPIDFile := tempDir + "/child.pid"
	t.Setenv(workloadGroupHelperEnvironment, "1")
	t.Setenv(workloadGroupLeaderPIDFile, leaderPIDFile)
	t.Setenv(workloadGroupChildPIDFile, childPIDFile)
	t.Cleanup(func() {
		killHelperFromFile(leaderPIDFile)
		killHelperFromFile(childPIDFile)
	})

	start := func(
		ctx context.Context,
		configuredNice int,
		name string,
		args ...string,
	) (*exec.Cmd, io.ReadCloser, io.ReadCloser, time.Time, error) {
		cmd, stdout, stderr, startedAt, err := priority.StartNormalizedAt(
			ctx,
			configuredNice,
			name,
			args...,
		)
		if err != nil {
			return nil, nil, nil, time.Time{}, err
		}
		if _, readyErr := waitForHelperPID(childPIDFile, 3*time.Second); readyErr != nil {
			_ = execx.StopGroup(cmd, 100*time.Millisecond)
			_ = stdout.Close()
			_ = stderr.Close()
			return nil, nil, nil, time.Time{}, readyErr
		}
		return cmd, stdout, stderr, startedAt, nil
	}
	return start, childPIDFile
}

func writeHelperPID(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("helper PID path is empty")
	}
	return os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600)
}

func waitForHelperPID(path string, timeout time.Duration) (int, error) {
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
	return 0, fmt.Errorf("helper PID was not written to %s", path)
}

func assertHelperTerminated(t *testing.T, path string) {
	t.Helper()
	pid, err := waitForHelperPID(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err = syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) || helperIsZombie(pid) {
			return
		}
		if err != nil {
			t.Fatalf("check descendant PID %d: %v", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("SIGTERM-ignoring descendant PID %d survived cancellation", pid)
}

func helperIsZombie(pid int) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	value, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	closing := strings.LastIndexByte(string(value), ')')
	if closing < 0 {
		return false
	}
	fields := strings.Fields(string(value[closing+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}

func killHelperFromFile(path string) {
	pid, err := waitForHelperPID(path, 100*time.Millisecond)
	if err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
