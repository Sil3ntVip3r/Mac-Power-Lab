package benchmark

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/priority"
)

func TestCatalogPlansAreValid(t *testing.T) {
	catalog := Catalog()
	if len(catalog) < 10 {
		t.Fatalf("catalog has %d entries; want at least 10", len(catalog))
	}
	seen := map[string]bool{}
	for _, definition := range catalog {
		if definition.ID == "" || definition.Name == "" || definition.Description == "" {
			t.Fatalf("incomplete definition: %+v", definition)
		}
		if seen[definition.ID] {
			t.Fatalf("duplicate benchmark ID %q", definition.ID)
		}
		seen[definition.ID] = true

		plan, err := PlanByID(definition.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Phases) == 0 {
			t.Fatalf("%s has no phases", definition.ID)
		}
		for _, phase := range plan.Phases {
			if err := validatePhase(phase, Options{}); err != nil {
				t.Fatalf("%s: %v", definition.ID, err)
			}
		}
	}
}

func TestAdjustablePlanDuration(t *testing.T) {
	plan, err := PlanByID("cpu", 7*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Phases[0].Duration; got != 7*time.Minute {
		t.Fatalf("duration=%s", got)
	}
	if ExtremePlan(0).Phases[0].Duration != 15*time.Minute {
		t.Fatal("default extreme duration")
	}
}

func TestCustomPlanArbitraryComponents(t *testing.T) {
	plan, err := CustomPlan(CustomSpec{
		DisplayName:         "CPU and memory",
		RequiredPowerSource: "battery",
		CPU:                 true,
		Memory:              true,
		GPUProfile:          "high",
		MemoryMB:            8192,
		WorkloadDuration:    3 * time.Minute,
		BaselineDuration:    time.Minute,
		CooldownDuration:    2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.RequiredPowerSource != "Battery Power" {
		t.Fatalf("power source=%q", plan.RequiredPowerSource)
	}
	if len(plan.Phases) != 3 {
		t.Fatalf("phases=%d", len(plan.Phases))
	}
	workload := plan.Phases[1]
	if workload.Kind != "combined" || len(workload.Components) != 2 || workload.MemoryMB != 8192 {
		t.Fatalf("workload=%+v", workload)
	}
	if err := validatePhase(workload, Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestCustomPlanRejectsNoWorkload(t *testing.T) {
	_, err := CustomPlan(CustomSpec{WorkloadDuration: time.Minute})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

type fakeMonitor struct {
	mu       sync.Mutex
	sample   *model.PowerSample
	session  model.Session
	dir      string
	phase    string
	runs     []model.TestRun
	writeErr error
	flushes  int
	flushErr error
}

func (f *fakeMonitor) LastSample() *model.PowerSample {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sample == nil {
		return nil
	}
	copyValue := *f.sample
	return &copyValue
}
func (f *fakeMonitor) Session() model.Session { return f.session }
func (f *fakeMonitor) SessionDir() string     { return f.dir }
func (f *fakeMonitor) SetPhase(value string) {
	f.mu.Lock()
	f.phase = value
	f.mu.Unlock()
}
func (f *fakeMonitor) FlushPending() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushes++
	return f.flushErr
}
func (f *fakeMonitor) WriteTestRun(value model.TestRun) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	f.runs = append(f.runs, value)
	return nil
}

func testControllerDependencies(workload func(context.Context, string, Phase, Options) error) controllerDependencies {
	return controllerDependencies{
		buildNative: func(context.Context, string, string) error { return nil },
		acquireLock: func(string) (func(), error) { return func() {}, nil },
		runWorkload: func(
			ctx context.Context,
			dir string,
			phase Phase,
			opts Options,
			_ priorityReporter,
		) error {
			return workload(ctx, dir, phase, opts)
		},
		startSleepLock: func(context.Context) (func(), error) { return func() {}, nil },
		now:            time.Now,
	}
}

func TestControllerPersistsObservedBenchmarkPriority(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	controller := newController(
		monitor,
		controllerDependencies{
			buildNative: func(context.Context, string, string) error { return nil },
			acquireLock: func(string) (func(), error) { return func() {}, nil },
			runWorkload: func(
				_ context.Context,
				_ string,
				_ Phase,
				_ Options,
				report priorityReporter,
			) error {
				report(model.BenchmarkPriorityObservation{
					CapturedAt:            time.Now(),
					Supported:             true,
					RequestedBackendNice:  -5,
					ObservedBackendNice:   -5,
					RequestedWorkloadNice: 0,
					Workloads: []model.ProcessPriorityObservation{{
						PID:   123,
						Label: "cpu_stress[1]",
						Nice:  0,
					}},
				})
				return nil
			},
			startSleepLock: func(context.Context) (func(), error) { return func() {}, nil },
			now:            time.Now,
		},
	)
	if err := controller.Run(
		context.Background(),
		Plan{Name: "test", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}},
		Options{ProcessNice: -5},
	); err != nil {
		t.Fatal(err)
	}
	if len(monitor.runs) != 2 {
		t.Fatalf("runs=%+v", monitor.runs)
	}
	priority := monitor.runs[1].Priority
	if priority == nil || priority.ObservedBackendNice != -5 || len(priority.Workloads) != 1 || priority.Workloads[0].Nice != 0 {
		t.Fatalf("priority=%+v", priority)
	}
	progress := controller.Progress()
	if progress.Priority == nil || progress.Priority.ObservedBackendNice != -5 || progress.Priority.Workloads[0].Nice != 0 {
		t.Fatalf("progress priority=%+v", progress.Priority)
	}
}

func TestControllerReportsFailedInsteadOfComplete(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	expected := errors.New("workload failed")
	controller := newController(
		monitor,
		testControllerDependencies(func(context.Context, string, Phase, Options) error {
			return expected
		}),
	)
	err := controller.Run(
		context.Background(),
		Plan{Name: "test", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}},
		Options{},
	)
	if !errors.Is(err, expected) {
		t.Fatalf("err=%v", err)
	}
	progress := controller.Progress()
	if progress.Running || progress.Status != "failed" || progress.Error == "" {
		t.Fatalf("progress=%+v", progress)
	}
	if len(monitor.runs) != 2 || monitor.runs[1].Status != "failed" {
		t.Fatalf("runs=%+v", monitor.runs)
	}
}

func TestControllerPropagatesTestRunWriteError(t *testing.T) {
	monitor := &fakeMonitor{
		sample:   &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session:  model.Session{ID: "session"},
		dir:      t.TempDir(),
		writeErr: errors.New("disk full"),
	}
	controller := newController(
		monitor,
		testControllerDependencies(func(context.Context, string, Phase, Options) error {
			t.Fatal("workload must not start when run metadata cannot be persisted")
			return nil
		}),
	)
	err := controller.Run(
		context.Background(),
		Plan{Name: "test", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}},
		Options{},
	)
	if err == nil || !strings.Contains(err.Error(), "record benchmark phase start") {
		t.Fatalf("err=%v", err)
	}
}

func TestControllerCancellationPublishesStopped(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	started := make(chan struct{})
	controller := newController(
		monitor,
		testControllerDependencies(func(ctx context.Context, _ string, _ Phase, _ Options) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}),
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- controller.Run(
			ctx,
			Plan{Name: "test", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Minute}}},
			Options{},
		)
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	progress := controller.Progress()
	if progress.Running || progress.Status != "stopped" {
		t.Fatalf("progress=%+v", progress)
	}
}

