// Package parity compares the Go collector with the active legacy
// compatibility collector.
package parity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/collector"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/legacy"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

var tolerances = map[string]float64{
	"battery_percent":   2,
	"net_battery_watts": 8,
	"battery_voltage_v": 1,
	"battery_current_a": 1,
	"battery_temp_c":    3,
	"adapter_watts":     15,
	"cpu_power_w":       12,
	"gpu_power_w":       12,
}

const (
	iterationTimeout = 30 * time.Second
	iterationPause   = time.Second
)

// Run executes live parity checks and writes a stable JSON report.
func Run(ctx context.Context, legacyDir, out string, iterations int) (model.ParityReport, error) {
	return runWithCollectors(
		ctx,
		out,
		iterations,
		collectGoSample,
		func(pairCtx context.Context) (model.PowerSample, error) {
			return collectLegacySample(pairCtx, legacyDir)
		},
		iterationTimeout,
		iterationPause,
	)
}

func collectGoSample(ctx context.Context) (model.PowerSample, error) {
	snapshot, err := collector.CollectOnceDetailed(ctx)
	return validateGoOneShot(snapshot, err)
}

func validateGoOneShot(
	snapshot collector.OneShotSnapshot,
	collectionErr error,
) (model.PowerSample, error) {
	if collectionErr != nil {
		return snapshot.Sample, collectionErr
	}
	availability := snapshot.Availability
	fields := []struct {
		name      string
		available bool
	}{
		{name: "battery_percent", available: availability.BatteryPercent},
		{name: "net_battery_watts", available: availability.NetBatteryWatts},
		{name: "battery_voltage_v", available: availability.BatteryVoltageV},
		{name: "battery_current_a", available: availability.BatteryCurrentA},
		{name: "battery_temp_c", available: availability.BatteryTemperatureC},
		{name: "adapter_watts", available: availability.AdapterWatts},
		{name: "cpu_power_w", available: availability.CPUPowerW},
		{name: "gpu_power_w", available: availability.GPUPowerW},
	}
	missing := make([]string, 0, len(fields))
	for _, field := range fields {
		if !field.available {
			missing = append(missing, field.name)
		}
	}
	if len(missing) > 0 {
		return snapshot.Sample, fmt.Errorf(
			"required fields unavailable: %s",
			strings.Join(missing, ", "),
		)
	}
	return snapshot.Sample, nil
}

