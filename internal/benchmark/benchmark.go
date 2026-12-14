// Package benchmark implements validated, cancellable benchmark state machines.
package benchmark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/nativebin"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/priority"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

// Phase is one bounded benchmark workload.
type Phase struct {
	Name, Kind, Profile string
	Duration            time.Duration
	MemoryMB            int
	Components          []string
	RunID               string
}

// Plan is a validated sequence of phases.
type Plan struct {
	Name, RequiredPowerSource string
	Phases                    []Phase
}

// Options controls native build locations and test customization.
type Options struct {
	NativeDir, BinDir string
	ExtremeDuration   time.Duration
	MemoryMB          int
	GPUProfile        string
	ProcessNice       int
}

// Monitor is the narrow benchmark-facing monitor contract. Depending on an
// interface keeps the controller unit-testable and avoids coupling workload
// execution to collector implementation details.
type Monitor interface {
	LastSample() *model.PowerSample
	Session() model.Session
	SessionDir() string
	SetPhase(string)
	FlushPending() error
	WriteTestRun(model.TestRun) error
}

// Controller runs one plan at a time and publishes progress.
type priorityReporter func(model.BenchmarkPriorityObservation)

type controllerDependencies struct {
	buildNative    func(context.Context, string, string) error
	acquireLock    func(string) (func(), error)
	runWorkload    func(context.Context, string, Phase, Options, priorityReporter) error
	startSleepLock func(context.Context) (func(), error)
	cleanupTimeout time.Duration
	phaseGrace     func(time.Duration) time.Duration
	now            func() time.Time
}

const (
	minimumPhaseCompletionGrace = 30 * time.Second
	maximumPhaseCompletionGrace = 2 * time.Minute
	workloadCleanupTimeout      = 10 * time.Second
	workloadTerminationGrace    = 3 * time.Second
	earlyExitTolerance          = 250 * time.Millisecond
	maxWorkloadLogBytes         = int64(16 << 20)
)

func phaseCompletionGrace(duration time.Duration) time.Duration {
	grace := duration / 10
	switch {
	case grace < minimumPhaseCompletionGrace:
		return minimumPhaseCompletionGrace
	case grace > maximumPhaseCompletionGrace:
		return maximumPhaseCompletionGrace
	default:
		return grace
	}
}

func defaultControllerDependencies() controllerDependencies {
	return controllerDependencies{
		buildNative: EnsureNative,
		acquireLock: acquireLock,
		runWorkload: runWorkload,
		phaseGrace:  phaseCompletionGrace,
		startSleepLock: func(ctx context.Context) (func(), error) {
			cmd, err := startCaffeinate(ctx)
			if err != nil {
				return nil, err
			}
			return func() { stopCaffeinate(cmd) }, nil
		},
		now: time.Now,
	}
}

type Controller struct {
	manager     Monitor
	deps        controllerDependencies
	runMu       sync.Mutex
	runSequence uint64
	mu          sync.RWMutex
	progress    model.BenchmarkProgress
	updates     chan model.BenchmarkProgress
}

func New(manager Monitor) *Controller {
	return newController(manager, defaultControllerDependencies())
}

func newController(manager Monitor, deps controllerDependencies) *Controller {
	if deps.cleanupTimeout <= 0 {
		deps.cleanupTimeout = workloadCleanupTimeout
	}
	if deps.phaseGrace == nil {
		deps.phaseGrace = phaseCompletionGrace
	}
	return &Controller{
		manager: manager,
		deps:    deps,
		updates: make(chan model.BenchmarkProgress, 16),
	}
}
func (c *Controller) Updates() <-chan model.BenchmarkProgress { return c.updates }
func (c *Controller) Progress() model.BenchmarkProgress {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.progress
}
func (c *Controller) set(p model.BenchmarkProgress) {
	c.mu.Lock()
	c.progress = p
	c.mu.Unlock()
	select {
	case c.updates <- p:
	default:
	}
}

func BatteryPlan() Plan {
	return Plan{
		Name:                "battery",
		RequiredPowerSource: "Battery Power",
		Phases: []Phase{
			{Name: "Idle baseline", Kind: "idle", Duration: 2 * time.Minute},
			{Name: "CPU stress", Kind: "cpu", Duration: 2 * time.Minute},
			{Name: "GPU stress", Kind: "gpu", Profile: "high", Duration: 2 * time.Minute},
			{Name: "Memory bandwidth", Kind: "memory", Duration: 2 * time.Minute},
			{Name: "Extreme CPU + GPU + memory", Kind: "extreme", Profile: "extreme", Duration: 3 * time.Minute, Components: []string{"cpu", "gpu", "memory"}},
		},
	}
}

func ACPlan() Plan {
	plan := BatteryPlan()
	plan.Name = "ac"
	plan.RequiredPowerSource = "AC Power"
	return plan
}

func ExtremePlan(d time.Duration) Plan {
	if d == 0 {
		d = 15 * time.Minute
	}
	return Plan{
		Name: "extreme",
		Phases: []Phase{{
			Name:       "Extreme soak",
			Kind:       "extreme",
			Profile:    "extreme",
			Duration:   d,
			Components: []string{"cpu", "gpu", "memory"},
		}},
	}
}