func TestControllerRejectsConcurrentRun(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	started := make(chan struct{})
	release := make(chan struct{})
	controller := newController(monitor, testControllerDependencies(func(context.Context, string, Phase, Options) error {
		close(started)
		<-release
		return nil
	}))
	first := make(chan error, 1)
	go func() {
		first <- controller.Run(context.Background(), Plan{Name: "one", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}}, Options{})
	}()
	<-started
	if err := controller.Run(context.Background(), Plan{Name: "two", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}}, Options{}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("err=%v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

func TestPreparationFailurePublishesFailedProgress(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	deps := testControllerDependencies(func(context.Context, string, Phase, Options) error { return nil })
	deps.buildNative = func(context.Context, string, string) error { return errors.New("compiler missing") }
	controller := newController(monitor, deps)
	err := controller.Run(context.Background(), Plan{Name: "test", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}}, Options{})
	if err == nil {
		t.Fatal("expected preparation failure")
	}
	progress := controller.Progress()
	if progress.Status != "failed" || progress.Running || !strings.Contains(progress.Error, "compiler missing") {
		t.Fatalf("progress=%+v", progress)
	}
}

func TestWorkloadCommandsAreRecordedAndRunIDIsUniqueLogNamespace(t *testing.T) {
	phase := Phase{Name: "CPU", Kind: "cpu", Duration: 5 * time.Second, RunID: "run-1"}
	commands, err := workloadCommands(phase, Options{BinDir: "/tmp/bin"})
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0][0] != "/tmp/bin/cpu_stress" || commands[0][1] != "5" {
		t.Fatalf("commands=%v", commands)
	}
}

