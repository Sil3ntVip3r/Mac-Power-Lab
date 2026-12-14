package parity

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/collector"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

func TestCompareSamples(t *testing.T) {
	current := model.PowerSample{}
	legacy := model.PowerSample{}
	current.Battery.Percent = 50
	legacy.Battery.Percent = 51
	current.Components.CPUWatts = 30
	legacy.Components.CPUWatts = 60

	differences, passed := compareSamples(current, legacy)
	if passed {
		t.Fatal("expected CPU difference to fail")
	}
	if len(differences) != 8 {
		t.Fatalf("differences=%d", len(differences))
	}
}

func TestCompareSamplesTemperatureUsesSourceDefinedLegacyConversion(t *testing.T) {
	current := model.PowerSample{}
	current.Battery.TemperatureC = 26.85

	legacySample := model.PowerSample{}
	legacySample.Battery.TemperatureC = 26.85
	differences, passed := compareSamples(current, legacySample)
	if !passed {
		t.Fatalf("matching source-defined temperatures failed parity: %+v", differences)
	}

	// The former magnitude heuristic decoded the same raw Temperature=3000 as
	// 30 C. That difference exceeds the established temperature tolerance and
	// must remain visible if the active legacy decoder regresses.
	legacySample.Battery.TemperatureC = 30
	differences, passed = compareSamples(current, legacySample)
	if passed {
		t.Fatalf("heuristic temperature unexpectedly passed parity: %+v", differences)
	}
	for _, difference := range differences {
		if difference.Field == "battery_temp_c" {
			if difference.Pass || difference.AbsoluteDiff <= difference.Tolerance {
				t.Fatalf("temperature difference=%+v", difference)
			}
			return
		}
	}
	t.Fatal("battery temperature difference missing")
}

func TestWriteAtomicJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "report.json")
	if err := writeAtomicJSON(path, map[string]int{"value": 1}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\n  \"value\": 1\n}\n" {
		t.Fatalf("data=%q", data)
	}
}

func TestCollectPairRunsCollectorsConcurrently(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	collectorFn := func(name string) sampleCollector {
		return func(context.Context) (model.PowerSample, error) {
			started <- name
			<-release
			return model.PowerSample{}, nil
		}
	}
	done := make(chan struct{})
	go func() {
		_, _, _, _ = collectPair(context.Background(), collectorFn("go"), collectorFn("legacy"))
		close(done)
	}()
	seen := map[string]bool{<-started: true, <-started: true}
	if !seen["go"] || !seen["legacy"] {
		t.Fatalf("collectors did not both start: %v", seen)
	}
	close(release)
	<-done
}

func TestRunWithCollectorsWritesEightDifferencesPerIteration(t *testing.T) {
	sample := comparableSample("ok")
	path := filepath.Join(t.TempDir(), "parity.json")
	report, err := runWithCollectors(
		context.Background(),
		path,
		3,
		func(context.Context) (model.PowerSample, error) { return sample, nil },
		func(context.Context) (model.PowerSample, error) { return sample, nil },
		time.Second,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Passed || len(report.Errors) != 0 || len(report.Differences) != 24 {
		t.Fatalf("report=%+v", report)
	}
	var persisted model.ParityReport
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Schema != version.ParitySchema || !persisted.Passed || len(persisted.Differences) != 24 {
		t.Fatalf("persisted=%+v", persisted)
	}
}

func TestValidateGoOneShotRequiresExplicitFieldAvailability(t *testing.T) {
	tests := []struct {
		name   string
		field  string
		mutate func(*collector.OneShotFieldAvailability)
	}{
		{name: "battery percent", field: "battery_percent", mutate: func(value *collector.OneShotFieldAvailability) { value.BatteryPercent = false }},
		{name: "net battery watts", field: "net_battery_watts", mutate: func(value *collector.OneShotFieldAvailability) { value.NetBatteryWatts = false }},
		{name: "battery voltage", field: "battery_voltage_v", mutate: func(value *collector.OneShotFieldAvailability) { value.BatteryVoltageV = false }},
		{name: "battery current", field: "battery_current_a", mutate: func(value *collector.OneShotFieldAvailability) { value.BatteryCurrentA = false }},
		{name: "battery temperature", field: "battery_temp_c", mutate: func(value *collector.OneShotFieldAvailability) { value.BatteryTemperatureC = false }},
		{name: "adapter watts", field: "adapter_watts", mutate: func(value *collector.OneShotFieldAvailability) { value.AdapterWatts = false }},
		{name: "CPU power", field: "cpu_power_w", mutate: func(value *collector.OneShotFieldAvailability) { value.CPUPowerW = false }},
		{name: "GPU power", field: "gpu_power_w", mutate: func(value *collector.OneShotFieldAvailability) { value.GPUPowerW = false }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := availableOneShot(model.PowerSample{
				CollectorStatus: map[string]string{"powermetrics": "ok"},
			})
			test.mutate(&snapshot.Availability)
			_, err := validateGoOneShot(snapshot, nil)
			if err == nil || !strings.Contains(err.Error(), test.field) {
				t.Fatalf("error=%v want unavailable %s", err, test.field)
			}
		})
	}
}