// Run validates the environment and executes one plan. The controller itself
// enforces single-run ownership so callers outside the HTTP engine cannot mix
// progress or workload processes by invoking Run concurrently.
func (c *Controller) Run(ctx context.Context, plan Plan, opts Options) (runErr error) {
	if ctx == nil {
		return errors.New("benchmark context must not be nil")
	}
	if c.manager == nil {
		return errors.New("benchmark requires a running monitor")
	}
	if err := ValidatePlan(plan, opts); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.runMu.TryLock() {
		return errors.New("benchmark controller already running")
	}
	defer c.runMu.Unlock()
	c.runSequence++
	planSequence := c.runSequence

	c.set(model.BenchmarkProgress{
		Running:    true,
		Plan:       plan.Name,
		PhaseCount: len(plan.Phases),
		Status:     "preparing",
	})
	defer func() {
		last := c.Progress()
		progress := model.BenchmarkProgress{
			Running:  false,
			Plan:     plan.Name,
			Status:   "complete",
			Priority: clonePriorityPointer(last.Priority),
		}
		switch {
		case runErr == nil:
			progress.Percent = 100
		case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded):
			progress.Status = "stopped"
			progress.Error = runErr.Error()
		default:
			progress.Status = "failed"
			progress.Error = runErr.Error()
		}
		c.manager.SetPhase("")
		c.set(progress)
	}()

	sample, err := waitForSample(ctx, c.manager, 15*time.Second)
	if err != nil {
		return err
	}
	if plan.RequiredPowerSource != "" && sample.Battery.PowerSource != plan.RequiredPowerSource {
		return fmt.Errorf(
			"benchmark %s requires %s, current source is %s",
			plan.Name,
			plan.RequiredPowerSource,
			sample.Battery.PowerSource,
		)
	}

	sessionDir := c.manager.SessionDir()
	if sessionDir == "" {
		return errors.New("benchmark session directory is unavailable")
	}
	release, err := c.deps.acquireLock(filepath.Join(sessionDir, "..", "benchmark.lock"))
	if err != nil {
		return fmt.Errorf("acquire benchmark lock: %w", err)
	}
	defer release()

	if err := c.deps.buildNative(ctx, opts.NativeDir, opts.BinDir); err != nil {
		return fmt.Errorf("prepare native workloads: %w", err)
	}
	releaseSleepLock, err := c.deps.startSleepLock(ctx)
	if err != nil {
		return fmt.Errorf("start sleep lock: %w", err)
	}
	defer releaseSleepLock()

	for index, originalPhase := range plan.Phases {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.manager.FlushPending(); err != nil {
			return fmt.Errorf("flush samples before benchmark phase %d: %w", index+1, err)
		}
		runID := fmt.Sprintf(
			"%s_%06d_%03d",
			c.deps.now().UTC().Format("20060102_150405.000000000"),
			planSequence,
			index+1,
		)
		phase := originalPhase
		phase.RunID = runID
		commands, commandErr := workloadCommands(phase, opts)
		if commandErr != nil {
			return commandErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		started := c.deps.now()
		testRun := model.TestRun{
			Schema:           version.TestRunSchema,
			ID:               runID,
			SessionID:        c.manager.Session().ID,
			Name:             phase.Name,
			Plan:             plan.Name,
			Phase:            phase.Name,
			Status:           "running",
			StartedAt:        started,
			RequestedSeconds: phase.Duration.Seconds(),
			Commands:         cloneCommands(commands),
			Metadata: map[string]string{
				"kind":       phase.Kind,
				"profile":    phase.Profile,
				"components": strings.Join(phase.Components, ","),
				"memory_mb":  strconv.Itoa(phase.MemoryMB),
			},
		}
		if err := c.manager.WriteTestRun(testRun); err != nil {
			return fmt.Errorf("record benchmark phase start: %w", err)
		}
		c.manager.SetPhase(phase.Name)
		priorityObservation, phaseErr := c.runPhase(ctx, plan, index, phase, opts)
		testRun.Priority = priorityObservation
		if flushErr := c.manager.FlushPending(); flushErr != nil {
			phaseErr = errors.Join(
				phaseErr,
				fmt.Errorf("flush samples after benchmark phase %d: %w", index+1, flushErr),
			)
		}
		testRun.EndedAt = c.deps.now()
		testRun.ActualSeconds = testRun.EndedAt.Sub(started).Seconds()
		switch {
		case phaseErr == nil:
			testRun.Status = "complete"
		case errors.Is(phaseErr, context.Canceled), errors.Is(phaseErr, context.DeadlineExceeded):
			testRun.Status = "stopped"
			testRun.Error = phaseErr.Error()
		default:
			testRun.Status = "failed"
			testRun.Error = phaseErr.Error()
		}
		writeErr := c.manager.WriteTestRun(testRun)
		c.manager.SetPhase("")
		if writeErr != nil {
			phaseErr = errors.Join(phaseErr, fmt.Errorf("record benchmark phase result: %w", writeErr))
		}
		if phaseErr != nil {
			return phaseErr
		}
	}
	return nil
}