func TestWorkloadCommandsPreserveFractionalSeconds(t *testing.T) {
	phase := Phase{Name: "CPU", Kind: "cpu", Duration: 1500 * time.Millisecond, RunID: "run-1"}
	commands, err := workloadCommands(phase, Options{BinDir: "/tmp/bin"})
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0][1] != "1.5" {
		t.Fatalf("commands=%v want fractional duration argument 1.5", commands)
	}
}

func TestControllerFlushesSamplesAroundEveryPhase(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	controller := newController(
		monitor,
		testControllerDependencies(func(context.Context, string, Phase, Options) error {
			return nil
		}),
	)
	plan := Plan{Name: "test", Phases: []Phase{
		{Name: "one", Kind: "cpu", Duration: time.Second},
		{Name: "two", Kind: "gpu", Duration: time.Second},
	}}
	if err := controller.Run(context.Background(), plan, Options{}); err != nil {
		t.Fatal(err)
	}
	monitor.mu.Lock()
	flushes := monitor.flushes
	phase := monitor.phase
	monitor.mu.Unlock()
	if flushes != 4 {
		t.Fatalf("flushes=%d want=4", flushes)
	}
	if phase != "" {
		t.Fatalf("phase=%q want empty", phase)
	}
}

func TestControllerDoesNotTransitionPhaseWhenBoundaryFlushFails(t *testing.T) {
	monitor := &fakeMonitor{
		sample:   &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session:  model.Session{ID: "session"},
		dir:      t.TempDir(),
		flushErr: errors.New("disk full"),
	}
	controller := newController(
		monitor,
		testControllerDependencies(func(context.Context, string, Phase, Options) error {
			t.Fatal("workload started after boundary flush failed")
			return nil
		}),
	)
	err := controller.Run(
		context.Background(),
		Plan{Name: "test", Phases: []Phase{{Name: "phase", Kind: "cpu", Duration: time.Second}}},
		Options{},
	)
	if err == nil || !strings.Contains(err.Error(), "flush samples before") {
		t.Fatalf("err=%v", err)
	}
}

func TestPhaseCompletionGraceScalesAndStaysBounded(t *testing.T) {
	tests := []struct {
		name     string
		duration time.Duration
		want     time.Duration
	}{
		{name: "short", duration: time.Second, want: 30 * time.Second},
		{name: "extreme soak", duration: 10 * time.Minute, want: time.Minute},
		{name: "bounded", duration: 24 * time.Hour, want: 2 * time.Minute},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := phaseCompletionGrace(test.duration); got != test.want {
				t.Fatalf("phaseCompletionGrace(%s)=%s want=%s", test.duration, got, test.want)
			}
		})
	}
}

