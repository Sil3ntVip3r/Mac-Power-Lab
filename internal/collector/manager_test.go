package collector

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/report"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/store"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

func fastTestSessionBuilder(
	_ context.Context,
	cfg config.Config,
	metadata map[string]string,
) model.Session {
	now := time.Now()
	return model.Session{
		Schema:          version.SessionSchema,
		ID:              uniqueSessionID(now),
		Version:         version.Version,
		StartedAt:       now,
		DataDirectory:   cfg.DataDir,
		RuntimeSettings: cfg.Runtime,
		Metadata:        cloneStringMap(metadata),
	}
}

// errGateContext blocks one selected Err call so a test can cancel at an exact
// lifecycle boundary without adding production-only startup hooks.
type errGateContext struct {
	context.Context
	target  int
	entered chan struct{}
	release chan struct{}

	mu    sync.Mutex
	calls int
}

func newErrGateContext(parent context.Context, target int) *errGateContext {
	return &errGateContext{
		Context: parent,
		target:  target,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *errGateContext) Err() error {
	c.mu.Lock()
	c.calls++
	blocked := c.calls == c.target
	if blocked {
		close(c.entered)
	}
	c.mu.Unlock()
	if blocked {
		<-c.release
	}
	return c.Context.Err()
}

// Retry and one-shot lifecycle tests must never start live samplers.
func disableLifecycleSamplers(m *Manager) {
	m.buildSession = fastTestSessionBuilder
	m.startPowermetrics = func(context.Context, time.Duration) (<-chan PowermetricsSnapshot, <-chan error) { return nil, nil }
	m.startBattery = func(context.Context, time.Duration) (<-chan BatterySnapshot, <-chan error) { return nil, nil }
}

func TestStartFailureDoesNotPoisonManagerLifecycle(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDir = file
	cfg.AppAttribution = false
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	disableLifecycleSamplers(manager)
	if err := manager.Start(context.Background(), nil); err == nil {
		t.Fatal("expected first start to fail")
	}

	manager.cfg.DataDir = filepath.Join(base, "valid")
	if err := manager.Start(context.Background(), nil); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := manager.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStartCancellationAfterPreparationDoesNotCreateSession(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AppAttribution = false
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}

	parent, cancel := context.WithCancel(context.Background())
	gated := newErrGateContext(parent, 2)
	result := make(chan error, 1)
	go func() { result <- manager.Start(gated, nil) }()
	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		cancel()
		close(gated.release)
		t.Fatal("Start did not reach its post-preparation cancellation check")
	}
	cancel()
	close(gated.release)

	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error=%v want cancellation", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sessions directory was created after preparation cancellation: %v", err)
	}
	manager.mu.RLock()
	started, sessionStore := manager.started, manager.store
	manager.mu.RUnlock()
	if started || sessionStore != nil {
		t.Fatalf("canceled manager was published: started=%t store=%v", started, sessionStore)
	}
}

