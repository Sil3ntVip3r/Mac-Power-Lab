// Package priority controls ordinary macOS process niceness. It deliberately
// does not expose real-time, deadline, or kernel scheduling policies.
package priority

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
)

const (
	MinimumNice = -5
	MaximumNice = 10
)

var processPriorityMu sync.Mutex

// ValidateNice enforces the product-supported ordinary nice range.
func ValidateNice(value int) error {
	if value < MinimumNice || value > MaximumNice {
		return fmt.Errorf("process nice must be between %d and %d: %d", MinimumNice, MaximumNice, value)
	}
	return nil
}

// Current returns the current process nice value after waiting for any
// in-flight benchmark normalization transition to complete.
func Current() (int, error) {
	processPriorityMu.Lock()
	defer processPriorityMu.Unlock()
	return processNice(0)
}

// ForPID returns one process's observed ordinary nice value. A PID must be
// positive; process 0 is reserved for Current.
func ForPID(pid int) (int, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("process PID must be positive: %d", pid)
	}
	processPriorityMu.Lock()
	defer processPriorityMu.Unlock()
	return processNice(pid)
}

// Set changes the current process's ordinary nice value on macOS. Other
// platforms validate and no-op so parser/report CI remains portable.
func Set(ctx context.Context, value int) error {
	if ctx == nil {
		return errors.New("priority context must not be nil")
	}
	if err := ValidateNice(value); err != nil {
		return err
	}
	processPriorityMu.Lock()
	defer processPriorityMu.Unlock()
	return setCurrent(ctx, value)
}

type setter func(context.Context, int) error
type starter func(context.Context, string, ...string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error)

// StartNormalized launches one benchmark child at ordinary nice 0 even when
// the backend itself is configured above or below zero. The process-wide
// priority transition is serialized and restored immediately after fork/exec.
func StartNormalized(
	ctx context.Context,
	configuredNice int,
	name string,
	args ...string,
) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
	cmd, stdout, stderr, _, err := StartNormalizedAt(ctx, configuredNice, name, args...)
	return cmd, stdout, stderr, err
}

// StartNormalizedAt is StartNormalized with the successful child start time.
// The timestamp is captured after fork/exec and before backend priority is
// restored, so callers can measure the child's full lifetime.
func StartNormalizedAt(
	ctx context.Context,
	configuredNice int,
	name string,
	args ...string,
) (*exec.Cmd, io.ReadCloser, io.ReadCloser, time.Time, error) {
	return startNormalizedAtWith(ctx, configuredNice, name, args, setCurrent, execx.Start, time.Now)
}

func startNormalizedWith(
	ctx context.Context,
	configuredNice int,
	name string,
	args []string,
	set setter,
	start starter,
) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
	cmd, stdout, stderr, _, err := startNormalizedAtWith(
		ctx,
		configuredNice,
		name,
		args,
		set,
		start,
		time.Now,
	)
	return cmd, stdout, stderr, err
}

func startNormalizedAtWith(
	ctx context.Context,
	configuredNice int,
	name string,
	args []string,
	set setter,
	start starter,
	now func() time.Time,
) (*exec.Cmd, io.ReadCloser, io.ReadCloser, time.Time, error) {
	if ctx == nil {
		return nil, nil, nil, time.Time{}, errors.New("priority context must not be nil")
	}
	if err := ValidateNice(configuredNice); err != nil {
		return nil, nil, nil, time.Time{}, err
	}
	if configuredNice == 0 {
		cmd, stdout, stderr, startErr := start(ctx, name, args...)
		if startErr != nil {
			return cmd, stdout, stderr, time.Time{}, startErr
		}
		return cmd, stdout, stderr, now(), nil
	}

	processPriorityMu.Lock()
	defer processPriorityMu.Unlock()
	if err := set(ctx, 0); err != nil {
		return nil, nil, nil, time.Time{}, fmt.Errorf("normalize backend priority for benchmark child: %w", err)
	}

	cmd, stdout, stderr, startErr := start(ctx, name, args...)
	startedAt := time.Time{}
	if startErr == nil {
		startedAt = now()
	}
	restoreCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	restoreErr := set(restoreCtx, configuredNice)
	cancel()
	if restoreErr == nil {
		return cmd, stdout, stderr, startedAt, startErr
	}

	if stdout != nil {
		_ = stdout.Close()
	}
	if stderr != nil {
		_ = stderr.Close()
	}
	if cmd != nil {
		_ = execx.StopGroup(cmd, time.Second)
	}
	return nil, nil, nil, time.Time{}, errors.Join(
		startErr,
		fmt.Errorf("restore configured backend priority %d: %w", configuredNice, restoreErr),
	)
}