func TestRunPhaseAcceptsSuccessfulExitAfterDeadline(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	deps := testControllerDependencies(func(ctx context.Context, _ string, _ Phase, _ Options) error {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	deps.phaseGrace = func(time.Duration) time.Duration { return 5 * time.Millisecond }
	controller := newController(monitor, deps)
	phase := Phase{Name: "phase", Kind: "cpu", Duration: 5 * time.Millisecond}

	if _, err := controller.runPhase(
		context.Background(),
		Plan{Name: "test", Phases: []Phase{phase}},
		0,
		phase,
		Options{},
	); err != nil {
		t.Fatalf("successful workload exit was reported as stopped: %v", err)
	}
}

func TestRunPhasePreservesParentCancellationAfterSuccessfulCleanup(t *testing.T) {
	monitor := &fakeMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	started := make(chan struct{})
	deps := testControllerDependencies(func(ctx context.Context, _ string, _ Phase, _ Options) error {
		close(started)
		<-ctx.Done()
		return nil
	})
	controller := newController(monitor, deps)
	phase := Phase{Name: "phase", Kind: "cpu", Duration: time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := controller.runPhase(
			ctx,
			Plan{Name: "test", Phases: []Phase{phase}},
			0,
			phase,
			Options{},
		)
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancellation was lost: %v", err)
	}
}

func TestShouldRecordWorkloadWaitUsesExitSnapshot(t *testing.T) {
	exitErr := errors.New("exit status 7")
	if !shouldRecordWorkloadWait(exitErr, false) {
		t.Fatal("natural child failure was suppressed")
	}
	if shouldRecordWorkloadWait(exitErr, true) {
		t.Fatal("cancellation-driven child exit was recorded as a natural failure")
	}
	if shouldRecordWorkloadWait(nil, false) {
		t.Fatal("successful child exit was recorded as a failure")
	}
}

func TestRunCommandsPreservesDeadlineForGracefulExit(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_GRACEFUL_WORKLOAD_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals)
		<-signals
		os.Exit(0)
	}

	t.Setenv(helperEnvironment, "1")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := runCommands(
		ctx,
		t.TempDir(),
		"run",
		"phase",
		[][]string{{os.Args[0], "-test.run=^TestRunCommandsPreservesDeadlineForGracefulExit$"}},
		time.Second,
		0,
		nil,
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline-driven graceful exit was accepted: %v", err)
	}
}

func TestRunCommandsRejectsImmediateSuccessfulExit(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_EARLY_SUCCESS_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		os.Exit(0)
	}

	t.Setenv(helperEnvironment, "1")
	err := runCommands(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{{os.Args[0], "-test.run=^TestRunCommandsRejectsImmediateSuccessfulExit$"}},
		3*time.Second,
		0,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "exited successfully") {
		t.Fatalf("early successful exit was accepted: %v", err)
	}
}

func TestRunCommandsMeasuresLifetimeFromSuccessfulStart(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_DELAYED_START_RETURN_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		time.Sleep(650 * time.Millisecond)
		os.Exit(0)
	}

	t.Setenv(helperEnvironment, "1")
	start := func(
		ctx context.Context,
		_ int,
		name string,
		args ...string,
	) (*exec.Cmd, io.ReadCloser, io.ReadCloser, time.Time, error) {
		cmd, stdout, stderr, err := execx.Start(ctx, name, args...)
		if err != nil {
			return nil, nil, nil, time.Time{}, err
		}
		startedAt := time.Now()
		// Simulate a slow backend-priority restoration after the child starts.
		time.Sleep(450 * time.Millisecond)
		return cmd, stdout, stderr, startedAt, nil
	}

	err := runCommandsWithLifecycle(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{{os.Args[0], "-test.run=^TestRunCommandsMeasuresLifetimeFromSuccessfulStart$"}},
		650*time.Millisecond,
		0,
		nil,
		start,
		100*time.Millisecond,
	)
	if err != nil {
		t.Fatalf("full-duration workload was measured after delayed restoration: %v", err)
	}
}

func TestRunCommandsCleansStartedProcessAfterLaterValidationFailure(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_STARTUP_CLEANUP_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals)
		<-signals
		os.Exit(0)
	}

	t.Setenv(helperEnvironment, "1")
	started := time.Now()
	err := runCommands(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{
			{os.Args[0], "-test.run=^TestRunCommandsCleansStartedProcessAfterLaterValidationFailure$"},
			{},
		},
		5*time.Second,
		0,
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "workload command 2 is empty") {
		t.Fatalf("err=%v", err)
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("startup cleanup took %s", elapsed)
	}
}

