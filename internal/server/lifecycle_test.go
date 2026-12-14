package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/benchmark"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/store"
)

type fakeEngineMonitor struct {
	mu                    sync.Mutex
	startErr              error
	stopErr               error
	completeWithStopError bool
	started               int
	stopped               int
	flushed               int
	phase                 string
	sample                *model.PowerSample
	session               model.Session
	dir                   string
	sessionStore          *store.SessionStore
	cadence               model.CadenceDiagnostics
	done                  chan struct{}
	doneOnce              sync.Once
}

func (f *fakeEngineMonitor) Start(context.Context, map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started++
	return f.startErr
}
func (f *fakeEngineMonitor) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped++
	if f.stopErr == nil || f.completeWithStopError {
		if f.done == nil {
			f.done = make(chan struct{})
		}
		f.doneOnce.Do(func() { close(f.done) })
	}
	return f.stopErr
}
func (f *fakeEngineMonitor) Done() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		f.done = make(chan struct{})
	}
	return f.done
}
func (f *fakeEngineMonitor) FlushPending() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushed++
	return nil
}
func (f *fakeEngineMonitor) LastSample() *model.PowerSample {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sample == nil {
		return nil
	}
	value := *f.sample
	return &value
}
func (f *fakeEngineMonitor) Session() model.Session { return f.session }
func (f *fakeEngineMonitor) SessionDir() string     { return f.dir }
func (f *fakeEngineMonitor) SetPhase(value string) {
	f.mu.Lock()
	f.phase = value
	f.mu.Unlock()
}
func (f *fakeEngineMonitor) WriteTestRun(model.TestRun) error { return nil }
func (f *fakeEngineMonitor) CadenceDiagnostics() model.CadenceDiagnostics {
	return f.cadence
}
func (f *fakeEngineMonitor) Snapshot() (store.SessionSnapshot, error) {
	if f.sessionStore != nil {
		return f.sessionStore.Snapshot()
	}
	return store.SnapshotDir(f.dir)
}

type blockingStartEngineMonitor struct {
	*fakeEngineMonitor
	entered chan struct{}
	release chan struct{}
}

func (f *blockingStartEngineMonitor) Start(
	ctx context.Context,
	metadata map[string]string,
) error {
	close(f.entered)
	<-f.release
	return f.fakeEngineMonitor.Start(ctx, metadata)
}

type fakeEngineBenchmark struct {
	runs    atomic.Int64
	started chan int64
	mu      sync.RWMutex
	status  model.BenchmarkProgress
}

func newFakeEngineBenchmark() *fakeEngineBenchmark {
	return &fakeEngineBenchmark{started: make(chan int64, 16)}
}
func (f *fakeEngineBenchmark) Run(ctx context.Context, plan benchmark.Plan, _ benchmark.Options) error {
	id := f.runs.Add(1)
	f.mu.Lock()
	f.status = model.BenchmarkProgress{Running: true, Plan: plan.Name, Status: "running"}
	f.mu.Unlock()
	f.started <- id
	<-ctx.Done()
	f.mu.Lock()
	f.status = model.BenchmarkProgress{Running: false, Plan: plan.Name, Status: "stopped"}
	f.mu.Unlock()
	return ctx.Err()
}
func (f *fakeEngineBenchmark) Progress() model.BenchmarkProgress {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.status
}

func testEngineDependencies(factory func() (monitor, error), runner benchmarkRunner) engineDependencies {
	return engineDependencies{
		newMonitor:   func(config.Config) (monitor, error) { return factory() },
		newBenchmark: func(benchmark.Monitor) benchmarkRunner { return runner },
		ensureSudo:   func(context.Context, bool) error { return nil },
		setPriority:  func(context.Context, int) error { return nil },
		saveSettings: func(string, model.RuntimeSettings) error { return nil },
	}
}

func TestStatusIncludesCadenceDiagnostics(t *testing.T) {
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
		cadence: model.CadenceDiagnostics{
			UIRefresh:        model.CadenceMetric{RequestedMS: 500, ObservedMS: 510},
			LivePublications: 42,
		},
	}
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) { return fake, nil }, newFakeEngineBenchmark()),
	)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := engine.Status()
	if status.Cadence == nil || status.Cadence.UIRefresh.RequestedMS != 500 ||
		status.Cadence.LivePublications != 42 {
		t.Fatalf("cadence=%+v", status.Cadence)
	}
}