func waitForSample(ctx context.Context, monitor Monitor, timeout time.Duration) (*model.PowerSample, error) {
	if sample := monitor.LastSample(); sample != nil {
		return sample, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("monitor has not produced a power sample")
		case <-ticker.C:
			if sample := monitor.LastSample(); sample != nil {
				return sample, nil
			}
		}
	}
}

func (c *Controller) runPhase(
	ctx context.Context,
	plan Plan,
	index int,
	phase Phase,
	opts Options,
) (*model.BenchmarkPriorityObservation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	phaseCtx, cancel := context.WithTimeout(ctx, phase.Duration+c.deps.phaseGrace(phase.Duration))
	defer cancel()
	started := c.deps.now()
	baseProgress := model.BenchmarkProgress{
		Running:       true,
		Plan:          plan.Name,
		Phase:         phase.Name,
		PhaseIndex:    index + 1,
		PhaseCount:    len(plan.Phases),
		PhaseStarted:  started,
		PhaseDuration: phase.Duration.Seconds(),
		Status:        "running",
	}
	c.set(baseProgress)

	done := make(chan error, 1)
	priorityUpdates := make(chan model.BenchmarkPriorityObservation, 1)
	reportPriority := func(value model.BenchmarkPriorityObservation) {
		select {
		case priorityUpdates <- clonePriorityObservation(value):
		default:
			select {
			case <-priorityUpdates:
			default:
			}
			select {
			case priorityUpdates <- clonePriorityObservation(value):
			default:
			}
		}
	}
	go func() {
		done <- c.deps.runWorkload(
			phaseCtx,
			c.manager.SessionDir(),
			phase,
			opts,
			reportPriority,
		)
	}()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var observed *model.BenchmarkPriorityObservation
	updateProgress := func(now time.Time) {
		elapsed := now.Sub(started).Seconds()
		remaining := mathMax(0, phase.Duration.Seconds()-elapsed)
		percent := mathMin(100, elapsed/phase.Duration.Seconds()*100)
		progress := baseProgress
		progress.Elapsed = elapsed
		progress.Remaining = remaining
		progress.Percent = percent
		progress.Priority = clonePriorityPointer(observed)
		c.set(progress)
	}
	drainPriority := func() {
		for {
			select {
			case value := <-priorityUpdates:
				copyValue := clonePriorityObservation(value)
				observed = &copyValue
			default:
				return
			}
		}
	}
	finish := func(err error) (*model.BenchmarkPriorityObservation, error) {
		drainPriority()
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
			if cause := context.Cause(ctx); !errors.Is(err, cause) {
				err = errors.Join(err, cause)
			}
		}
		return clonePriorityPointer(observed), err
	}

	for {
		select {
		case value := <-priorityUpdates:
			copyValue := clonePriorityObservation(value)
			observed = &copyValue
			updateProgress(time.Now())
		case err := <-done:
			return finish(err)
		case <-phaseCtx.Done():
			// Only the worker can establish completion of its Wait, group
			// cancellation and log cleanup. A slow finalizer may follow a
			// natural exit, so the phase deadline alone cannot classify it.
			timer := time.NewTimer(c.deps.cleanupTimeout)
			defer timer.Stop()
			select {
			case err := <-done:
				return finish(err)
			case <-timer.C:
				p := c.Progress()
				p.Error = "workload cleanup exceeded waiting deadline; still waiting"
				c.set(p)
				err := <-done
				if err != nil || ctx.Err() != nil {
					err = errors.Join(err, errors.New("workload cleanup exceeded waiting deadline"))
				}
				return finish(err)
			}
		case now := <-ticker.C:
			updateProgress(now)
		}
	}
}

func clonePriorityObservation(value model.BenchmarkPriorityObservation) model.BenchmarkPriorityObservation {
	value.Workloads = append([]model.ProcessPriorityObservation(nil), value.Workloads...)
	value.Errors = append([]string(nil), value.Errors...)
	return value
}

func clonePriorityPointer(value *model.BenchmarkPriorityObservation) *model.BenchmarkPriorityObservation {
	if value == nil {
		return nil
	}
	copyValue := clonePriorityObservation(*value)
	return &copyValue
}

// MaxMemoryMB is an argument limit in MiB, independent of installed RAM.
const MaxMemoryMB = 262144

// ValidatePlan checks every phase and its effective arguments without starting work.
func ValidatePlan(plan Plan, opts Options) error {
	if strings.TrimSpace(plan.Name) == "" {
		return errors.New("benchmark plan name is required")
	}
	if len(plan.Phases) == 0 {
		return errors.New("benchmark plan has no phases")
	}
	for index, phase := range plan.Phases {
		if err := validatePhase(phase, opts); err != nil {
			return fmt.Errorf("validate phase %d (%s): %w", index+1, phase.Name, err)
		}
	}
	return nil
}

func validGPUProfile(profile string) bool {
	return profile == "normal" || profile == "high" || profile == "extreme"
}