func TestWorkloadExitedTooEarlyUsesToleranceAndExitSnapshot(t *testing.T) {
	exitErr := errors.New("exit status 1")
	tests := []struct {
		name            string
		waitErr         error
		contextEnded    bool
		runContextEnded bool
		elapsed         time.Duration
		expected        time.Duration
		want            bool
	}{
		{name: "inside early window", elapsed: 749 * time.Millisecond, expected: time.Second, want: true},
		{name: "tolerance boundary", elapsed: 750 * time.Millisecond, expected: time.Second},
		{name: "child failed", waitErr: exitErr, elapsed: time.Millisecond, expected: time.Second},
		{name: "parent ended", contextEnded: true, elapsed: time.Millisecond, expected: time.Second},
		{name: "sibling cancellation", runContextEnded: true, elapsed: time.Millisecond, expected: time.Second},
		{name: "short expected duration", elapsed: time.Millisecond, expected: earlyExitTolerance},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := workloadExitedTooEarly(
				test.waitErr,
				test.contextEnded,
				test.runContextEnded,
				test.elapsed,
				test.expected,
			)
			if got != test.want {
				t.Fatalf("got=%t want=%t", got, test.want)
			}
		})
	}
}

func TestCappedLogWriterRetainsPrefixAndContinuesDraining(t *testing.T) {
	var destination bytes.Buffer
	writer := newCappedLogWriter(&destination, 8)
	input := []byte("abcdefghijkl")
	written, err := writer.Write(input)
	if err != nil {
		t.Fatal(err)
	}
	if written != len(input) {
		t.Fatalf("consumed=%d want=%d", written, len(input))
	}
	if written, err := writer.Write([]byte("more")); err != nil || written != 4 {
		t.Fatalf("overflow write consumed=%d error=%v", written, err)
	}
	retained, truncated, writeErr := writer.state()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if retained != 8 || !truncated || destination.String() != "abcdefgh" {
		t.Fatalf(
			"retained=%d truncated=%v destination=%q",
			retained,
			truncated,
			destination.String(),
		)
	}
}

func TestCappedLogWriterDrainsAfterDestinationFailure(t *testing.T) {
	expected := errors.New("disk full")
	writer := newCappedLogWriter(errorWriter{err: expected}, 64)
	input := bytes.Repeat([]byte("x"), 1024)
	written, err := writer.Write(input)
	if err != nil || written != len(input) {
		t.Fatalf("consumed=%d error=%v", written, err)
	}
	written, err = writer.Write(input)
	if err != nil || written != len(input) {
		t.Fatalf("post-failure consumed=%d error=%v", written, err)
	}
	_, _, writeErr := writer.state()
	if !errors.Is(writeErr, expected) {
		t.Fatalf("stored error=%v want=%v", writeErr, expected)
	}
}

type errorWriter struct{ err error }

func (w errorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunCommandsCapsCombinedOutputAndMarksTruncation(t *testing.T) {
	const helperEnvironment = "MACPOWERLAB_NOISY_WORKLOAD_HELPER"
	if os.Getenv(helperEnvironment) == "1" {
		payload := bytes.Repeat([]byte("x"), 256<<10)
		_, _ = os.Stdout.Write(payload)
		_, _ = os.Stderr.Write(payload)
		os.Exit(0)
	}

	t.Setenv(helperEnvironment, "1")
	const limit = int64(64)
	sessionDir := t.TempDir()
	err := runCommandsWithLifecycleAndLogLimit(
		context.Background(),
		sessionDir,
		"run",
		"phase",
		[][]string{{os.Args[0], "-test.run=^TestRunCommandsCapsCombinedOutputAndMarksTruncation$"}},
		earlyExitTolerance,
		0,
		nil,
		priority.StartNormalizedAt,
		100*time.Millisecond,
		limit,
	)
	var limitErr *workloadOutputLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("error=%v want workloadOutputLimitError", err)
	}
	if limitErr.Limit != limit {
		t.Fatalf("limit=%d want=%d", limitErr.Limit, limit)
	}
	path := filepath.Join(sessionDir, "workloads", "run", "phase_1.log")
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	marker := workloadTruncationMarker(limit)
	if len(data) != int(limit)+len(marker) {
		t.Fatalf("log bytes=%d want=%d", len(data), int(limit)+len(marker))
	}
	if !strings.HasSuffix(string(data), marker) {
		t.Fatalf("log lacks truncation marker: %q", data)
	}
}