func TestStartCancellationAfterStoreCreationClosesStoreAndCanRetry(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AppAttribution = false
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	manager.buildSession = fastTestSessionBuilder

	closeFailure := errors.New("injected canceled-start close failure")
	closeCalls := 0
	manager.closeStore = func(st *store.SessionStore) error {
		closeCalls++
		return errors.Join(st.Close(), closeFailure)
	}
	samplerStarted := make(chan struct{}, 1)
	manager.startPowermetrics = func(
		context.Context,
		time.Duration,
	) (<-chan PowermetricsSnapshot, <-chan error) {
		samplerStarted <- struct{}{}
		out := make(chan PowermetricsSnapshot)
		errs := make(chan error)
		close(out)
		close(errs)
		return out, errs
	}
	manager.startBattery = func(
		context.Context,
		time.Duration,
	) (<-chan BatterySnapshot, <-chan error) {
		out := make(chan BatterySnapshot)
		errs := make(chan error)
		close(out)
		close(errs)
		return out, errs
	}

	parent, cancel := context.WithCancel(context.Background())
	// Start checks the parent on entry, after Prepare, and after store creation.
	gated := newErrGateContext(parent, 3)
	result := make(chan error, 1)
	go func() { result <- manager.Start(gated, nil) }()
	select {
	case <-gated.entered:
	case <-time.After(2 * time.Second):
		cancel()
		close(gated.release)
		t.Fatal("Start did not reach its post-store cancellation check")
	}
	cancel()
	close(gated.release)

	startErr := <-result
	if !errors.Is(startErr, context.Canceled) || !errors.Is(startErr, closeFailure) {
		t.Fatalf("Start error=%v want cancellation and close failure", startErr)
	}
	if closeCalls != 1 {
		t.Fatalf("canceled startup close calls=%d want=1", closeCalls)
	}
	select {
	case <-samplerStarted:
		t.Fatal("sampler started after startup cancellation")
	default:
	}
	manager.mu.RLock()
	started, sessionStore, monitorCancel := manager.started, manager.store, manager.cancel
	manager.mu.RUnlock()
	if started || sessionStore != nil || monitorCancel != nil {
		t.Fatalf(
			"canceled manager was published: started=%t store=%v cancel=%v",
			started,
			sessionStore,
			monitorCancel,
		)
	}

	// A canceled, unpublished attempt must leave this one-shot manager reusable.
	manager.closeStore = func(st *store.SessionStore) error { return st.Close() }
	if err := manager.Start(context.Background(), nil); err != nil {
		t.Fatalf("retry after canceled startup failed: %v", err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := manager.Stop(stopCtx); err != nil {
		t.Fatalf("stop retry: %v", err)
	}
}

func TestUniqueSessionIDDoesNotCollideWithinSameTimestamp(t *testing.T) {
	now := time.Unix(1_700_000_000, 123456789)
	left := uniqueSessionID(now)
	right := uniqueSessionID(now)
	if left == right {
		t.Fatalf("session IDs collided: %q", left)
	}
}

func TestLastSampleReturnsDeepCopy(t *testing.T) {
	manager := &Manager{
		latest: &model.PowerSample{
			Components: model.ComponentSample{
				Clusters: []model.ClusterSample{{Name: "P0", FrequencyMHz: 3000}},
			},
			Attribution: model.AttributionResult{
				Apps: []model.AppPower{{Key: "app", Name: "App"}},
			},
			CollectorStatus: map[string]string{"battery": "ok"},
			Warnings:        []string{"warning"},
		},
	}
	copyValue := manager.LastSample()
	copyValue.Components.Clusters[0].Name = "changed"
	copyValue.Attribution.Apps[0].Name = "changed"
	copyValue.CollectorStatus["battery"] = "changed"
	copyValue.Warnings[0] = "changed"

	original := manager.LastSample()
	if original.Components.Clusters[0].Name != "P0" ||
		original.Attribution.Apps[0].Name != "App" ||
		original.CollectorStatus["battery"] != "ok" ||
		original.Warnings[0] != "warning" {
		t.Fatalf("internal sample was mutated: %+v", original)
	}
}

func TestManagerCannotRestartAfterCompletedRun(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AppAttribution = false
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	disableLifecycleSamplers(manager)
	ctx, cancel := context.WithCancel(context.Background())
	if err := manager.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := manager.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(context.Background(), nil); err == nil {
		t.Fatal("expected a completed manager to reject restart")
	}
}

func TestStopWaitsForStoreCloseAfterRunCancellation(t *testing.T) {
	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	cancelCalled := make(chan struct{})
	manager := &Manager{
		store:   &store.SessionStore{},
		cancel:  func() { close(cancelCalled) },
		started: true,
		closeStore: func(*store.SessionStore) error {
			close(closeEntered)
			<-releaseClose
			return nil
		},
		done:    make(chan struct{}),
		samples: make(chan model.PowerSample),
		errs:    make(chan error, 1),
	}

	go manager.finishRun()
	select {
	case <-closeEntered:
	case <-time.After(time.Second):
		t.Fatal("store close did not start")
	}
	manager.mu.RLock()
	cancelStillPublished := manager.cancel != nil
	manager.mu.RUnlock()
	if !cancelStillPublished {
		t.Fatal("cancel function was cleared before store close completed")
	}

	stopResult := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { stopResult <- manager.Stop(ctx) }()
	select {
	case <-cancelCalled:
	case <-time.After(time.Second):
		t.Fatal("Stop did not request cancellation")
	}
	select {
	case err := <-stopResult:
		t.Fatalf("Stop returned before store close completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseClose)
	if err := <-stopResult; err != nil {
		t.Fatalf("Stop returned an unexpected error: %v", err)
	}
}

func TestStopReturnsStableTerminalStoreCloseError(t *testing.T) {
	closeFailure := errors.New("injected store close failure")
	manager := &Manager{
		store:      &store.SessionStore{},
		cancel:     func() {},
		started:    true,
		closeStore: func(*store.SessionStore) error { return closeFailure },
		done:       make(chan struct{}),
		samples:    make(chan model.PowerSample),
		errs:       make(chan error, 1),
	}
	go manager.finishRun()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	first := manager.Stop(ctx)
	if !errors.Is(first, closeFailure) {
		t.Fatalf("first Stop error=%v, want close failure", first)
	}
	cancel()
	second := manager.Stop(ctx)
	if !errors.Is(second, closeFailure) {
		t.Fatalf("second Stop error=%v, want close failure", second)
	}
	if first != second {
		t.Fatalf("terminal error was not stable: first=%v second=%v", first, second)
	}

	reported, ok := <-manager.Errors()
	if !ok || !errors.Is(reported, closeFailure) {
		t.Fatalf("error channel value=%v, open=%t", reported, ok)
	}
	if _, ok := <-manager.Errors(); ok {
		t.Fatal("error channel remained open after terminal error")
	}
}

func TestStopWaitsForOwnedSamplerShutdown(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AppAttribution = false
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}

	powermetricsStarted := make(chan struct{})
	releasePowermetrics := make(chan struct{})
	manager.startPowermetrics = func(
		ctx context.Context,
		_ time.Duration,
	) (<-chan PowermetricsSnapshot, <-chan error) {
		out := make(chan PowermetricsSnapshot)
		errs := make(chan error)
		go func() {
			close(powermetricsStarted)
			<-ctx.Done()
			<-releasePowermetrics
			close(out)
			close(errs)
		}()
		return out, errs
	}
	manager.startBattery = func(
		context.Context,
		time.Duration,
	) (<-chan BatterySnapshot, <-chan error) {
		out := make(chan BatterySnapshot)
		errs := make(chan error)
		close(out)
		close(errs)
		return out, errs
	}

	if err := manager.Start(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-powermetricsStarted:
	case <-time.After(time.Second):
		t.Fatal("powermetrics sampler did not start")
	}

	stopResult := make(chan error, 1)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	go func() { stopResult <- manager.Stop(stopCtx) }()
	select {
	case err := <-stopResult:
		t.Fatalf("Stop returned before the owned sampler exited: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-manager.Done():
		t.Fatal("manager published completion before the owned sampler exited")
	default:
	}

	close(releasePowermetrics)
	if err := <-stopResult; err != nil {
		t.Fatal(err)
	}
	select {
	case <-manager.Done():
	default:
		t.Fatal("manager completion was not published after sampler shutdown")
	}
}

func TestSensorFreshness(t *testing.T) {
	now := time.Unix(100, 0)
	if sensorFresh(now, time.Time{}, time.Second) {
		t.Fatal("zero timestamp must be stale")
	}
	if !sensorFresh(now, now.Add(-4*time.Second), time.Second) {
		t.Fatal("sample within minimum freshness should be fresh")
	}
	if sensorFresh(now, now.Add(-6*time.Second), time.Second) {
		t.Fatal("old sample should be stale")
	}
	if sensorFresh(now, now.Add(time.Second), time.Second) {
		t.Fatal("future sample should be stale")
	}
}

func TestSuccessfulBatteryReceiptEmitsWhenCollectionTimestampIsOld(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	manager, err := NewManager(config.Default())
	if err != nil {
		t.Fatal(err)
	}
	manager.session = model.Session{ID: "slow-success"}
	manager.processStatus = "ok"
	manager.latestPM = PowermetricsSnapshot{Timestamp: base, Status: "ok"}
	manager.latestProcesses = []model.ProcessActivity{{Key: "app", Name: "App"}}
	manager.latestProcessesAt = base
	state := batteryEmissionState{
		haveBattery: true,
		receivedAt:  base,
		latest: BatterySnapshot{
			Battery: model.BatterySample{
				CollectedAt: base.Add(-6 * time.Second),
				PowerSource: "Battery Power",
				State:       "discharging",
				NetWatts:    -10,
			},
			Diagnostics: BatteryDiagnostics{Status: map[string]string{
				"apple_smart_battery": "ok",
			}},
		},
	}

	manager.emitCurrentSample(
		context.Background(),
		&state,
		base,
		time.Second,
		time.Second,
		time.Second,
		false,
		true,
		false,
	)
	select {
	case sample := <-manager.Samples():
		if sample.Battery.CollectedAt != state.latest.Battery.CollectedAt {
			t.Fatalf("measurement timestamp=%s want=%s", sample.Battery.CollectedAt, state.latest.Battery.CollectedAt)
		}
		if sample.CollectorStatus["apple_smart_battery"] != "ok" || state.stale {
			t.Fatalf("successful receipt was classified stale: status=%v stale=%v", sample.CollectorStatus, state.stale)
		}
	case <-time.After(time.Second):
		t.Fatal("successful slow collection did not emit its first sample")
	}
}

func TestStaleBatteryRetainsLiveIdentityWithoutPersistenceOrEnergyAccrual(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AppAttribution = true
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sessionStore, err := store.NewSessionWithOptions(
		cfg.DataDir,
		model.Session{ID: "stale-battery-test", StartedAt: base},
		store.SessionOptions{SampleLogging: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sessionStore.Close(); err != nil {
			t.Errorf("close test store: %v", err)
		}
	}()
	manager.store = sessionStore
	manager.session = sessionStore.Session
	manager.processStatus = "ok"

	activity := model.ProcessActivity{
		Key:           "test-app",
		Name:          "Test App",
		CPUTimeMSPerS: 1000,
		Source:        "test",
	}
	state := batteryEmissionState{
		haveBattery: true,
		receivedAt:  base,
		latest: BatterySnapshot{
			Battery: model.BatterySample{
				CollectedAt: base,
				PowerSource: "Battery Power",
				State:       "discharging",
				NetWatts:    -12,
			},
			Diagnostics: BatteryDiagnostics{Status: map[string]string{
				"apple_smart_battery": "ok",
			}},
		},
	}
	interval := time.Second
	emit := func(now time.Time, refreshAuxiliary bool) model.PowerSample {
		if refreshAuxiliary {
			manager.mu.Lock()
			manager.latestPM = PowermetricsSnapshot{Timestamp: now, Status: "ok"}
			manager.latestProcesses = []model.ProcessActivity{activity}
			manager.latestProcessesAt = now
			manager.processStatus = "ok"
			manager.mu.Unlock()
		}
		manager.emitCurrentSample(
			context.Background(),
			&state,
			now,
			interval,
			interval,
			interval,
			true,
			true,
			true,
		)
		select {
		case sample := <-manager.Samples():
			return sample
		case <-time.After(time.Second):
			t.Fatal("sample was not published")
			return model.PowerSample{}
		}
	}

	first := emit(base, true)
	second := emit(base.Add(time.Second), true)
	if second.Sequence != first.Sequence+1 {
		t.Fatalf("fresh sequence=%d, want %d", second.Sequence, first.Sequence+1)
	}
	if len(second.Attribution.Apps) != 1 || second.Attribution.Apps[0].EstimatedEnergyWh <= 0 {
		t.Fatalf("fresh attribution did not accrue energy: %+v", second.Attribution)
	}
	energyBeforeFailure := second.Attribution.Apps[0].EstimatedEnergyWh
	if got := persistedSampleCount(t, sessionStore); got != 2 {
		t.Fatalf("persisted fresh samples=%d, want 2", got)
	}

	stale := emit(base.Add(7*time.Second), false)
	if stale.Timestamp != second.Timestamp || stale.Sequence != second.Sequence {
		t.Fatalf(
			"stale identity changed: timestamp=%s sequence=%d, want %s/%d",
			stale.Timestamp,
			stale.Sequence,
			second.Timestamp,
			second.Sequence,
		)
	}
	if stale.Battery.CollectedAt != second.Battery.CollectedAt {
		t.Fatalf("stale battery timestamp=%s, want %s", stale.Battery.CollectedAt, second.Battery.CollectedAt)
	}
	if stale.CollectorStatus["apple_smart_battery"] != "stale" {
		t.Fatalf("stale collector status=%q", stale.CollectorStatus["apple_smart_battery"])
	}
	if stale.CollectorStatus["powermetrics"] != "stale" ||
		stale.CollectorStatus["process_attribution"] != "stale" {
		t.Fatalf("stale auxiliary statuses=%v", stale.CollectorStatus)
	}
	if countString(stale.Warnings, staleBatteryWarning) != 1 {
		t.Fatalf("stale warnings=%q", stale.Warnings)
	}
	if countString(stale.Warnings, powermetricsUnavailableWarning) != 1 ||
		countString(stale.Warnings, processAttributionUnavailableWarning) != 1 {
		t.Fatalf("stale auxiliary warnings=%q", stale.Warnings)
	}
	if len(stale.Attribution.Apps) != 1 || stale.Attribution.Apps[0].EstimatedEnergyWh != energyBeforeFailure {
		t.Fatalf("stale sample changed attribution energy: %+v", stale.Attribution)
	}
	if got := persistedSampleCount(t, sessionStore); got != 2 {
		t.Fatalf("persisted samples after stale transition=%d, want 2", got)
	}
	var transitionErr error
	select {
	case transitionErr = <-manager.Errors():
	case <-time.After(time.Second):
		t.Fatal("stale transition error was not reported")
	}
	if !strings.Contains(transitionErr.Error(), "sample became stale") {
		t.Fatalf("stale transition error=%v", transitionErr)
	}

	auxiliaryRecoveryAt := base.Add(8 * time.Second)
	manager.mu.Lock()
	manager.latestPM = PowermetricsSnapshot{Timestamp: auxiliaryRecoveryAt, Status: "ok"}
	manager.latestProcesses = []model.ProcessActivity{activity}
	manager.latestProcessesAt = auxiliaryRecoveryAt
	manager.processStatus = "ok"
	manager.mu.Unlock()
	staleAgain := emit(auxiliaryRecoveryAt, false)
	if countString(staleAgain.Warnings, staleBatteryWarning) != 1 {
		t.Fatalf("repeated stale warnings=%q", staleAgain.Warnings)
	}
	if staleAgain.CollectorStatus["powermetrics"] != "ok" ||
		staleAgain.CollectorStatus["process_attribution"] != "ok" {
		t.Fatalf("recovered auxiliary statuses=%v", staleAgain.CollectorStatus)
	}
	if countString(staleAgain.Warnings, powermetricsUnavailableWarning) != 0 ||
		countString(staleAgain.Warnings, processAttributionUnavailableWarning) != 0 {
		t.Fatalf("recovered auxiliary warnings=%q", staleAgain.Warnings)
	}
	if staleAgain.Timestamp != second.Timestamp || staleAgain.Sequence != second.Sequence {
		t.Fatalf("auxiliary recovery changed stale identity: %+v", staleAgain)
	}
	select {
	case err := <-manager.Errors():
		t.Fatalf("repeated stale transition error: %v", err)
	default:
	}
	if got := persistedSampleCount(t, sessionStore); got != 2 {
		t.Fatalf("persisted samples after repeated stale view=%d, want 2", got)
	}

	recoveredAt := base.Add(9 * time.Second)
	recoverySnapshot := state.latest
	recoverySnapshot.Battery.CollectedAt = recoveredAt
	recoverySnapshot.Battery.NetWatts = -15
	_, recoveryDetected := manager.recordBatteryReceipt(
		&state,
		recoverySnapshot,
		recoveredAt,
		interval,
	)
	if !recoveryDetected || manager.batteryContinuityGeneration != 1 {
		t.Fatalf(
			"observed-stale recovery detected=%t continuity generation=%d, want true/1",
			recoveryDetected,
			manager.batteryContinuityGeneration,
		)
	}
	recovered := emit(recoveredAt, true)
	if recovered.Sequence != second.Sequence+1 || recovered.Timestamp != recoveredAt {
		t.Fatalf("recovered identity=%s/%d, want %s/%d", recovered.Timestamp, recovered.Sequence, recoveredAt, second.Sequence+1)
	}
	if recovered.CollectorStatus["apple_smart_battery"] != "ok" {
		t.Fatalf("recovered collector status=%q", recovered.CollectorStatus["apple_smart_battery"])
	}
	if recovered.CollectorStatus[model.BatteryContinuityStatusKey] != model.BatteryContinuityGapBeforeSampleStatus {
		t.Fatalf("recovered continuity status=%v", recovered.CollectorStatus)
	}
	if countString(recovered.Warnings, staleBatteryWarning) != 0 {
		t.Fatalf("recovered warnings still stale: %q", recovered.Warnings)
	}
	if len(recovered.Attribution.Apps) != 1 || recovered.Attribution.Apps[0].EstimatedEnergyWh != energyBeforeFailure {
		t.Fatalf("recovery charged stale gap to app energy: %+v", recovered.Attribution)
	}
	if got := persistedSampleCount(t, sessionStore); got != 3 {
		t.Fatalf("persisted samples after recovery=%d, want 3", got)
	}

	continuousAt := base.Add(10 * time.Second)
	continuousSnapshot := state.latest
	continuousSnapshot.Battery.CollectedAt = continuousAt
	_, continuousRecovered := manager.recordBatteryReceipt(
		&state,
		continuousSnapshot,
		continuousAt,
		interval,
	)
	if continuousRecovered {
		t.Fatal("continuous receipt after recovery was classified as another gap")
	}
	continuous := emit(continuousAt, true)
	if _, repeated := continuous.CollectorStatus[model.BatteryContinuityStatusKey]; repeated {
		t.Fatalf("continuity marker repeated after durable recovery: %v", continuous.CollectorStatus)
	}
	if continuous.Attribution.Apps[0].EstimatedEnergyWh <= energyBeforeFailure {
		t.Fatalf("continuous energy did not resume: %+v", continuous.Attribution)
	}
	if got := persistedSampleCount(t, sessionStore); got != 4 {
		t.Fatalf("persisted samples after continuous recovery=%d, want 4", got)
	}

	artifact, err := report.Generate(sessionStore.Dir)
	if err != nil {
		t.Fatal(err)
	}
	wantDischarged := (12.0 + 15.0) / 3600.0
	if math.Abs(artifact.Summary.EnergyDischargedWh-wantDischarged) > 1e-12 {
		t.Fatalf(
			"report integrated stale battery gap: got=%g want=%g",
			artifact.Summary.EnergyDischargedWh,
			wantDischarged,
		)
	}
	if countString(
		artifact.Summary.Warnings,
		"energy integration skipped 1 mandatory battery continuity gap(s)",
	) != 1 {
		t.Fatalf("report continuity warnings=%q", artifact.Summary.Warnings)
	}
}

func TestBatteryReceiptGapResetsAttributionWithoutStaleFrame(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	cfg := config.Default()
	cfg.AppAttribution = true
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	manager.session = model.Session{ID: "between-deadlines"}
	manager.processStatus = "ok"
	activity := model.ProcessActivity{Key: "app", Name: "App", CPUTimeMSPerS: 1000}
	state := batteryEmissionState{}
	snapshot := BatterySnapshot{
		Battery: model.BatterySample{
			PowerSource: "Battery Power",
			State:       "discharging",
			NetWatts:    -12,
		},
		Diagnostics: BatteryDiagnostics{Status: map[string]string{
			"apple_smart_battery": "ok",
		}},
	}
	receiveAndEmit := func(now time.Time) (model.PowerSample, bool) {
		snapshot.Battery.CollectedAt = now
		_, recovered := manager.recordBatteryReceipt(&state, snapshot, now, time.Second)
		manager.mu.Lock()
		manager.latestPM = PowermetricsSnapshot{Timestamp: now, Status: "ok"}
		manager.latestProcesses = []model.ProcessActivity{activity}
		manager.latestProcessesAt = now
		manager.processStatus = "ok"
		manager.mu.Unlock()
		manager.emitCurrentSample(
			context.Background(),
			&state,
			now,
			time.Second,
			time.Second,
			time.Second,
			false,
			true,
			false,
		)
		return <-manager.Samples(), recovered
	}

	_, firstRecovered := receiveAndEmit(base)
	if firstRecovered {
		t.Fatal("first receipt was classified as recovery")
	}
	second, secondRecovered := receiveAndEmit(base.Add(time.Second))
	if secondRecovered {
		t.Fatal("continuous receipt was classified as recovery")
	}
	energyBeforeGap := second.Attribution.Apps[0].EstimatedEnergyWh

	recovered, gapDetected := receiveAndEmit(base.Add(9 * time.Second))
	if !gapDetected || state.stale {
		t.Fatalf("between-deadlines gap detected=%t stale=%t", gapDetected, state.stale)
	}
	if recovered.Attribution.Apps[0].EstimatedEnergyWh != energyBeforeGap {
		t.Fatalf("receipt gap accrued app energy: before=%g after=%g", energyBeforeGap, recovered.Attribution.Apps[0].EstimatedEnergyWh)
	}
	if recovered.CollectorStatus[model.BatteryContinuityStatusKey] != model.BatteryContinuityGapBeforeSampleStatus {
		t.Fatalf("live recovery continuity status=%v", recovered.CollectorStatus)
	}

	continuous, continuousRecovered := receiveAndEmit(base.Add(10 * time.Second))
	if continuousRecovered {
		t.Fatal("continuous post-recovery receipt was classified as another gap")
	}
	if _, repeated := continuous.CollectorStatus[model.BatteryContinuityStatusKey]; repeated {
		t.Fatalf("live-only continuity marker repeated: %v", continuous.CollectorStatus)
	}
	if continuous.Attribution.Apps[0].EstimatedEnergyWh <= energyBeforeGap {
		t.Fatalf("post-gap app energy did not resume: %+v", continuous.Attribution)
	}
}

func TestBatteryReceiptGapUsesInclusiveFreshnessBoundary(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	manager, err := NewManager(config.Default())
	if err != nil {
		t.Fatal(err)
	}
	newState := func() batteryEmissionState {
		return batteryEmissionState{haveBattery: true, receivedAt: base}
	}

	boundary := newState()
	_, recovered := manager.recordBatteryReceipt(
		&boundary,
		BatterySnapshot{},
		base.Add(5*time.Second),
		time.Second,
	)
	if recovered || boundary.resetAttributionPending {
		t.Fatalf("inclusive freshness boundary was classified as a gap: %+v", boundary)
	}

	beyond := newState()
	_, recovered = manager.recordBatteryReceipt(
		&beyond,
		BatterySnapshot{},
		base.Add(5*time.Second+time.Nanosecond),
		time.Second,
	)
	if !recovered || !beyond.resetAttributionPending {
		t.Fatalf("receipt beyond freshness boundary was accepted: %+v", beyond)
	}
}

func TestContinuityMarkerSurvivesPendingOffersUntilDurableBoundaries(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.AppAttribution = false
	cfg.SQLite = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sessionStore, err := store.NewSessionWithOptions(
		cfg.DataDir,
		model.Session{ID: "continuity-flush", StartedAt: base},
		store.SessionOptions{SampleLogging: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessionStore.Close()
	manager.store = sessionStore
	manager.session = sessionStore.Session
	state := batteryEmissionState{
		haveBattery: true,
		receivedAt:  base,
		latest: BatterySnapshot{
			Battery: model.BatterySample{
				CollectedAt: base,
				PowerSource: "Battery Power",
				State:       "discharging",
				NetWatts:    -10,
			},
			Diagnostics: BatteryDiagnostics{Status: map[string]string{
				"apple_smart_battery": "ok",
			}},
		},
	}
	emit := func(now time.Time, durable bool) model.PowerSample {
		manager.emitCurrentSample(
			context.Background(),
			&state,
			now,
			time.Second,
			time.Second,
			time.Second,
			true,
			true,
			durable,
		)
		return <-manager.Samples()
	}

	_ = emit(base, true)
	_ = emit(base.Add(6*time.Second), false)
	state.latest.Battery.CollectedAt = base.Add(7 * time.Second)
	state.receivedAt = state.latest.Battery.CollectedAt
	firstRecovery := emit(state.receivedAt, false)
	if firstRecovery.CollectorStatus[model.BatteryContinuityStatusKey] != model.BatteryContinuityGapBeforeSampleStatus {
		t.Fatalf("offered recovery marker=%v", firstRecovery.CollectorStatus)
	}
	state.latest.Battery.CollectedAt = base.Add(8 * time.Second)
	state.receivedAt = state.latest.Battery.CollectedAt
	secondOffer := emit(state.receivedAt, false)
	if secondOffer.CollectorStatus[model.BatteryContinuityStatusKey] != model.BatteryContinuityGapBeforeSampleStatus {
		t.Fatalf("marker was consumed by a non-durable offer: %v", secondOffer.CollectorStatus)
	}
	if err := manager.FlushPending(); err != nil {
		t.Fatal(err)
	}

	state.latest.Battery.CollectedAt = base.Add(9 * time.Second)
	state.receivedAt = state.latest.Battery.CollectedAt
	afterFlush := emit(state.receivedAt, true)
	if _, repeated := afterFlush.CollectorStatus[model.BatteryContinuityStatusKey]; repeated {
		t.Fatalf("marker repeated after boundary flush: %v", afterFlush.CollectorStatus)
	}

	_ = emit(base.Add(15*time.Second), false)
	state.latest.Battery.CollectedAt = base.Add(16 * time.Second)
	state.receivedAt = state.latest.Battery.CollectedAt
	snapshotRecovery := emit(state.receivedAt, false)
	if snapshotRecovery.CollectorStatus[model.BatteryContinuityStatusKey] != model.BatteryContinuityGapBeforeSampleStatus {
		t.Fatalf("snapshot-boundary recovery marker=%v", snapshotRecovery.CollectorStatus)
	}
	if _, err := manager.Snapshot(); err != nil {
		t.Fatal(err)
	}
	state.latest.Battery.CollectedAt = base.Add(17 * time.Second)
	state.receivedAt = state.latest.Battery.CollectedAt
	afterSnapshot := emit(state.receivedAt, true)
	if _, repeated := afterSnapshot.CollectorStatus[model.BatteryContinuityStatusKey]; repeated {
		t.Fatalf("marker repeated after snapshot boundary: %v", afterSnapshot.CollectorStatus)
	}

	samples := readPersistedSamples(t, sessionStore)
	markerCount := 0
	for _, sample := range samples {
		if sample.CollectorStatus[model.BatteryContinuityStatusKey] == model.BatteryContinuityGapBeforeSampleStatus {
			markerCount++
		}
	}
	if markerCount != 2 {
		t.Fatalf("persisted continuity markers=%d want=2; samples=%+v", markerCount, samples)
	}
}

func persistedSampleCount(t *testing.T, sessionStore *store.SessionStore) int {
	t.Helper()
	if err := sessionStore.Flush(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(sessionStore.Dir, "samples.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(data, []byte{'\n'})
}

func readPersistedSamples(t *testing.T, sessionStore *store.SessionStore) []model.PowerSample {
	t.Helper()
	if err := sessionStore.Flush(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionStore.Dir, "samples.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var samples []model.PowerSample
	if err := store.ReadJSONLPrefix[model.PowerSample](path, info.Size(), func(sample model.PowerSample) error {
		samples = append(samples, sample)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return samples
}

func countString(values []string, target string) int {
	count := 0
	for _, value := range values {
		if value == target {
			count++
		}
	}
	return count
}

func TestNewManagerMarksDisabledAttribution(t *testing.T) {
	cfg := config.Default()
	cfg.AppAttribution = false
	manager, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if manager.processStatus != "disabled" {
		t.Fatalf("process status=%q want=disabled", manager.processStatus)
	}
}

func TestWarningsDoNotReportDisabledAttribution(t *testing.T) {
	warnings := warningsFor(
		model.BatterySample{},
		model.AdapterSample{},
		model.ThermalSample{},
		PowermetricsSnapshot{Timestamp: time.Now()},
		nil,
		false,
	)
	for _, warning := range warnings {
		if warning == "process attribution unavailable" {
			t.Fatal("disabled app attribution was reported as unavailable")
		}
	}
}

func TestBuildSessionRecordsEffectiveRuntimeSettings(t *testing.T) {
	cfg := config.Default()
	settings, err := config.SettingsForProfile(config.ProfileLowOverhead)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Runtime = settings
	cfg.AppAttribution = false
	cfg.TopApps = 37
	cfg.SQLite = false
	cfg.SafeMode = true
	metadata := map[string]string{"command": "monitor"}
	session := buildSession(context.Background(), cfg, metadata)
	metadata["command"] = "changed"
	if !config.RuntimeSettingsEqual(session.RuntimeSettings, settings) {
		t.Fatalf("runtime settings=%+v want=%+v", session.RuntimeSettings, settings)
	}
	if session.Metadata["command"] != "monitor" {
		t.Fatalf("session metadata was not cloned: %+v", session.Metadata)
	}
	if session.EffectiveOptions == nil ||
		session.EffectiveOptions.AppAttribution ||
		session.EffectiveOptions.TopApps != 37 ||
		session.EffectiveOptions.SQLiteMirror ||
		!session.EffectiveOptions.SafeMode {
		t.Fatalf("effective options=%+v", session.EffectiveOptions)
	}
}

func TestPublishLatestSampleReplacesUnreadValue(t *testing.T) {
	ctx := context.Background()
	out := make(chan model.PowerSample, 1)
	if replaced := publishLatestSample(ctx, out, model.PowerSample{Sequence: 1}); replaced {
		t.Fatal("first frame unexpectedly replaced another frame")
	}
	if replaced := publishLatestSample(ctx, out, model.PowerSample{Sequence: 2}); !replaced {
		t.Fatal("second frame should replace the unread first frame")
	}
	select {
	case sample := <-out:
		if sample.Sequence != 2 {
			t.Fatalf("sequence=%d want=2", sample.Sequence)
		}
	default:
		t.Fatal("expected latest sample")
	}
}

func TestIndependentLiveAndLoggingDeadlines(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	live := base.Add(time.Minute)
	log := base.Add(500 * time.Millisecond)
	if got := nextSampleDeadline(live, log, true); !got.Equal(log) {
		t.Fatalf("deadline=%s want log=%s", got, log)
	}
	if got := nextSampleDeadline(live, log, false); !got.Equal(live) {
		t.Fatalf("live-only deadline=%s want live=%s", got, live)
	}
	if got := advanceDeadline(log, 500*time.Millisecond, base.Add(2100*time.Millisecond)); !got.Equal(base.Add(2500 * time.Millisecond)) {
		t.Fatalf("advanced deadline=%s want=%s", got, base.Add(2500*time.Millisecond))
	}
}

func TestCollectPowermetricsCandidatesFallsBackUntilValid(t *testing.T) {
	candidates := [][]string{
		{"-n", "/usr/bin/powermetrics", "--samplers", "first"},
		{"-n", "/usr/bin/powermetrics", "--samplers", "second"},
		{"-n", "/usr/bin/powermetrics", "--samplers", "third"},
	}
	var calls [][]string
	runner := func(_ context.Context, _ int, name string, args ...string) (execx.Result, error) {
		if name != "/usr/bin/sudo" {
			t.Fatalf("command=%q", name)
		}
		calls = append(calls, append([]string(nil), args...))
		switch len(calls) {
		case 1:
			return execx.Result{}, errors.New("unsupported sampler")
		case 2:
			return execx.Result{Stdout: []byte("not a plist")}, nil
		default:
			return execx.Result{Stdout: append(fixture(t, "powermetrics.plist"), 0)}, nil
		}
	}

	snapshot, warning, err := collectPowermetricsCandidates(
		context.Background(), candidates, runner,
	)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Status != "ok" || warning != "" {
		t.Fatalf("snapshot=%+v warning=%q", snapshot, warning)
	}
	if len(calls) != 3 {
		t.Fatalf("calls=%d want=3", len(calls))
	}
	for _, args := range calls {
		if len(args) < 4 || args[2] != "-n" || args[3] != "1" {
			t.Fatalf("one-shot arguments missing: %v", args)
		}
	}
	if candidates[0][2] != "--samplers" {
		t.Fatalf("candidate arguments were mutated: %v", candidates[0])
	}
}

func TestCollectPowermetricsCandidatesReportsInvalidAndUnavailable(t *testing.T) {
	candidates := [][]string{{"-n", "/usr/bin/powermetrics"}}
	t.Run("invalid", func(t *testing.T) {
		runner := func(context.Context, int, string, ...string) (execx.Result, error) {
			return execx.Result{Stdout: []byte("not a plist")}, nil
		}
		snapshot, warning, err := collectPowermetricsCandidates(context.Background(), candidates, runner)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Status != "invalid" || warning == "" {
			t.Fatalf("snapshot=%+v warning=%q", snapshot, warning)
		}
	})
	t.Run("unavailable", func(t *testing.T) {
		runner := func(context.Context, int, string, ...string) (execx.Result, error) {
			return execx.Result{}, errors.New("not supported")
		}
		snapshot, warning, err := collectPowermetricsCandidates(context.Background(), candidates, runner)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Status != "unavailable" || warning == "" {
			t.Fatalf("snapshot=%+v warning=%q", snapshot, warning)
		}
	})
}

func TestCollectPowermetricsCandidatesDoesNotAcceptOlderValidFrame(t *testing.T) {
	for _, test := range []struct {
		name   string
		latest []byte
	}{
		{
			name:   "invalid dictionary",
			latest: []byte(`<?xml version="1.0"?><plist version="1.0"><dict><key>processor</key><dict><key>cpu_power_w</key><real>1</real></dict></dict></plist>`),
		},
		{
			name:   "non dictionary",
			latest: []byte(`<?xml version="1.0"?><plist version="1.0"><string>not a sample</string></plist>`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := append([]byte(nil), fixture(t, "powermetrics.plist")...)
			output = append(output, 0)
			output = append(output, test.latest...)
			runner := func(context.Context, int, string, ...string) (execx.Result, error) {
				return execx.Result{Stdout: output}, nil
			}
			snapshot, _, err := collectPowermetricsCandidates(
				context.Background(),
				[][]string{{"-n", "/usr/bin/powermetrics"}},
				runner,
			)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Status != "invalid" {
				t.Fatalf("status=%q want invalid", snapshot.Status)
			}
		})
	}
}

func TestCollectPowermetricsCandidatesPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runner := func(context.Context, int, string, ...string) (execx.Result, error) {
		cancel()
		return execx.Result{}, context.Canceled
	}
	_, _, err := collectPowermetricsCandidates(
		ctx,
		[][]string{{"-n", "/usr/bin/powermetrics"}},
		runner,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v want context cancellation", err)
	}
}

func TestPrimaryLoadDoesNotPromotePrivateRegistryPowerWithoutUnitEvidence(t *testing.T) {
	battery := model.BatterySample{
		PowerSource:               "AC Power",
		BMSSystemPowerW:           42,
		SystemEffectiveTotalLoadW: 50,
	}
	got, source := primaryLoad(battery, model.ComponentSample{PackageWatts: 7})
	if got != 7 || source != "powermetrics package estimate" {
		t.Fatalf("load=%v source=%q", got, source)
	}

	got, source = primaryLoad(battery, model.ComponentSample{})
	if got != 0 || source != "unavailable" {
		t.Fatalf("load=%v source=%q", got, source)
	}
}

func TestComposeOneShotSamplePreservesClonedDiagnosticsAndPowermetricsStatus(t *testing.T) {
	battery := BatterySnapshot{
		Battery: model.BatterySample{PowerSource: "Battery Power", NetWatts: -10},
		Diagnostics: BatteryDiagnostics{
			Status:   map[string]string{"apple_smart_battery": "ok"},
			Warnings: []string{"optional battery source unavailable"},
		},
	}
	pm := PowermetricsSnapshot{
		Status: "invalid",
		Components: model.ComponentSample{
			Clusters: []model.ClusterSample{{Name: "P0"}},
		},
	}
	sample := composeOneShotSample(
		battery,
		pm,
		"powermetrics sample invalid",
	)
	if sample.CollectorStatus["apple_smart_battery"] != "ok" ||
		sample.CollectorStatus["powermetrics"] != "invalid" {
		t.Fatalf("statuses=%v", sample.CollectorStatus)
	}
	if len(sample.Warnings) != 2 || sample.Warnings[1] != "powermetrics sample invalid" {
		t.Fatalf("warnings=%v", sample.Warnings)
	}
	if sample.PrimaryLoadW != 10 {
		t.Fatalf("primary load=%v want=10", sample.PrimaryLoadW)
	}

	battery.Diagnostics.Status["apple_smart_battery"] = "changed"
	battery.Diagnostics.Warnings[0] = "changed"
	pm.Components.Clusters[0].Name = "changed"
	if sample.CollectorStatus["apple_smart_battery"] != "ok" ||
		sample.Warnings[0] != "optional battery source unavailable" ||
		sample.Components.Clusters[0].Name != "P0" {
		t.Fatalf("one-shot sample aliases collector inputs: %+v", sample)
	}

	sample.CollectorStatus["apple_smart_battery"] = "sample changed"
	sample.Warnings[0] = "sample changed"
	sample.Components.Clusters[0].Name = "sample changed"
	if battery.Diagnostics.Status["apple_smart_battery"] != "changed" ||
		battery.Diagnostics.Warnings[0] != "changed" ||
		pm.Components.Clusters[0].Name != "changed" {
		t.Fatal("collector inputs alias the one-shot sample")
	}
}

func TestComposeOneShotSnapshotPreservesExplicitAvailability(t *testing.T) {
	battery := BatterySnapshot{
		Availability: BatteryFieldAvailability{
			Percent:      true,
			NetWatts:     true,
			VoltageV:     true,
			CurrentA:     true,
			TemperatureC: true,
			AdapterWatts: true,
		},
	}
	snapshot := composeOneShotSnapshot(
		battery,
		PowermetricsSnapshot{Status: "ok"},
		"",
	)
	want := OneShotFieldAvailability{
		BatteryPercent:      true,
		NetBatteryWatts:     true,
		BatteryVoltageV:     true,
		BatteryCurrentA:     true,
		BatteryTemperatureC: true,
		AdapterWatts:        true,
		CPUPowerW:           true,
		GPUPowerW:           true,
	}
	if snapshot.Availability != want {
		t.Fatalf("availability=%+v want=%+v", snapshot.Availability, want)
	}

	snapshot = composeOneShotSnapshot(
		BatterySnapshot{},
		PowermetricsSnapshot{Status: "invalid"},
		"",
	)
	if snapshot.Availability != (OneShotFieldAvailability{}) {
		t.Fatalf("unavailable fields were promoted: %+v", snapshot.Availability)
	}
}