func validatePhase(p Phase, opts Options) error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("phase name is required")
	}
	if p.Duration < time.Second || p.Duration > 24*time.Hour {
		return fmt.Errorf("invalid phase duration: %s", p.Duration)
	}
	if p.MemoryMB < 0 || p.MemoryMB > MaxMemoryMB {
		return fmt.Errorf("invalid phase memory allocation: %d MiB", p.MemoryMB)
	}
	if p.Profile != "" && !validGPUProfile(p.Profile) {
		return fmt.Errorf("unsupported GPU profile %q", p.Profile)
	}

	switch p.Kind {
	case "idle", "cpu", "gpu", "memory", "extreme", "combined":
	default:
		return fmt.Errorf("unsupported phase kind %q", p.Kind)
	}

	seen := make(map[string]bool, len(p.Components))
	for _, component := range p.Components {
		switch component {
		case "cpu", "gpu", "memory":
		default:
			return fmt.Errorf("unsupported workload component %q", component)
		}
		if seen[component] {
			return fmt.Errorf("duplicate workload component %q", component)
		}
		seen[component] = true
	}
	if p.Kind == "combined" && len(p.Components) < 2 {
		return errors.New("combined phase requires at least two components")
	}
	if p.Kind == "idle" && len(p.Components) > 0 {
		return errors.New("idle phase cannot define workload components")
	}
	_, err := workloadCommands(p, opts)
	return err
}