func TestRunCommandsRejectsInvalidLogLimit(t *testing.T) {
	err := runCommandsWithLifecycleAndLogLimit(
		context.Background(),
		t.TempDir(),
		"run",
		"phase",
		[][]string{{"/usr/bin/true"}},
		earlyExitTolerance,
		0,
		nil,
		priority.StartNormalizedAt,
		100*time.Millisecond,
		0,
	)
	if err == nil || !strings.Contains(err.Error(), "log limit") {
		t.Fatalf("error=%v", err)
	}
}

func TestFinalizeWorkloadResultDistinguishesDeadlineOrder(t *testing.T) {
	if err := finalizeWorkloadResult(context.DeadlineExceeded, false, nil); err != nil {
		t.Fatalf("successful exit before deadline inherited cleanup deadline: %v", err)
	}

	syncErr := errors.New("sync failed")
	if err := finalizeWorkloadResult(context.DeadlineExceeded, false, syncErr); !errors.Is(err, syncErr) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("post-exit output failure returned %v", err)
	}

	if err := finalizeWorkloadResult(context.DeadlineExceeded, true, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline-driven graceful exit was accepted: %v", err)
	}

	exitErr := errors.New("exit status 1")
	if err := finalizeWorkloadResult(nil, false, exitErr); !errors.Is(err, exitErr) {
		t.Fatalf("child failure was lost: %v", err)
	}
	if err := finalizeWorkloadResult(context.DeadlineExceeded, true, exitErr); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, exitErr) {
		t.Fatalf("deadline or child failure was lost: %v", err)
	}
}

func TestLifecycleCleanupOwnership(t *testing.T) {
	m := &fakeMonitor{sample: &model.PowerSample{}, dir: filepath.Join(t.TempDir(), "session")}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	cleanupErr := errors.New("log sync failed")
	deps := testControllerDependencies(func(ctx context.Context, _ string, p Phase, _ Options) error {
		if p.Name != "first" {
			t.Error("started second phase")
			return nil
		}
		close(entered)
		<-ctx.Done()
		<-release
		return cleanupErr
	})
	deps.cleanupTimeout = time.Millisecond
	releases := 0
	deps.acquireLock = func(path string) (func(), error) {
		unlock, err := acquireLock(path)
		if err != nil {
			return nil, err
		}
		return func() { releases++; unlock() }, nil
	}
	c := newController(m, deps)
	plan := Plan{Name: "test", Phases: []Phase{{Name: "first", Kind: "idle", Duration: time.Minute}, {Name: "second", Kind: "idle", Duration: time.Minute}}}
	cause := errors.New("service shutdown")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, plan, Options{}) }()
	<-entered
	cancel(cause)
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("Run released ownership before worker returned: %v", err)
		case p := <-c.Updates():
			if !p.Running {
				t.Fatalf("premature terminal progress: %+v", p)
			}
			if strings.Contains(p.Error, "cleanup") {
				goto pending
			}
		case <-timer.C:
			t.Fatal("missing pending cleanup diagnostic")
		}
	}