func runWithCollectors(
	ctx context.Context,
	out string,
	iterations int,
	goCollector sampleCollector,
	legacyCollector sampleCollector,
	timeout time.Duration,
	pause time.Duration,
) (model.ParityReport, error) {
	if ctx == nil {
		return model.ParityReport{}, errors.New("parity context must not be nil")
	}
	if goCollector == nil || legacyCollector == nil {
		return model.ParityReport{}, errors.New("parity collectors must not be nil")
	}
	if iterations < 1 {
		iterations = 1
	}
	if timeout <= 0 {
		return model.ParityReport{}, errors.New("parity iteration timeout must be positive")
	}
	report := model.ParityReport{
		Schema:     version.ParitySchema,
		CreatedAt:  time.Now(),
		Iterations: iterations,
		Passed:     true,
	}

	for i := 0; i < iterations; i++ {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		iterationCtx, cancelIteration := context.WithTimeout(ctx, timeout)
		goSample, goErr, oldSample, legacyErr := collectPair(
			iterationCtx,
			goCollector,
			legacyCollector,
		)
		iterationErr := iterationCtx.Err()
		cancelIteration()
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if errors.Is(iterationErr, context.DeadlineExceeded) {
			report.Errors = append(
				report.Errors,
				fmt.Sprintf("iteration %d timed out after %s", i+1, timeout),
			)
			report.Passed = false
		} else {
			goErr = validateCollectedSample(goSample, goErr)
			legacyErr = validateCollectedSample(oldSample, legacyErr)
			if goErr != nil {
				report.Errors = append(
					report.Errors,
					fmt.Sprintf("iteration %d go collector: %v", i+1, goErr),
				)
				report.Passed = false
			}
			if legacyErr != nil {
				report.Errors = append(
					report.Errors,
					fmt.Sprintf("iteration %d legacy collector: %v", i+1, legacyErr),
				)
				report.Passed = false
			}
			if goErr == nil && legacyErr == nil {
				differences, passed := compareSamples(goSample, oldSample)
				report.Differences = append(report.Differences, differences...)
				report.Passed = report.Passed && passed
			}
		}

		if i+1 < iterations && pause > 0 {
			timer := time.NewTimer(pause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return report, ctx.Err()
			case <-timer.C:
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return report, err
	}
	if out != "" {
		if err := writeAtomicJSON(out, report); err != nil {
			return report, fmt.Errorf("write parity report: %w", err)
		}
	}
	return report, nil
}

func validateCollectedSample(sample model.PowerSample, collectionErr error) error {
	if collectionErr != nil {
		return collectionErr
	}
	status := sample.CollectorStatus["powermetrics"]
	if status != "ok" {
		return fmt.Errorf("powermetrics status is %q, want %q", status, "ok")
	}
	for _, field := range comparableFields(sample) {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) {
			return fmt.Errorf("%s is not finite", field.name)
		}
	}
	return nil
}

type comparableField struct {
	name  string
	value float64
}

func comparableFields(sample model.PowerSample) []comparableField {
	return []comparableField{
		{name: "battery_percent", value: sample.Battery.Percent},
		{name: "net_battery_watts", value: sample.Battery.NetWatts},
		{name: "battery_voltage_v", value: sample.Battery.VoltageV},
		{name: "battery_current_a", value: sample.Battery.CurrentA},
		{name: "battery_temp_c", value: sample.Battery.TemperatureC},
		{name: "adapter_watts", value: sample.Adapter.RatedWatts},
		{name: "cpu_power_w", value: sample.Components.CPUWatts},
		{name: "gpu_power_w", value: sample.Components.GPUWatts},
	}
}

type sampleCollector func(context.Context) (model.PowerSample, error)

func collectPair(
	ctx context.Context,
	goCollector sampleCollector,
	legacyCollector sampleCollector,
) (model.PowerSample, error, model.PowerSample, error) {
	type result struct {
		sample model.PowerSample
		err    error
	}
	goResult := make(chan result, 1)
	legacyResult := make(chan result, 1)
	go func() {
		sample, err := goCollector(ctx)
		goResult <- result{sample: sample, err: err}
	}()
	go func() {
		sample, err := legacyCollector(ctx)
		legacyResult <- result{sample: sample, err: err}
	}()
	left := <-goResult
	right := <-legacyResult
	return left.sample, left.err, right.sample, right.err
}

func collectLegacySample(ctx context.Context, legacyDir string) (model.PowerSample, error) {
	if legacyDir == "" {
		return model.PowerSample{}, errors.New("legacy directory must not be empty")
	}
	tmp, err := os.CreateTemp("", "macpower_legacy_*.csv")
	if err != nil {
		return model.PowerSample{}, fmt.Errorf("create legacy output: %w", err)
	}
	path := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return model.PowerSample{}, fmt.Errorf("close legacy output: %w", err)
	}
	defer os.Remove(path)

	commandCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = execx.Run(
		commandCtx,
		8<<20,
		legacy.Python(),
		filepath.Join(legacyDir, "mac_power_watch.py"),
		"--once",
		"--plain",
		"--powermetrics",
		"--powermetrics-every", "1",
		"--powermetrics-sample-ms", "1000",
		"--no-app-power",
		"--no-debug-json",
		"--log", path,
	)
	if err != nil {
		return model.PowerSample{}, err
	}
	old, err := legacy.ReadLatestParityCSVRow(path)
	if err != nil {
		return model.PowerSample{}, fmt.Errorf("read legacy CSV: %w", err)
	}
	return old, nil
}

func compareSamples(current, legacySample model.PowerSample) ([]model.ParityDifference, bool) {
	currentFields := comparableFields(current)
	legacyFields := comparableFields(legacySample)
	differences := make([]model.ParityDifference, 0, len(currentFields))
	passed := true
	for index, currentField := range currentFields {
		legacyField := legacyFields[index]
		tolerance := tolerances[currentField.name]
		difference := math.Abs(currentField.value - legacyField.value)
		pass := difference <= tolerance
		differences = append(differences, model.ParityDifference{
			Field:        currentField.name,
			GoValue:      currentField.value,
			LegacyValue:  legacyField.value,
			AbsoluteDiff: difference,
			Tolerance:    tolerance,
			Pass:         pass,
		})
		passed = passed && pass
	}
	return differences, passed
}

func writeAtomicJSON(path string, value any) error {
	if path == "" {
		return errors.New("output path must not be empty")
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".parity-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