func runWorkload(
	ctx context.Context,
	sessionDir string,
	phase Phase,
	opts Options,
	reportPriority priorityReporter,
) error {
	if phase.Kind == "idle" {
		if reportPriority != nil {
			reportPriority(capturePriorityObservation(opts.ProcessNice, nil))
		}
		timer := time.NewTimer(phase.Duration)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	commands, err := workloadCommands(phase, opts)
	if err != nil {
		return err
	}
	return runCommands(
		ctx,
		sessionDir,
		phase.RunID,
		phase.Name,
		commands,
		phase.Duration,
		opts.ProcessNice,
		reportPriority,
	)
}

func workloadCommands(phase Phase, opts Options) ([][]string, error) {
	if phase.Kind == "idle" {
		return nil, nil
	}
	bin := opts.BinDir
	if bin == "" {
		bin = "bin/native"
	}
	seconds := strconv.FormatFloat(phase.Duration.Seconds(), 'f', -1, 64)
	memory := phase.MemoryMB
	if memory == 0 {
		memory = opts.MemoryMB
	}
	profile := phase.Profile
	if profile == "" {
		profile = opts.GPUProfile
	}
	if profile == "" {
		profile = "high"
	}

	components := append([]string(nil), phase.Components...)
	if len(components) == 0 {
		switch phase.Kind {
		case "cpu", "gpu", "memory":
			components = []string{phase.Kind}
		case "extreme":
			components = []string{"cpu", "gpu", "memory"}
			if phase.Profile == "" {
				profile = "extreme"
			}
		case "combined":
			return nil, errors.New("combined workload has no components")
		default:
			return nil, fmt.Errorf("unsupported workload kind %q", phase.Kind)
		}
	}

	commands := make([][]string, 0, len(components))
	for _, component := range components {
		switch component {
		case "cpu":
			commands = append(commands, []string{filepath.Join(bin, "cpu_stress"), seconds})
		case "gpu":
			if !validGPUProfile(profile) {
				return nil, fmt.Errorf("unsupported GPU profile %q", profile)
			}
			commands = append(commands, []string{filepath.Join(bin, "gpu_stress"), seconds, profile})
		case "memory":
			if memory != 0 && (memory < 128 || memory > MaxMemoryMB) {
				return nil, fmt.Errorf("memory allocation must be zero or 128–%d MiB", MaxMemoryMB)
			}
			args := []string{filepath.Join(bin, "memory_stress"), seconds}
			if memory > 0 {
				args = append(args, strconv.Itoa(memory))
			}
			commands = append(commands, args)
		default:
			return nil, fmt.Errorf("unsupported workload component %q", component)
		}
	}
	if len(commands) == 0 {
		return nil, errors.New("workload produced no commands")
	}
	return commands, nil
}

func cloneCommands(commands [][]string) [][]string {
	if commands == nil {
		return nil
	}
	copyValue := make([][]string, len(commands))
	for index, command := range commands {
		copyValue[index] = append([]string(nil), command...)
	}
	return copyValue
}

type workloadOutputLimitError struct {
	Label string
	Limit int64
}

func (e *workloadOutputLimitError) Error() string {
	return fmt.Sprintf(
		"workload %s output exceeded %d bytes and was truncated",
		e.Label,
		e.Limit,
	)
}

type cappedLogWriter struct {
	mu        sync.Mutex
	w         io.Writer
	limit     int64
	written   int64
	truncated bool
	err       error
}

func newCappedLogWriter(writer io.Writer, limit int64) *cappedLogWriter {
	return &cappedLogWriter{w: writer, limit: limit}
}

// Write retains a bounded prefix but always reports the complete input as
// consumed. This keeps stdout and stderr draining after the cap or a log write
// failure so a noisy workload cannot block on a full pipe.
func (w *cappedLogWriter) Write(value []byte) (int, error) {
	original := len(value)
	w.mu.Lock()
	defer w.mu.Unlock()
	if original == 0 || w.err != nil {
		return original, nil
	}
	remaining := w.limit - w.written
	if remaining <= 0 {
		w.truncated = true
		return original, nil
	}
	retained := original
	if int64(retained) > remaining {
		retained = int(remaining)
		w.truncated = true
	}
	written, err := w.w.Write(value[:retained])
	w.written += int64(written)
	switch {
	case err != nil:
		w.err = err
	case written != retained:
		w.err = io.ErrShortWrite
	}
	return original, nil
}

func (w *cappedLogWriter) state() (written int64, truncated bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written, w.truncated, w.err
}

type workloadProcess struct {
	label     string
	cmd       *exec.Cmd
	log       *os.File
	writer    *cappedLogWriter
	startedAt time.Time
	copy      sync.WaitGroup
	err       chan error
}

type workloadWaitResult struct {
	label           string
	err             error
	elapsed         time.Duration
	contextEnded    bool
	runContextEnded bool
}

type workloadStarter func(
	context.Context,
	int,
	string,
	...string,
) (*exec.Cmd, io.ReadCloser, io.ReadCloser, time.Time, error)

func runCommands(
	ctx context.Context,
	sessionDir, runID, name string,
	commands [][]string,
	expectedDuration time.Duration,
	processNice int,
	reportPriority priorityReporter,
) error {
	return runCommandsWithLifecycle(
		ctx,
		sessionDir,
		runID,
		name,
		commands,
		expectedDuration,
		processNice,
		reportPriority,
		priority.StartNormalizedAt,
		workloadTerminationGrace,
	)
}

func runCommandsWithLifecycle(
	ctx context.Context,
	sessionDir, runID, name string,
	commands [][]string,
	expectedDuration time.Duration,
	processNice int,
	reportPriority priorityReporter,
	start workloadStarter,
	terminationGrace time.Duration,
) error {
	return runCommandsWithLifecycleAndLogLimit(
		ctx,
		sessionDir,
		runID,
		name,
		commands,
		expectedDuration,
		processNice,
		reportPriority,
		start,
		terminationGrace,
		maxWorkloadLogBytes,
	)
}

func runCommandsWithLifecycleAndLogLimit(
	ctx context.Context,
	sessionDir, runID, name string,
	commands [][]string,
	expectedDuration time.Duration,
	processNice int,
	reportPriority priorityReporter,
	start workloadStarter,
	terminationGrace time.Duration,
	logLimit int64,
) error {
	if ctx == nil {
		return errors.New("workload context must not be nil")
	}
	if len(commands) == 0 {
		return errors.New("no workload commands")
	}
	if strings.TrimSpace(runID) == "" {
		return errors.New("workload run ID is required")
	}
	if expectedDuration <= 0 {
		return errors.New("workload expected duration must be positive")
	}
	if logLimit <= 0 {
		return errors.New("workload log limit must be positive")
	}
	logDir := filepath.Join(sessionDir, "workloads", stringsMap(runID))
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return fmt.Errorf("create workload log directory: %w", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	processes := make([]*workloadProcess, 0, len(commands))
	waits := make(chan workloadWaitResult, len(commands))
	terminateStarted := func() {
		started := make([]*exec.Cmd, 0, len(processes))
		for _, process := range processes {
			started = append(started, process.cmd)
		}
		execx.TerminateProcessGroups(started, terminationGrace)
	}
	cleanupStarted := func() error {
		cancel()
		terminateStarted()
		var cleanupErr error
		for range processes {
			waited := <-waits
			if shouldRecordWorkloadWait(waited.err, waited.runContextEnded) {
				cleanupErr = errors.Join(
					cleanupErr,
					fmt.Errorf("stop %s: %w", waited.label, waited.err),
				)
			}
		}
		for _, process := range processes {
			cleanupErr = errors.Join(cleanupErr, finalizeWorkloadLog(process))
		}
		return cleanupErr
	}

	safeName := stringsMap(name)
	for index, args := range commands {
		if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
			return errors.Join(
				fmt.Errorf("workload command %d is empty", index+1),
				cleanupStarted(),
			)
		}
		logPath := filepath.Join(logDir, fmt.Sprintf("%s_%d.log", safeName, index+1))
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return errors.Join(
				fmt.Errorf("create workload log %s: %w", logPath, err),
				cleanupStarted(),
			)
		}
		cmd, stdout, stderr, startedAt, err := start(
			runCtx,
			processNice,
			args[0],
			args[1:]...,
		)
		if err != nil {
			closeErr := logFile.Close()
			return errors.Join(
				fmt.Errorf("start workload %q: %w", args[0], err),
				closeErr,
				cleanupStarted(),
			)
		}
		process := &workloadProcess{
			label:     fmt.Sprintf("%s[%d]", filepath.Base(args[0]), index+1),
			cmd:       cmd,
			log:       logFile,
			writer:    newCappedLogWriter(logFile, logLimit),
			startedAt: startedAt,
			err:       make(chan error, 2),
		}
		process.copy.Add(2)
		go func() {
			defer process.copy.Done()
			_, copyErr := io.Copy(process.writer, stdout)
			process.err <- copyErr
		}()
		go func() {
			defer process.copy.Done()
			_, copyErr := io.Copy(process.writer, stderr)
			process.err <- copyErr
		}()
		processes = append(processes, process)
		go func(process *workloadProcess) {
			waitErr := process.cmd.Wait()
			waits <- workloadWaitResult{
				label:           process.label,
				err:             waitErr,
				elapsed:         time.Since(process.startedAt),
				contextEnded:    ctx.Err() != nil,
				runContextEnded: runCtx.Err() != nil,
			}
		}(process)
	}
	shutdownStop := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-runCtx.Done():
			terminateStarted()
		case <-shutdownStop:
		}
	}()
	if reportPriority != nil {
		reportPriority(capturePriorityObservation(processNice, processes))
	}

	var result error
	contextEndedBeforeAllExited := false
	for range processes {
		waited := <-waits
		contextEndedBeforeAllExited = contextEndedBeforeAllExited || waited.contextEnded
		if shouldRecordWorkloadWait(waited.err, waited.runContextEnded) {
			result = errors.Join(result, fmt.Errorf("workload %s: %w", waited.label, waited.err))
			cancel()
		} else if workloadExitedTooEarly(
			waited.err,
			waited.contextEnded,
			waited.runContextEnded,
			waited.elapsed,
			expectedDuration,
		) {
			result = errors.Join(
				result,
				fmt.Errorf(
					"workload %s exited successfully after %s; expected at least %s",
					waited.label,
					waited.elapsed.Round(time.Millisecond),
					(expectedDuration-earlyExitTolerance).Round(time.Millisecond),
				),
			)
			cancel()
		}
	}
	if runCtx.Err() == nil {
		close(shutdownStop)
	}
	<-shutdownDone
	for _, process := range processes {
		result = errors.Join(result, finalizeWorkloadLog(process))
	}
	return finalizeWorkloadResult(ctx.Err(), contextEndedBeforeAllExited, result)
}