pending:
	if err := c.Run(context.Background(), plan, Options{}); err == nil || !strings.Contains(err.Error(), "controller already running") {
		t.Fatalf("concurrent Run: %v", err)
	}
	otherDeps := testControllerDependencies(func(context.Context, string, Phase, Options) error { return nil })
	otherDeps.acquireLock = acquireLock
	other := newController(m, otherDeps)
	if err := other.Run(context.Background(), plan, Options{}); err == nil || !strings.Contains(err.Error(), "benchmark lock") {
		t.Fatalf("second controller: %v", err)
	}
	unblock()
	if err := <-done; !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || !errors.Is(err, cleanupErr) || !strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("lost cause: %v", err)
	}
	if releases != 1 {
		t.Fatalf("lock releases: %d", releases)
	}
	if len(m.runs) != 2 || m.runs[1].Status != "stopped" || !strings.Contains(m.runs[1].Error, "cleanup") {
		t.Fatalf("records: %+v", m.runs)
	}
	if err := other.Run(context.Background(), plan, Options{}); err != nil {
		t.Fatal(err)
	}
}

type phaseBoundaryMonitor struct {
	*fakeMonitor
	cancel  context.CancelFunc
	failure error
}

func (m *phaseBoundaryMonitor) WriteTestRun(v model.TestRun) error {
	if v.Status != "running" {
		m.cancel()
		if m.failure != nil {
			return m.failure
		}
	}
	return m.fakeMonitor.WriteTestRun(v)
}

func TestLifecyclePhaseBoundaryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &phaseBoundaryMonitor{fakeMonitor: &fakeMonitor{sample: &model.PowerSample{}, dir: t.TempDir()}, cancel: cancel}
	c := newController(m, testControllerDependencies(func(context.Context, string, Phase, Options) error { return nil }))
	plan := Plan{Name: "test", Phases: []Phase{{Name: "first", Kind: "idle", Duration: time.Second}, {Name: "next", Kind: "idle", Duration: time.Second}}}
	if err := c.Run(ctx, plan, Options{}); !errors.Is(err, context.Canceled) || len(m.runs) != 2 {
		t.Fatalf("phase crossed cancellation: %v %+v", err, m.runs)
	}
}

func TestLifecycleRecordingFailureAfterSuccessfulWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failure := errors.New("terminal write failed")
	m := &phaseBoundaryMonitor{fakeMonitor: &fakeMonitor{sample: &model.PowerSample{}, dir: t.TempDir()}, cancel: cancel, failure: failure}
	c := newController(m, testControllerDependencies(func(context.Context, string, Phase, Options) error { cancel(); return nil }))
	plan := Plan{Name: "test", Phases: []Phase{{Name: "first", Kind: "idle", Duration: time.Second}}}
	if err := c.Run(ctx, plan, Options{}); !errors.Is(err, context.Canceled) || !errors.Is(err, failure) || len(m.runs) != 1 {
		t.Fatalf("lost terminal failure: %v %+v", err, m.runs)
	}
}