func TestValidateGoOneShotAcceptsAvailableZeroValues(t *testing.T) {
	snapshot := availableOneShot(model.PowerSample{
		CollectorStatus: map[string]string{"powermetrics": "ok"},
	})
	sample, err := validateGoOneShot(snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCollectedSample(sample, nil); err != nil {
		t.Fatalf("measured zero rejected: %v", err)
	}
}

func TestRunWithCollectorsDoesNotCountIncompleteIteration(t *testing.T) {
	sample := comparableSample("ok")
	iteration := 0
	goCollector := func(context.Context) (model.PowerSample, error) {
		iteration++
		snapshot := availableOneShot(sample)
		if iteration == 2 {
			snapshot.Availability.BatteryTemperatureC = false
		}
		return validateGoOneShot(snapshot, nil)
	}
	report, err := runWithCollectors(
		context.Background(),
		"",
		3,
		goCollector,
		func(context.Context) (model.PowerSample, error) { return sample, nil },
		time.Second,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || len(report.Differences) != 16 || len(report.Errors) != 1 {
		t.Fatalf("report=%+v", report)
	}
	if !strings.Contains(report.Errors[0], "iteration 2 go collector") ||
		!strings.Contains(report.Errors[0], "battery_temp_c") {
		t.Fatalf("errors=%v", report.Errors)
	}
}

func TestRunWithCollectorsRequiresExactPowermetricsOK(t *testing.T) {
	for _, status := range []string{"", "OK", "starting", " ok "} {
		t.Run(strings.ReplaceAll(status, " ", "_"), func(t *testing.T) {
			goSample := comparableSample("ok")
			legacySample := comparableSample(status)
			report, err := runWithCollectors(
				context.Background(),
				"",
				1,
				func(context.Context) (model.PowerSample, error) { return goSample, nil },
				func(context.Context) (model.PowerSample, error) { return legacySample, nil },
				time.Second,
				0,
			)
			if err != nil {
				t.Fatal(err)
			}
			if report.Passed || len(report.Errors) != 1 || len(report.Differences) != 0 {
				t.Fatalf("report=%+v", report)
			}
			if !strings.Contains(report.Errors[0], "powermetrics status") {
				t.Fatalf("errors=%v", report.Errors)
			}
		})
	}
}

func TestRunWithCollectorsRejectsNonFiniteGoValueBeforeJSON(t *testing.T) {
	goSample := comparableSample("ok")
	goSample.Battery.Percent = math.NaN()
	report, err := runWithCollectors(
		context.Background(),
		filepath.Join(t.TempDir(), "parity.json"),
		1,
		func(context.Context) (model.PowerSample, error) { return goSample, nil },
		func(context.Context) (model.PowerSample, error) { return comparableSample("ok"), nil },
		time.Second,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "not finite") {
		t.Fatalf("report=%+v", report)
	}
}

func TestRunWithCollectorsInternalTimeoutWritesFailedV1Report(t *testing.T) {
	path := filepath.Join(t.TempDir(), "parity.json")
	var completed atomic.Int32
	blocked := func(ctx context.Context) (model.PowerSample, error) {
		<-ctx.Done()
		completed.Add(1)
		return model.PowerSample{}, ctx.Err()
	}
	start := time.Now()
	report, err := runWithCollectors(
		context.Background(), path, 1, blocked, blocked, 20*time.Millisecond, 0,
	)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("internal timeout was not bounded")
	}
	if report.Passed || len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "timed out") {
		t.Fatalf("report=%+v", report)
	}
	if completed.Load() != 2 {
		t.Fatalf("completed collectors=%d want=2", completed.Load())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted model.ParityReport
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Schema != version.ParitySchema || persisted.Passed {
		t.Fatalf("persisted=%+v", persisted)
	}
}

func TestRunWithCollectorsParentCancellationExitsAfterJoining(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 2)
	var completed atomic.Int32
	blocked := func(ctx context.Context) (model.PowerSample, error) {
		started <- struct{}{}
		<-ctx.Done()
		completed.Add(1)
		return model.PowerSample{}, ctx.Err()
	}
	path := filepath.Join(t.TempDir(), "parity.json")
	done := make(chan error, 1)
	go func() {
		_, err := runWithCollectors(ctx, path, 1, blocked, blocked, time.Minute, 0)
		done <- err
	}()
	<-started
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error=%v want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not exit promptly")
	}
	if completed.Load() != 2 {
		t.Fatalf("completed collectors=%d want=2", completed.Load())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("parent cancellation unexpectedly wrote report: %v", err)
	}
}

func comparableSample(status string) model.PowerSample {
	return model.PowerSample{
		Battery: model.BatterySample{
			Percent:      80,
			NetWatts:     -20,
			VoltageV:     12,
			CurrentA:     -1.5,
			TemperatureC: 33,
		},
		Adapter:         model.AdapterSample{RatedWatts: 70},
		Components:      model.ComponentSample{CPUWatts: 10, GPUWatts: 5},
		CollectorStatus: map[string]string{"powermetrics": status},
	}
}

func availableOneShot(sample model.PowerSample) collector.OneShotSnapshot {
	return collector.OneShotSnapshot{
		Sample: sample,
		Availability: collector.OneShotFieldAvailability{
			BatteryPercent:      true,
			NetBatteryWatts:     true,
			BatteryVoltageV:     true,
			BatteryCurrentA:     true,
			BatteryTemperatureC: true,
			AdapterWatts:        true,
			CPUPowerW:           true,
			GPUPowerW:           true,
		},
	}
}