func finalizeWorkloadLog(process *workloadProcess) error {
	process.copy.Wait()
	close(process.err)
	var result error
	for copyErr := range process.err {
		if copyErr != nil && !errors.Is(copyErr, os.ErrClosed) {
			result = errors.Join(result, fmt.Errorf("copy %s output: %w", process.label, copyErr))
		}
	}
	_, truncated, writeErr := process.writer.state()
	if writeErr != nil {
		result = errors.Join(result, fmt.Errorf("write %s log: %w", process.label, writeErr))
	}
	if truncated {
		marker := workloadTruncationMarker(process.writer.limit)
		if _, err := io.WriteString(process.log, marker); err != nil {
			result = errors.Join(result, fmt.Errorf("write %s truncation marker: %w", process.label, err))
		}
		result = errors.Join(result, &workloadOutputLimitError{
			Label: process.label,
			Limit: process.writer.limit,
		})
	}
	if syncErr := process.log.Sync(); syncErr != nil {
		result = errors.Join(result, fmt.Errorf("sync %s log: %w", process.label, syncErr))
	}
	if closeErr := process.log.Close(); closeErr != nil {
		result = errors.Join(result, fmt.Errorf("close %s log: %w", process.label, closeErr))
	}
	return result
}

func workloadTruncationMarker(limit int64) string {
	return fmt.Sprintf(
		"\n[MacPowerLab: workload output truncated after %d bytes; remaining stdout/stderr discarded]\n",
		limit,
	)
}

func workloadExitedTooEarly(
	waitErr error,
	contextEnded, runContextEnded bool,
	elapsed, expected time.Duration,
) bool {
	if waitErr != nil || contextEnded || runContextEnded || expected <= earlyExitTolerance {
		return false
	}
	return elapsed < expected-earlyExitTolerance
}

func shouldRecordWorkloadWait(waitErr error, runContextEnded bool) bool {
	return waitErr != nil && !runContextEnded
}

func finalizeWorkloadResult(ctxErr error, contextEndedBeforeAllExited bool, result error) error {
	if contextEndedBeforeAllExited {
		return errors.Join(ctxErr, result)
	}
	return result
}

func capturePriorityObservation(
	configuredNice int,
	processes []*workloadProcess,
) model.BenchmarkPriorityObservation {
	observation := model.BenchmarkPriorityObservation{
		CapturedAt:            time.Now().UTC(),
		Supported:             runtime.GOOS == "darwin",
		RequestedBackendNice:  configuredNice,
		RequestedWorkloadNice: 0,
	}
	backendNice, err := priority.Current()
	if err != nil {
		observation.Errors = append(
			observation.Errors,
			"read backend nice: "+err.Error(),
		)
	} else {
		observation.ObservedBackendNice = backendNice
	}
	for _, process := range processes {
		if process == nil || process.cmd == nil || process.cmd.Process == nil {
			continue
		}
		pid := process.cmd.Process.Pid
		niceValue, err := priority.ForPID(pid)
		if err != nil {
			observation.Errors = append(
				observation.Errors,
				fmt.Sprintf("read %s PID %d nice: %v", process.label, pid, err),
			)
			continue
		}
		observation.Workloads = append(
			observation.Workloads,
			model.ProcessPriorityObservation{
				PID:   pid,
				Label: process.label,
				Nice:  niceValue,
			},
		)
	}
	return observation
}