func TestConcurrentStartMonitorCreatesOneManager(t *testing.T) {
	var creates atomic.Int64
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) {
			creates.Add(1)
			return fake, nil
		}, newFakeEngineBenchmark()),
	)

	var wait sync.WaitGroup
	errorsCh := make(chan error, 32)
	for range 32 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			errorsCh <- engine.StartMonitor(context.Background())
		}()
	}
	wait.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := creates.Load(); got != 1 {
		t.Fatalf("manager creations=%d, want 1", got)
	}
	fake.mu.Lock()
	started := fake.started
	fake.mu.Unlock()
	if started != 1 {
		t.Fatalf("monitor starts=%d, want 1", started)
	}
	if err := engine.StopMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFailedMonitorStartCanBeRetried(t *testing.T) {
	var attempts atomic.Int64
	runner := newFakeEngineBenchmark()
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) {
			attempt := attempts.Add(1)
			fake := &fakeEngineMonitor{
				sample:  &model.PowerSample{},
				session: model.Session{ID: "session"},
				dir:     t.TempDir(),
			}
			if attempt == 1 {
				fake.startErr = errors.New("startup failed")
			}
			return fake, nil
		}, runner),
	)
	if err := engine.StartMonitor(context.Background()); err == nil {
		t.Fatal("expected first startup to fail")
	}
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts=%d", attempts.Load())
	}
}

func TestStopMonitorCancelsAndWaitsForBenchmark(t *testing.T) {
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	runner := newFakeEngineBenchmark()
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) { return fake, nil }, runner),
	)
	if err := engine.StartBenchmark(context.Background(), "quick", 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("benchmark did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := engine.StopMonitor(ctx); err != nil {
		t.Fatal(err)
	}
	status := engine.Status()
	if status.MonitorRunning || status.Benchmark.Running {
		t.Fatalf("status=%+v", status)
	}
	fake.mu.Lock()
	stopped := fake.stopped
	fake.mu.Unlock()
	if stopped != 1 {
		t.Fatalf("monitor stops=%d", stopped)
	}
}

func TestStopBenchmarkPrefersCompletedRunOverCancelledContext(t *testing.T) {
	engine := newEngine(config.Default(), testEngineDependencies(nil, newFakeEngineBenchmark()))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for range 100 {
		done := make(chan struct{})
		close(done)
		run := &benchmarkRun{
			cancel: func() {},
			done:   done,
		}
		engine.run = run
		if err := engine.StopBenchmark(ctx); err != nil {
			t.Fatalf("completed benchmark stop returned %v", err)
		}
		if engine.run != nil {
			t.Fatal("completed benchmark remained published")
		}
	}
}

func TestStopBenchmarkKeepsIncompleteRunPublishedOnTimeout(t *testing.T) {
	engine := newEngine(config.Default(), testEngineDependencies(nil, newFakeEngineBenchmark()))
	run := &benchmarkRun{
		cancel: func() {},
		done:   make(chan struct{}),
	}
	engine.run = run
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := engine.StopBenchmark(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("incomplete benchmark stop error=%v want cancellation", err)
	}
	if engine.run != run {
		t.Fatal("incomplete benchmark was unpublished")
	}
}

func TestStopMonitorUnpublishesCompletedMonitorWithCloseError(t *testing.T) {
	closeFailure := errors.New("injected store close failure")
	var creations atomic.Int64
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) {
			creations.Add(1)
			return &fakeEngineMonitor{
				stopErr:               closeFailure,
				completeWithStopError: true,
				sample:                &model.PowerSample{},
				session:               model.Session{ID: "session"},
				dir:                   t.TempDir(),
			}, nil
		}, newFakeEngineBenchmark()),
	)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := engine.StopMonitor(context.Background())
	if !errors.Is(err, closeFailure) {
		t.Fatalf("stop error=%v want close failure", err)
	}
	if engine.Status().MonitorRunning {
		t.Fatal("completed monitor remained published after terminal close error")
	}
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatalf("replacement monitor could not start: %v", err)
	}
	if got := creations.Load(); got != 2 {
		t.Fatalf("monitor creations=%d want=2", got)
	}
}