func TestAdmissionMemory(t *testing.T) {
	for _, tc := range []struct {
		mb    int
		valid bool
	}{
		{-1, false}, {0, true}, {1, false}, {64, false}, {127, false}, {128, true}, {4096, true}, {262144, true}, {262145, false},
	} {
		for _, id := range []string{"memory", "mixed", "extreme", "quick", "thermal"} {
			plan, err := PlanByID(id, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := ValidatePlan(plan, Options{MemoryMB: tc.mb}); (err == nil) != tc.valid {
				t.Errorf("%s inherited %d: %v", id, tc.mb, err)
			}
		}
		for _, cpu := range []bool{true, false} {
			_, err := CustomPlan(CustomSpec{Memory: true, CPU: cpu, MemoryMB: tc.mb, WorkloadDuration: time.Second})
			if (err == nil) != tc.valid {
				t.Errorf("custom cpu=%t mb=%d: %v", cpu, tc.mb, err)
			}
		}
		p := MemoryPlan(1500 * time.Millisecond).Phases[0]
		for _, explicit := range []bool{false, true} {
			opts := Options{MemoryMB: tc.mb}
			if explicit {
				p.MemoryMB, opts.MemoryMB = tc.mb, 0
			}
			cmds, err := workloadCommands(p, opts)
			if (err == nil) != tc.valid {
				t.Errorf("explicit=%t mb=%d: %v", explicit, tc.mb, err)
			}
			if tc.valid && err == nil {
				want := "bin/native/memory_stress 1.5"
				if tc.mb != 0 {
					want += " " + strconv.Itoa(tc.mb)
				}
				if len(cmds) != 1 || strings.Join(cmds[0], " ") != want {
					t.Errorf("commands %v want %s", cmds, want)
				}
			}
		}
	}
	plan := MemoryPlan(time.Second)
	plan.Phases[0].MemoryMB = 128
	opts := Options{MemoryMB: 64}
	cmds, err := workloadCommands(plan.Phases[0], opts)
	if err != nil || ValidatePlan(plan, opts) != nil || cmds[0][2] != "128" {
		t.Fatalf("override: %v %v", cmds, err)
	}
	for _, plan := range []Plan{CPUPlan(time.Second), IdlePlan(time.Second), GPUPlan(time.Second, "normal")} {
		plan.Phases[0].MemoryMB = 64
		if err := ValidatePlan(plan, Options{MemoryMB: -1}); err != nil {
			t.Error(err)
		}
	}
	if _, err := CustomPlan(CustomSpec{CPU: true, MemoryMB: 64, WorkloadDuration: time.Second}); err != nil {
		t.Error(err)
	}
}

func TestAdmissionController(t *testing.T) {
	m := &fakeMonitor{sample: &model.PowerSample{}, dir: t.TempDir()}
	builds, workloads := 0, 0
	deps := testControllerDependencies(func(context.Context, string, Phase, Options) error { workloads++; return nil })
	deps.buildNative = func(context.Context, string, string) error { builds++; return nil }
	c := newController(m, deps)
	if err := c.Run(context.Background(), CPUPlan(time.Second), Options{}); err != nil {
		t.Fatal(err)
	}
	before := c.Progress()
	if before.Status != "complete" {
		t.Fatal(before)
	}
	for _, p := range []Phase{
		{Kind: "unknown", Duration: time.Second},
		{Kind: "idle", Duration: time.Second, Components: []string{"cpu"}},
		{Kind: "combined", Duration: time.Second, Components: []string{"cpu"}},
		{Kind: "combined", Duration: time.Second, Components: []string{"cpu", "cpu"}},
		{Kind: "combined", Duration: time.Second, Components: []string{"cpu", "other"}},
		{Kind: "gpu", Duration: time.Second, Profile: "bad"},
		{Kind: "gpu", Duration: time.Second},
		{Kind: "memory", Duration: time.Second},
		{Kind: "extreme", Duration: time.Second},
		{Kind: "idle", Duration: 500 * time.Millisecond},
	} {
		p.Name = "invalid"
		plan := CPUPlan(time.Second)
		plan.Phases = append(plan.Phases, p)
		if err := c.Run(context.Background(), plan, Options{MemoryMB: 64, GPUProfile: "bad"}); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	if builds != 1 || workloads != 1 || len(m.runs) != 2 || !reflect.DeepEqual(before, c.Progress()) {
		t.Fatalf("builds=%d workloads=%d records=%d progress=%+v", builds, workloads, len(m.runs), c.Progress())
	}
}

func TestAdmissionDurations(t *testing.T) {
	for _, d := range []time.Duration{-1, 500 * time.Millisecond, 24*time.Hour + 1} {
		if _, err := PlanByID("cpu", d); err == nil {
			t.Errorf("accepted %s", d)
		}
	}
	for _, d := range []time.Duration{0, time.Second, 1500 * time.Millisecond, 24 * time.Hour} {
		plan, err := PlanByID("cpu", d)
		if d == 0 {
			d = 5 * time.Minute
		}
		if err != nil || plan.Phases[0].Duration != d {
			t.Fatalf("duration %v: %+v %v", d, plan, err)
		}
	}
	for _, spec := range []CustomSpec{{BaselineDuration: time.Millisecond}, {CooldownDuration: time.Millisecond}} {
		spec.CPU = true
		spec.WorkloadDuration = time.Second
		if _, err := CustomPlan(spec); err == nil {
			t.Errorf("accepted %+v", spec)
		}
	}
}