var nativeWorkloadNames = []string{"cpu_stress", "memory_stress", "gpu_stress"}

type nativePublication struct {
	temporary string
	target    string
	backup    string
	newInfo   os.FileInfo
	oldInfo   os.FileInfo
	backedUp  bool
	published bool
}

// EnsureNative accepts validated prebuilt workloads or compiles a missing set.
// It never overwrites an existing set because signed app bundles ship their
// workloads inside immutable resources.
func EnsureNative(ctx context.Context, nativeDir, binDir string) error {
	nativeDir, binDir, err := nativeBuildPaths(ctx, nativeDir, binDir)
	if err != nil {
		return err
	}
	prebuilt := false
	for _, name := range nativeWorkloadNames {
		_, err := os.Lstat(filepath.Join(binDir, name))
		switch {
		case err == nil:
			prebuilt = true
		case errors.Is(err, os.ErrNotExist):
		default:
			return fmt.Errorf("inspect native workload %q: %w", name, err)
		}
	}
	if prebuilt {
		if err := validateNativeWorkloads(binDir); err != nil {
			return fmt.Errorf("invalid prebuilt native workloads; run macpowerlab build-native to replace them: %w", err)
		}
		return nil
	}
	return compileNative(ctx, nativeDir, binDir)
}

// BuildNative force-compiles deterministic CPU/memory/Metal workloads on macOS.
func BuildNative(ctx context.Context, nativeDir, binDir string) error {
	nativeDir, binDir, err := nativeBuildPaths(ctx, nativeDir, binDir)
	if err != nil {
		return err
	}
	return compileNative(ctx, nativeDir, binDir)
}