func TestStopMonitorKeepsIncompleteFailurePublished(t *testing.T) {
	stopFailure := errors.New("injected incomplete shutdown")
	fake := &fakeEngineMonitor{
		stopErr: stopFailure,
		sample:  &model.PowerSample{},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	engine := newEngine(
		config.Default(),
		testEngineDependencies(
			func() (monitor, error) { return fake, nil },
			newFakeEngineBenchmark(),
		),
	)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := engine.StopMonitor(context.Background())
	if !errors.Is(err, stopFailure) {
		t.Fatalf("stop error=%v want incomplete failure", err)
	}
	if !engine.Status().MonitorRunning {
		t.Fatal("incompletely stopped monitor was unpublished")
	}
}

func TestCompletedRunCannotClearNewBenchmark(t *testing.T) {
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	runner := newFakeEngineBenchmark()
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) { return fake, nil }, runner),
	)
	if err := engine.StartBenchmark(context.Background(), "quick", 0); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := engine.StopBenchmark(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := engine.StartBenchmark(context.Background(), "quick", 0); err != nil {
		t.Fatal(err)
	}
	<-runner.started
	engine.mu.RLock()
	second := engine.run
	engine.mu.RUnlock()
	if second == nil {
		t.Fatal("second run was cleared")
	}
	if err := engine.StopBenchmark(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestEngineGenerateReportCreatesCumulativeArtifacts(t *testing.T) {
	base := t.TempDir()
	session := model.Session{ID: "report-session", StartedAt: time.Now()}
	st, err := store.NewSession(base, session, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fake := &fakeEngineMonitor{
		sample:       &model.PowerSample{},
		session:      st.Session,
		dir:          st.Dir,
		sessionStore: st,
	}
	engine := newEngine(
		config.Default(),
		testEngineDependencies(func() (monitor, error) { return fake, nil }, newFakeEngineBenchmark()),
	)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}

	write := func(sequence uint64) {
		t.Helper()
		if err := st.WriteSample(model.PowerSample{
			Timestamp: time.Now().Add(time.Duration(sequence) * time.Second),
			SessionID: session.ID,
			Sequence:  sequence,
		}); err != nil {
			t.Fatal(err)
		}
	}
	write(1)
	first, err := engine.GenerateReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	write(2)
	second, err := engine.GenerateReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.HTMLPath == second.HTMLPath {
		t.Fatal("report generation overwrote the first artifact")
	}
	if first.Summary.SampleCount != 1 || second.Summary.SampleCount != 2 {
		t.Fatalf("sample counts first=%d second=%d", first.Summary.SampleCount, second.Summary.SampleCount)
	}
}

func TestCancelledEngineContextRejectsNewMonitor(t *testing.T) {
	var sudoCalls, priorityCalls, monitorCreations atomic.Int64
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	deps := testEngineDependencies(func() (monitor, error) {
		monitorCreations.Add(1)
		return fake, nil
	}, newFakeEngineBenchmark())
	deps.ensureSudo = func(context.Context, bool) error {
		sudoCalls.Add(1)
		return nil
	}
	deps.setPriority = func(context.Context, int) error {
		priorityCalls.Add(1)
		return nil
	}
	engine := newEngine(config.Default(), deps)
	root, cancel := context.WithCancel(context.Background())
	engine.bindContext(root)
	cancel()
	if err := engine.StartMonitor(context.Background()); err == nil {
		t.Fatal("expected cancelled engine context to reject startup")
	}
	fake.mu.Lock()
	started := fake.started
	fake.mu.Unlock()
	if started != 0 {
		t.Fatalf("monitor started %d times", started)
	}
	if got := sudoCalls.Load(); got != 0 {
		t.Fatalf("sudo side effects=%d", got)
	}
	if got := priorityCalls.Load(); got != 0 {
		t.Fatalf("priority side effects=%d", got)
	}
	if got := monitorCreations.Load(); got != 0 {
		t.Fatalf("monitor creations=%d", got)
	}
}

func TestEngineContextCancellationInterruptsMonitorStartup(t *testing.T) {
	var monitorCreations atomic.Int64
	priorityStarted := make(chan struct{})
	deps := testEngineDependencies(func() (monitor, error) {
		monitorCreations.Add(1)
		return &fakeEngineMonitor{}, nil
	}, newFakeEngineBenchmark())
	deps.setPriority = func(ctx context.Context, _ int) error {
		close(priorityStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	engine := newEngine(config.Default(), deps)
	root, cancelRoot := context.WithCancel(context.Background())
	engine.bindContext(root)

	result := make(chan error, 1)
	go func() {
		result <- engine.StartMonitor(context.Background())
	}()
	select {
	case <-priorityStarted:
	case <-time.After(time.Second):
		t.Fatal("priority setup did not start")
	}
	cancelRoot()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("start error=%v want engine cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("engine cancellation did not interrupt monitor startup")
	}
	if got := monitorCreations.Load(); got != 0 {
		t.Fatalf("monitor creations=%d want=0", got)
	}
}

func TestStartMonitorCancellationAfterManagerStartCleansWithoutPublishing(t *testing.T) {
	for _, cancelTarget := range []string{"startup context", "engine context"} {
		t.Run(cancelTarget, func(t *testing.T) {
			cleanupFailure := errors.New("injected canceled-start cleanup failure")
			fake := &fakeEngineMonitor{
				stopErr:               cleanupFailure,
				completeWithStopError: true,
				sample:                &model.PowerSample{},
				session:               model.Session{ID: "canceled-start"},
				dir:                   t.TempDir(),
			}
			blocking := &blockingStartEngineMonitor{
				fakeEngineMonitor: fake,
				entered:           make(chan struct{}),
				release:           make(chan struct{}),
			}
			var benchmarkCreations atomic.Int64
			deps := testEngineDependencies(
				func() (monitor, error) { return blocking, nil },
				newFakeEngineBenchmark(),
			)
			deps.newBenchmark = func(benchmark.Monitor) benchmarkRunner {
				benchmarkCreations.Add(1)
				return newFakeEngineBenchmark()
			}
			engine := newEngine(config.Default(), deps)

			startupCtx := context.Background()
			cancelStartup := func() {}
			switch cancelTarget {
			case "startup context":
				startupCtx, cancelStartup = context.WithCancel(context.Background())
			case "engine context":
				root, cancelRoot := context.WithCancel(context.Background())
				engine.bindContext(root)
				cancelStartup = cancelRoot
			default:
				t.Fatalf("unknown cancellation target %q", cancelTarget)
			}

			result := make(chan error, 1)
			go func() { result <- engine.StartMonitor(startupCtx) }()
			select {
			case <-blocking.entered:
			case <-time.After(time.Second):
				cancelStartup()
				close(blocking.release)
				t.Fatal("monitor Start did not block")
			}
			cancelStartup()
			close(blocking.release)

			startErr := <-result
			if !errors.Is(startErr, context.Canceled) || !errors.Is(startErr, cleanupFailure) {
				t.Fatalf("StartMonitor error=%v want cancellation and cleanup failure", startErr)
			}
			fake.mu.Lock()
			started, stopped := fake.started, fake.stopped
			fake.mu.Unlock()
			if started != 1 || stopped != 1 {
				t.Fatalf("monitor starts=%d stops=%d want 1/1", started, stopped)
			}
			if got := benchmarkCreations.Load(); got != 0 {
				t.Fatalf("benchmark controllers created=%d want=0", got)
			}
			if engine.Status().MonitorRunning {
				t.Fatal("canceled startup monitor was published")
			}
		})
	}
}

func TestCanceledStartupRetainsIncompleteMonitorUntilStopCompletes(t *testing.T) {
	cleanupTimeout := fmt.Errorf("injected canceled-start cleanup: %w", context.DeadlineExceeded)
	first := &fakeEngineMonitor{
		stopErr: cleanupTimeout,
		sample:  &model.PowerSample{},
		session: model.Session{ID: "stopping-start"},
		dir:     t.TempDir(),
	}
	blocking := &blockingStartEngineMonitor{
		fakeEngineMonitor: first,
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	replacement := &fakeEngineMonitor{
		sample:  &model.PowerSample{},
		session: model.Session{ID: "replacement"},
		dir:     t.TempDir(),
	}
	var monitorCreations, benchmarkCreations atomic.Int64
	deps := testEngineDependencies(func() (monitor, error) {
		switch monitorCreations.Add(1) {
		case 1:
			return blocking, nil
		default:
			return replacement, nil
		}
	}, newFakeEngineBenchmark())
	deps.newBenchmark = func(benchmark.Monitor) benchmarkRunner {
		benchmarkCreations.Add(1)
		return newFakeEngineBenchmark()
	}
	engine := newEngine(config.Default(), deps)

	startupCtx, cancelStartup := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- engine.StartMonitor(startupCtx) }()
	select {
	case <-blocking.entered:
	case <-time.After(time.Second):
		cancelStartup()
		close(blocking.release)
		t.Fatal("monitor Start did not block")
	}
	cancelStartup()
	close(blocking.release)
	startErr := <-result
	if !errors.Is(startErr, context.Canceled) || !errors.Is(startErr, context.DeadlineExceeded) {
		t.Fatalf("StartMonitor error=%v want cancellation and cleanup timeout", startErr)
	}
	if !engine.Status().MonitorRunning {
		t.Fatal("incompletely stopped startup monitor ownership was dropped")
	}
	if err := engine.StartMonitor(context.Background()); !errors.Is(err, ErrMonitorStopping) {
		t.Fatalf("replacement start error=%v want ErrMonitorStopping", err)
	}
	if got := monitorCreations.Load(); got != 1 {
		t.Fatalf("monitor creations=%d want=1 before cleanup completes", got)
	}
	if got := benchmarkCreations.Load(); got != 0 {
		t.Fatalf("benchmark controllers created for stopping monitor=%d", got)
	}

	first.mu.Lock()
	first.stopErr = nil
	first.mu.Unlock()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	if err := engine.StopMonitor(stopCtx); err != nil {
		t.Fatalf("complete retained monitor stop: %v", err)
	}
	if engine.Status().MonitorRunning {
		t.Fatal("completed retained monitor remained published")
	}
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatalf("replacement start after cleanup: %v", err)
	}
	if got := monitorCreations.Load(); got != 2 {
		t.Fatalf("monitor creations=%d want=2 after cleanup", got)
	}
	if got := benchmarkCreations.Load(); got != 1 {
		t.Fatalf("benchmark controllers=%d want=1 for replacement", got)
	}
	if err := engine.StopMonitor(context.Background()); err != nil {
		t.Fatalf("stop replacement monitor: %v", err)
	}
}

func TestApplyRuntimeSettingsRestartsIntoFreshSessionAndPersists(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var (
		mu        sync.Mutex
		configs   []config.Config
		monitors  []*fakeEngineMonitor
		savedPath string
		saved     model.RuntimeSettings
	)
	deps := engineDependencies{
		newMonitor: func(value config.Config) (monitor, error) {
			mu.Lock()
			defer mu.Unlock()
			index := len(monitors) + 1
			fake := &fakeEngineMonitor{
				sample: &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
				session: model.Session{
					ID:              fmt.Sprintf("session-%d", index),
					RuntimeSettings: value.Runtime,
				},
				dir: t.TempDir(),
			}
			configs = append(configs, value)
			monitors = append(monitors, fake)
			return fake, nil
		},
		newBenchmark: func(benchmark.Monitor) benchmarkRunner { return newFakeEngineBenchmark() },
		ensureSudo:   func(context.Context, bool) error { return nil },
		setPriority:  func(context.Context, int) error { return nil },
		saveSettings: func(path string, settings model.RuntimeSettings) error {
			savedPath = path
			saved = settings
			return nil
		},
	}
	engine := newEngine(cfg, deps)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	settings, err := config.SettingsForProfile(config.ProfileBalanced)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := engine.ApplyRuntimeSettings(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	if !restarted {
		t.Fatal("running monitor was not reported as restarted")
	}
	mu.Lock()
	if len(configs) != 2 || len(monitors) != 2 {
		t.Fatalf("configs=%d monitors=%d", len(configs), len(monitors))
	}
	first, second := monitors[0], monitors[1]
	mu.Unlock()
	first.mu.Lock()
	firstStopped, firstFlushed := first.stopped, first.flushed
	first.mu.Unlock()
	if firstStopped != 1 || firstFlushed != 1 {
		t.Fatalf("old monitor stopped=%d flushed=%d", firstStopped, firstFlushed)
	}
	second.mu.Lock()
	secondStarted := second.started
	second.mu.Unlock()
	if secondStarted != 1 {
		t.Fatalf("new monitor starts=%d", secondStarted)
	}
	if savedPath != cfg.DataDir || !config.RuntimeSettingsEqual(saved, settings) {
		t.Fatalf("saved path=%q settings=%+v", savedPath, saved)
	}
	if !config.RuntimeSettingsEqual(engine.RuntimeSettings(), settings) {
		t.Fatalf("effective settings=%+v", engine.RuntimeSettings())
	}
	status := engine.Status()
	if status.Session == nil || status.Session.ID != "session-2" {
		t.Fatalf("status session=%+v", status.Session)
	}
}

func TestApplyRuntimeSettingsPersistenceFailureLeavesOldMonitorRunning(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var (
		monitors []*fakeEngineMonitor
		saves    []model.RuntimeSettings
	)
	deps := engineDependencies{
		newMonitor: func(value config.Config) (monitor, error) {
			fake := &fakeEngineMonitor{
				sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
				session: model.Session{ID: fmt.Sprintf("session-%d", len(monitors)+1), RuntimeSettings: value.Runtime},
				dir:     t.TempDir(),
			}
			monitors = append(monitors, fake)
			return fake, nil
		},
		newBenchmark: func(benchmark.Monitor) benchmarkRunner { return newFakeEngineBenchmark() },
		ensureSudo:   func(context.Context, bool) error { return nil },
		setPriority:  func(context.Context, int) error { return nil },
		saveSettings: func(_ string, settings model.RuntimeSettings) error {
			saves = append(saves, settings)
			return errors.New("disk full")
		},
	}
	engine := newEngine(cfg, deps)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	settings, _ := config.SettingsForProfile(config.ProfileLowOverhead)
	if _, err := engine.ApplyRuntimeSettings(context.Background(), settings); err == nil || !strings.Contains(err.Error(), "persist runtime settings") {
		t.Fatalf("err=%v", err)
	}
	if len(monitors) != 1 {
		t.Fatalf("monitor creations=%d want only the original", len(monitors))
	}
	monitors[0].mu.Lock()
	stopped := monitors[0].stopped
	monitors[0].mu.Unlock()
	if stopped != 0 {
		t.Fatalf("old monitor stopped after persistence failure: %d", stopped)
	}
	status := engine.Status()
	if status.Session == nil || status.Session.ID != "session-1" {
		t.Fatalf("status session=%+v", status.Session)
	}
	if len(saves) != 1 || !config.RuntimeSettingsEqual(saves[0], settings) {
		t.Fatalf("persistence attempts=%+v", saves)
	}
	if !config.RuntimeSettingsEqual(engine.RuntimeSettings(), cfg.Runtime) {
		t.Fatalf("runtime changed after failed persistence: %+v", engine.RuntimeSettings())
	}
}

func TestApplyRuntimeSettingsStopFailureDoesNotStartRollbackMonitor(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var (
		monitors []*fakeEngineMonitor
		saves    []model.RuntimeSettings
	)
	deps := engineDependencies{
		newMonitor: func(value config.Config) (monitor, error) {
			fake := &fakeEngineMonitor{
				stopErr: errors.New("monitor shutdown timed out"),
				sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
				session: model.Session{ID: "session-1", RuntimeSettings: value.Runtime},
				dir:     t.TempDir(),
			}
			monitors = append(monitors, fake)
			return fake, nil
		},
		newBenchmark: func(benchmark.Monitor) benchmarkRunner { return newFakeEngineBenchmark() },
		ensureSudo:   func(context.Context, bool) error { return nil },
		setPriority:  func(context.Context, int) error { return nil },
		saveSettings: func(_ string, settings model.RuntimeSettings) error {
			saves = append(saves, settings)
			return nil
		},
	}
	engine := newEngine(cfg, deps)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	settings, _ := config.SettingsForProfile(config.ProfileBalanced)
	if _, err := engine.ApplyRuntimeSettings(context.Background(), settings); err == nil || !strings.Contains(err.Error(), "monitor shutdown timed out") {
		t.Fatalf("err=%v", err)
	}
	if len(monitors) != 1 {
		t.Fatalf("monitor creations=%d; rollback must not overlap unresolved shutdown", len(monitors))
	}
	if len(saves) != 2 ||
		!config.RuntimeSettingsEqual(saves[0], settings) ||
		!config.RuntimeSettingsEqual(saves[1], cfg.Runtime) {
		t.Fatalf("persistence attempts=%+v", saves)
	}
	status := engine.Status()
	if status.Session == nil || status.Session.ID != "session-1" || !status.MonitorRunning {
		t.Fatalf("old monitor should remain published: %+v", status)
	}
}

func TestApplyRuntimeSettingsStartFailureRestoresPreviousMonitor(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var (
		monitors []*fakeEngineMonitor
		saves    []model.RuntimeSettings
	)
	deps := engineDependencies{
		newMonitor: func(value config.Config) (monitor, error) {
			fake := &fakeEngineMonitor{
				sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
				session: model.Session{ID: fmt.Sprintf("session-%d", len(monitors)+1), RuntimeSettings: value.Runtime},
				dir:     t.TempDir(),
			}
			if len(monitors) == 1 {
				fake.startErr = errors.New("new monitor startup failed")
			}
			monitors = append(monitors, fake)
			return fake, nil
		},
		newBenchmark: func(benchmark.Monitor) benchmarkRunner { return newFakeEngineBenchmark() },
		ensureSudo:   func(context.Context, bool) error { return nil },
		setPriority:  func(context.Context, int) error { return nil },
		saveSettings: func(_ string, settings model.RuntimeSettings) error {
			saves = append(saves, settings)
			return nil
		},
	}
	engine := newEngine(cfg, deps)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	settings, _ := config.SettingsForProfile(config.ProfileLowOverhead)
	if _, err := engine.ApplyRuntimeSettings(context.Background(), settings); err == nil || !strings.Contains(err.Error(), "new monitor startup failed") {
		t.Fatalf("err=%v", err)
	}
	if len(monitors) != 3 {
		t.Fatalf("monitor creations=%d want old, failed-new, rollback", len(monitors))
	}
	status := engine.Status()
	if status.Session == nil || status.Session.ID != "session-3" {
		t.Fatalf("rollback status=%+v", status.Session)
	}
	if len(saves) != 2 ||
		!config.RuntimeSettingsEqual(saves[0], settings) ||
		!config.RuntimeSettingsEqual(saves[1], cfg.Runtime) {
		t.Fatalf("persistence attempts=%+v", saves)
	}
	if !config.RuntimeSettingsEqual(engine.RuntimeSettings(), cfg.Runtime) {
		t.Fatalf("runtime changed after rollback: %+v", engine.RuntimeSettings())
	}
}

func TestGenerateReportRejectsLiveOnlyRunningSession(t *testing.T) {
	cfg := config.Default()
	settings, err := config.SettingsForProfile(config.ProfileLiveOnly)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Runtime = settings
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{},
		session: model.Session{ID: "live-only", RuntimeSettings: settings},
		dir:     t.TempDir(),
	}
	engine := newEngine(
		cfg,
		testEngineDependencies(func() (monitor, error) { return fake, nil }, newFakeEngineBenchmark()),
	)
	if err := engine.StartMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.GenerateReport(context.Background()); !errors.Is(err, ErrHistoricalLoggingDisabled) {
		t.Fatalf("err=%v", err)
	}
}

func TestApplyRuntimeSettingsStoppedRollsBackPriorityAndPersistence(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var (
		priorities []int
		saves      []model.RuntimeSettings
	)
	deps := testEngineDependencies(
		func() (monitor, error) { return nil, errors.New("monitor should not be created") },
		newFakeEngineBenchmark(),
	)
	deps.setPriority = func(_ context.Context, value int) error {
		priorities = append(priorities, value)
		return nil
	}
	deps.saveSettings = func(_ string, settings model.RuntimeSettings) error {
		saves = append(saves, settings)
		if len(saves) == 1 {
			return errors.New("directory sync failed")
		}
		return nil
	}
	engine := newEngine(cfg, deps)
	settings, _ := config.SettingsForProfile(config.ProfileLowOverhead)
	if _, err := engine.ApplyRuntimeSettings(context.Background(), settings); err == nil {
		t.Fatal("expected persistence failure")
	}
	if len(priorities) != 2 || priorities[0] != settings.ProcessNice || priorities[1] != cfg.Runtime.ProcessNice {
		t.Fatalf("priority transitions=%v", priorities)
	}
	if len(saves) != 2 ||
		!config.RuntimeSettingsEqual(saves[0], settings) ||
		!config.RuntimeSettingsEqual(saves[1], cfg.Runtime) {
		t.Fatalf("persistence attempts=%+v", saves)
	}
	if !config.RuntimeSettingsEqual(engine.RuntimeSettings(), cfg.Runtime) {
		t.Fatalf("effective settings changed: %+v", engine.RuntimeSettings())
	}
}

func TestApplyRuntimeSettingsRejectsRunningBenchmarkWithoutSideEffects(t *testing.T) {
	fake := &fakeEngineMonitor{
		sample:  &model.PowerSample{Battery: model.BatterySample{PowerSource: "Battery Power"}},
		session: model.Session{ID: "session"},
		dir:     t.TempDir(),
	}
	runner := newFakeEngineBenchmark()
	saves := atomic.Int64{}
	deps := testEngineDependencies(func() (monitor, error) { return fake, nil }, runner)
	deps.saveSettings = func(string, model.RuntimeSettings) error {
		saves.Add(1)
		return nil
	}
	engine := newEngine(config.Default(), deps)
	if err := engine.StartBenchmark(context.Background(), "quick", 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("benchmark did not start")
	}
	settings, _ := config.SettingsForProfile(config.ProfileBalanced)
	if _, err := engine.ApplyRuntimeSettings(context.Background(), settings); !errors.Is(err, ErrBenchmarkRunning) {
		t.Fatalf("err=%v", err)
	}
	if saves.Load() != 0 {
		t.Fatalf("settings were persisted %d times", saves.Load())
	}
	fake.mu.Lock()
	stopped := fake.stopped
	fake.mu.Unlock()
	if stopped != 0 {
		t.Fatalf("monitor stopped during rejected update: %d", stopped)
	}
	if err := engine.StopMonitor(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type recordingMonitor struct {
	*fakeEngineMonitor
	ctx context.Context
}

func (m *recordingMonitor) Start(ctx context.Context, _ map[string]string) error {
	m.ctx = ctx
	return nil
}

type recordingRunner struct {
	m                          *recordingMonitor
	started, canceled, release chan struct{}
	failure                    error
}

func (r *recordingRunner) Progress() model.BenchmarkProgress {
	return model.BenchmarkProgress{Running: true}
}
func (r *recordingRunner) Run(ctx context.Context, _ benchmark.Plan, _ benchmark.Options) error {
	close(r.started)
	<-ctx.Done()
	close(r.canceled)
	<-r.release
	if r.failure != nil {
		return errors.Join(ctx.Err(), fmt.Errorf("record benchmark phase result: %w", r.failure))
	}
	return errors.Join(ctx.Err(), r.m.sessionStore.WriteTestRun(model.TestRun{ID: "phase", Status: "stopped", StartedAt: time.Now()}))
}

func TestLifecycleRootRecording(t *testing.T) {
	for _, failure := range []error{nil, errors.New("disk full"), context.DeadlineExceeded} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) { testRootRecording(t, failure) })
	}
}

func testRootRecording(t *testing.T, failure error) {
	st, err := store.NewSessionWithOptions(t.TempDir(), model.Session{ID: "live", StartedAt: time.Now()}, store.SessionOptions{SampleLogging: false})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m := &recordingMonitor{fakeEngineMonitor: &fakeEngineMonitor{sessionStore: st, dir: st.Dir}}
	r := &recordingRunner{failure: failure, m: m, started: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(r.release) })
	defer release()
	e := newEngine(config.Default(), testEngineDependencies(func() (monitor, error) { return m, nil }, r))
	root, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.bindContext(root)
	if err := e.StartBenchmark(context.Background(), "cpu", time.Minute); err != nil {
		t.Fatal(err)
	}
	<-r.started
	e.mu.RLock()
	run := e.run
	e.mu.RUnlock()
	if failure != nil {
		expired := expiredContext(t)
		if err := e.StopBenchmark(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stop benchmark: %v", err)
		}
		if err := e.StopMonitor(expired); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stop monitor: %v", err)
		}
		if !e.benchmarkReserved() || !e.Status().MonitorRunning || !e.Status().Benchmark.Running {
			t.Fatal("lost pending ownership")
		}
		if _, err := e.ApplyRuntimeSettings(context.Background(), e.RuntimeSettings()); !errors.Is(err, ErrBenchmarkRunning) {
			t.Fatalf("settings: %v", err)
		}
		if err := e.StartBenchmark(context.Background(), "quick", 0); err == nil {
			t.Fatal("overlapping run")
		}
	}
	cancel()
	select {
	case <-r.canceled:
	case <-time.After(time.Second):
		t.Fatal("root did not cancel workload")
	}
	if failure != nil {
		if err := e.Close(expiredContext(t)); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("premature Close: %v", err)
		}
	}
	if m.ctx.Err() != nil {
		t.Error("monitor canceled before recording")
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
	release()
	<-run.done
	select {
	case <-m.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("root did not release monitor")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if e.benchmarkReserved() {
		t.Fatal("completed run still published")
	}
	if err := e.StartBenchmark(context.Background(), "quick", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("root admitted new run: %v", err)
	}
	if failure != nil {
		if err := e.Close(context.Background()); !errors.Is(err, failure) || !errors.Is(err, context.Canceled) {
			t.Fatalf("lost recording failure: %v", err)
		}
		status := e.Status()
		if status.MonitorRunning || !strings.Contains(strings.Join(status.Errors, " "), "record benchmark phase result") {
			t.Fatalf("shutdown status: %+v", status)
		}
		return
	}
	data, err := os.ReadFile(filepath.Join(st.Dir, "test_runs.jsonl"))
	if err != nil || !strings.Contains(string(data), `"status":"stopped"`) {
		t.Fatalf("terminal record missing: %s %v", data, err)
	}
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func expiredContext(t *testing.T) context.Context {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	return ctx
}

func TestLifecycleConcurrentStopDeadlines(t *testing.T) {
	e := newEngine(config.Default(), testEngineDependencies(nil, nil))
	canceled := make(chan struct{})
	run := &benchmarkRun{cancel: sync.OnceFunc(func() { close(canceled) }), done: make(chan struct{})}
	e.run = run
	result := make(chan error, 1)
	go func() { result <- e.StopMonitor(context.Background()) }()
	<-canceled
	for _, stop := range []func(context.Context) error{e.StopMonitor, e.StopBenchmark} {
		if err := stop(expiredContext(t)); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued stop: %v", err)
		}
	}
	if !e.benchmarkReserved() {
		t.Fatal("queued stop cleared active run")
	}
	close(run.done)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