func nativeBuildPaths(ctx context.Context, nativeDir, binDir string) (string, string, error) {
	if ctx == nil {
		return "", "", errors.New("native build context must not be nil")
	}
	if runtime.GOOS != "darwin" {
		return "", "", errors.New("native benchmark workloads must be built on macOS")
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if nativeDir == "" {
		nativeDir = "native"
	}
	if binDir == "" {
		binDir = "bin/native"
	}
	return nativeDir, binDir, nil
}

func compileNative(ctx context.Context, nativeDir, binDir string) (retErr error) {
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("create native output directory: %w", err)
	}
	binInfo, err := os.Lstat(binDir)
	if err != nil {
		return fmt.Errorf("inspect native output directory: %w", err)
	}
	if !binInfo.IsDir() || binInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("native output path is not a physical directory")
	}
	parent := filepath.Dir(binDir)
	release, err := acquireLock(filepath.Join(parent, "."+filepath.Base(binDir)+".build.lock"))
	if err != nil {
		return fmt.Errorf("acquire native build lock: %w", err)
	}
	defer release()

	stagingDir, err := os.MkdirTemp(parent, "."+filepath.Base(binDir)+"-build-*")
	if err != nil {
		return fmt.Errorf("create native build staging directory: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(stagingDir)) }()

	deploymentTarget := "-mmacosx-version-min=" + version.MinimumMacOS
	jobs := [][]string{
		{"/usr/bin/clang", "-O3", deploymentTarget, "-pthread", filepath.Join(nativeDir, "cpu_stress.c"), "-lm", "-o", filepath.Join(stagingDir, "cpu_stress")},
		{"/usr/bin/clang", "-O3", deploymentTarget, filepath.Join(nativeDir, "memory_stress.c"), "-o", filepath.Join(stagingDir, "memory_stress")},
		{"/usr/bin/clang", "-O3", deploymentTarget, "-fobjc-arc", "-framework", "Foundation", "-framework", "Metal", filepath.Join(nativeDir, "gpu_stress.m"), "-o", filepath.Join(stagingDir, "gpu_stress")},
	}
	for _, j := range jobs {
		c, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err := execx.Run(c, 8<<20, j[0], j[1:]...)
		cancel()
		if err != nil {
			return fmt.Errorf("compile native workload %s: %w", filepath.Base(j[len(j)-1]), err)
		}
	}
	if err := validateNativeWorkloads(stagingDir); err != nil {
		return fmt.Errorf("validate compiled native workloads: %w", err)
	}
	if err := publishNativeWorkloads(binDir, stagingDir, binInfo, os.Rename); err != nil {
		return fmt.Errorf("publish compiled native workloads: %w", err)
	}
	return nil
}

func publishNativeWorkloads(
	binDir, stagingDir string,
	binInfo os.FileInfo,
	rename func(string, string) error,
) error {
	currentDir, err := os.Lstat(binDir)
	if err != nil || !currentDir.IsDir() || currentDir.Mode()&os.ModeSymlink != 0 || !os.SameFile(currentDir, binInfo) {
		return errors.Join(err, errors.New("native output directory changed during build"))
	}
	files := make([]nativePublication, len(nativeWorkloadNames))
	for index, name := range nativeWorkloadNames {
		file := &files[index]
		file.temporary = filepath.Join(stagingDir, name)
		file.target = filepath.Join(binDir, name)
		file.newInfo, err = os.Lstat(file.temporary)
		if err != nil || !file.newInfo.Mode().IsRegular() || file.newInfo.Mode()&os.ModeSymlink != 0 {
			return errors.Join(err, fmt.Errorf("temporary native workload %q is unsafe", name))
		}
		file.oldInfo, err = os.Lstat(file.target)
		if errors.Is(err, os.ErrNotExist) {
			file.oldInfo, err = nil, nil
		}
		if err != nil || file.oldInfo != nil && (!file.oldInfo.Mode().IsRegular() || file.oldInfo.Mode()&os.ModeSymlink != 0) {
			return errors.Join(err, fmt.Errorf("existing native workload %q is unsafe", name))
		}
	}

	backupDir, err := os.MkdirTemp(filepath.Dir(binDir), "."+filepath.Base(binDir)+"-backup-*")
	if err != nil {
		return fmt.Errorf("create native workload backup directory: %w", err)
	}
	rollback := func(cause error) error {
		var rollbackErr error
		for index := len(files) - 1; index >= 0; index-- {
			file := &files[index]
			if !file.published {
				continue
			}
			current, statErr := os.Lstat(file.target)
			if statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.newInfo) {
				rollbackErr = errors.Join(rollbackErr, statErr, fmt.Errorf("cannot safely withdraw native workload %q", filepath.Base(file.target)))
				continue
			}
			rollbackErr = errors.Join(rollbackErr, os.Remove(file.target))
		}
		for index := range files {
			file := &files[index]
			if !file.backedUp {
				continue
			}
			if _, statErr := os.Lstat(file.target); !errors.Is(statErr, os.ErrNotExist) {
				rollbackErr = errors.Join(rollbackErr, statErr, fmt.Errorf("cannot safely restore native workload %q", filepath.Base(file.target)))
				continue
			}
			rollbackErr = errors.Join(rollbackErr, rename(file.backup, file.target))
		}
		if rollbackErr == nil {
			rollbackErr = os.Remove(backupDir)
		} else {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("native workload backups retained in %q", backupDir))
		}
		return errors.Join(cause, rollbackErr)
	}

	for index := range files {
		file := &files[index]
		if file.oldInfo == nil {
			if _, statErr := os.Lstat(file.target); !errors.Is(statErr, os.ErrNotExist) {
				return rollback(errors.Join(statErr, fmt.Errorf("native workload %q appeared during build", filepath.Base(file.target))))
			}
			continue
		}
		current, statErr := os.Lstat(file.target)
		if statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.oldInfo) {
			return rollback(errors.Join(statErr, fmt.Errorf("native workload %q changed before publication", filepath.Base(file.target))))
		}
		file.backup = filepath.Join(backupDir, filepath.Base(file.target))
		if err := rename(file.target, file.backup); err != nil {
			return rollback(err)
		}
		file.backedUp = true
		moved, statErr := os.Lstat(file.backup)
		if statErr != nil || !moved.Mode().IsRegular() || !os.SameFile(moved, file.oldInfo) {
			return rollback(errors.Join(statErr, fmt.Errorf("native workload %q changed while backed up", filepath.Base(file.target))))
		}
	}
	for index := range files {
		file := &files[index]
		if _, statErr := os.Lstat(file.target); !errors.Is(statErr, os.ErrNotExist) {
			return rollback(errors.Join(statErr, fmt.Errorf("native workload target %q is not empty", filepath.Base(file.target))))
		}
		if err := rename(file.temporary, file.target); err != nil {
			return rollback(err)
		}
		file.published = true
		current, statErr := os.Lstat(file.target)
		if statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.newInfo) {
			return rollback(errors.Join(statErr, fmt.Errorf("native workload %q changed during publication", filepath.Base(file.target))))
		}
	}
	for index := range files {
		file := &files[index]
		if !file.backedUp {
			continue
		}
		current, statErr := os.Lstat(file.backup)
		if statErr != nil || !current.Mode().IsRegular() || !os.SameFile(current, file.oldInfo) {
			return errors.Join(statErr, fmt.Errorf("native workload backup %q changed identity", filepath.Base(file.backup)))
		}
		if err := os.Remove(file.backup); err != nil {
			return err
		}
	}
	if err := os.Remove(backupDir); err != nil {
		return err
	}
	return nil
}

func validateNativeWorkloads(binDir string) error {
	for _, name := range nativeWorkloadNames {
		if err := nativebin.ValidateMachOExecutable(filepath.Join(binDir, name), runtime.GOARCH, version.MinimumMacOS); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}
func startCaffeinate(ctx context.Context) (*exec.Cmd, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	if ctx == nil {
		return nil, errors.New("caffeinate context must not be nil")
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/caffeinate", "-dimsu")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start caffeinate sleep lock: %w", err)
	}
	return cmd, nil
}

func stopCaffeinate(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}
func stringsMap(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			out = append(out, r)
		} else {
			out = append(out, '_')
		}
	}
	return string(out)
}
func mathMin(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
func mathMax(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
