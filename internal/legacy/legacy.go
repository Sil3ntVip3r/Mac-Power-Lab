// Package legacy imports v0.x CSV and invokes compatibility scripts.
package legacy

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

const (
	maxLegacyCSVBytes       int64 = 32 << 20
	maxLegacyCSVRecords           = 100_000
	maxLegacyCSVColumns           = 4_096
	maxLegacyCSVFieldBytes        = 8 << 20
	maxLegacyCSVRecordBytes       = 16 << 20
)

type legacyCSVShapeLimits struct {
	records     int
	columns     int
	fieldBytes  int
	recordBytes int
}

func defaultLegacyCSVShapeLimits() legacyCSVShapeLimits {
	return legacyCSVShapeLimits{
		records:     maxLegacyCSVRecords,
		columns:     maxLegacyCSVColumns,
		fieldBytes:  maxLegacyCSVFieldBytes,
		recordBytes: maxLegacyCSVRecordBytes,
	}
}

// ReadLatestCSVRow imports the final row of a legacy monitor CSV.
func ReadLatestCSVRow(path string) (model.PowerSample, error) {
	headers, row, err := readLatestCSVRecord(path, false)
	if err != nil {
		return model.PowerSample{}, err
	}
	return decodeCSVRow(headers, row), nil
}

// ReadLatestParityCSVRow imports the final row of an active legacy monitor CSV
// using the complete schema required by the live parity comparison. Historical
// imports remain intentionally permissive through ReadLatestCSVRow.
func ReadLatestParityCSVRow(path string) (model.PowerSample, error) {
	headers, row, err := readLatestCSVRecord(path, true)
	if err != nil {
		return model.PowerSample{}, err
	}
	m := recordMap(headers, row)

	ts, err := parseLegacyTimestamp(m["timestamp"])
	if err != nil {
		return model.PowerSample{}, fmt.Errorf("legacy CSV timestamp: %w", err)
	}
	required := func(keys ...string) (float64, error) {
		for _, key := range keys {
			raw, present := m[key]
			if !present || strings.TrimSpace(raw) == "" {
				continue
			}
			value, parseErr := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if parseErr != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				return 0, fmt.Errorf("field %q must be a finite number", key)
			}
			return value, nil
		}
		return 0, fmt.Errorf("missing required field %q", keys[0])
	}

	batteryPercent, err := required("battery_percent")
	if err != nil {
		return model.PowerSample{}, err
	}
	netBatteryWatts, err := required("net_battery_watts")
	if err != nil {
		return model.PowerSample{}, err
	}
	batteryVoltage, err := required("battery_voltage_v")
	if err != nil {
		return model.PowerSample{}, err
	}
	batteryCurrent, err := required("battery_amperage_a", "battery_current_a")
	if err != nil {
		return model.PowerSample{}, err
	}
	batteryTemperature, err := required("battery_temp_c")
	if err != nil {
		return model.PowerSample{}, err
	}
	adapterWatts, err := required("adapter_reported_watts")
	if err != nil {
		return model.PowerSample{}, err
	}
	cpuWatts, err := required("cpu_power_w")
	if err != nil {
		return model.PowerSample{}, err
	}
	gpuWatts, err := required("gpu_power_w")
	if err != nil {
		return model.PowerSample{}, err
	}

	sample := model.PowerSample{
		Schema:    version.PowerSampleSchema,
		Timestamp: ts,
		Battery: model.BatterySample{
			Percent:      batteryPercent,
			PowerSource:  m["power_source"],
			VoltageV:     batteryVoltage,
			CurrentA:     batteryCurrent,
			NetWatts:     netBatteryWatts,
			TemperatureC: batteryTemperature,
		},
		Adapter:         model.AdapterSample{RatedWatts: adapterWatts},
		Components:      model.ComponentSample{CPUWatts: cpuWatts, GPUWatts: gpuWatts},
		PrimaryLoadW:    permissiveNumber(m, "primary_total_load_w", "whole_mac_watts_estimate"),
		CollectorStatus: legacyCollectorStatus(m),
	}
	sample.Battery.SetTemperatureAvailability(true, false, false, false)
	return sample, nil
}

func readLatestCSVRecord(path string, strict bool) ([]string, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxLegacyCSVBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read legacy CSV: %w", err)
	}
	if int64(len(data)) > maxLegacyCSVBytes {
		return nil, nil, fmt.Errorf("legacy CSV exceeds %d-byte input limit", maxLegacyCSVBytes)
	}
	if err := validateLegacyCSVShape(data, defaultLegacyCSVShapeLimits()); err != nil {
		return nil, nil, err
	}
	r := csv.NewReader(bytes.NewReader(data))
	headerRecord, err := r.Read()
	if err != nil {
		return nil, nil, err
	}
	headers := append([]string(nil), headerRecord...)
	r.FieldsPerRecord = len(headers)
	r.ReuseRecord = true
	var row []string
	for {
		v, e := r.Read()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			if strict {
				return nil, nil, fmt.Errorf("read legacy CSV record: %w", e)
			}
			break
		}
		// Keep one independent slice so ReuseRecord can recycle its parse buffer
		// without corrupting the last complete row when a malformed tail follows.
		row = append(row[:0], v...)
	}
	if len(row) != len(headers) {
		return nil, nil, errors.New("legacy CSV has no complete data row")
	}
	return headers, row, nil
}

// validateLegacyCSVShape bounds structural fan-out before encoding/csv can
// materialize a record containing millions of strings. It tracks quoted fields
// sufficiently to avoid counting embedded commas or newlines as separators;
// syntax validation remains the responsibility of encoding/csv so the
// historical reader can still recover the last complete row before a malformed
// tail.
func validateLegacyCSVShape(data []byte, limits legacyCSVShapeLimits) error {
	if limits.records < 1 || limits.columns < 1 || limits.fieldBytes < 1 || limits.recordBytes < 1 {
		return errors.New("legacy CSV structural limits must be positive")
	}
	records := 0
	columns := 1
	fieldBytes := 0
	recordBytes := 0
	inQuotes := false
	recordOpen := false

	checkField := func() error {
		if fieldBytes > limits.fieldBytes {
			return fmt.Errorf("legacy CSV field exceeds %d-byte limit", limits.fieldBytes)
		}
		return nil
	}
	checkRecord := func() error {
		if recordBytes > limits.recordBytes {
			return fmt.Errorf("legacy CSV record exceeds %d-byte limit", limits.recordBytes)
		}
		return nil
	}
	finishRecord := func() error {
		records++
		if records > limits.records {
			return fmt.Errorf("legacy CSV record count exceeds %d", limits.records)
		}
		columns = 1
		fieldBytes = 0
		recordBytes = 0
		recordOpen = false
		return nil
	}
	resetRecord := func() {
		columns = 1
		fieldBytes = 0
		recordBytes = 0
		recordOpen = false
	}

	for index := 0; index < len(data); index++ {
		value := data[index]
		recordOpen = true
		recordBytes++
		if err := checkRecord(); err != nil {
			return err
		}

		if inQuotes {
			fieldBytes++
			if err := checkField(); err != nil {
				return err
			}
			if value == '"' {
				if index+1 < len(data) && data[index+1] == '"' {
					index++
					fieldBytes++
					recordBytes++
					if err := checkField(); err != nil {
						return err
					}
					if err := checkRecord(); err != nil {
						return err
					}
				} else {
					inQuotes = false
				}
			}
			continue
		}

		switch value {
		case ',':
			columns++
			if columns > limits.columns {
				return fmt.Errorf("legacy CSV column count exceeds %d", limits.columns)
			}
			fieldBytes = 0
		case '\n':
			// encoding/csv ignores physically blank LF and CRLF lines. Keep
			// structural preflight compatible while the byte cap still bounds the
			// work required to scan arbitrarily many blank lines.
			blankLine := columns == 1 && (fieldBytes == 0 ||
				(fieldBytes == 1 && index > 0 && data[index-1] == '\r'))
			if blankLine {
				resetRecord()
				continue
			}
			if err := finishRecord(); err != nil {
				return err
			}
		case '"':
			atFieldStart := fieldBytes == 0
			fieldBytes++
			if err := checkField(); err != nil {
				return err
			}
			if atFieldStart {
				inQuotes = true
			}
		default:
			fieldBytes++
			if err := checkField(); err != nil {
				return err
			}
		}
	}
	if recordOpen {
		return finishRecord()
	}
	return nil
}

func decodeCSVRow(headers, row []string) model.PowerSample {
	m := recordMap(headers, row)
	ts, _ := parseLegacyTimestamp(m["timestamp"])
	temp, err := strconv.ParseFloat(m["battery_temp_c"], 64)
	sample := model.PowerSample{
		Schema:    version.PowerSampleSchema,
		Timestamp: ts,
		Battery: model.BatterySample{
			Percent:      permissiveNumber(m, "battery_percent"),
			PowerSource:  m["power_source"],
			VoltageV:     permissiveNumber(m, "battery_voltage_v"),
			CurrentA:     permissiveNumber(m, "battery_amperage_a", "battery_current_a"),
			NetWatts:     permissiveNumber(m, "net_battery_watts"),
			TemperatureC: temp,
		},
		Adapter:         model.AdapterSample{RatedWatts: permissiveNumber(m, "adapter_reported_watts")},
		Components:      model.ComponentSample{CPUWatts: permissiveNumber(m, "cpu_power_w"), GPUWatts: permissiveNumber(m, "gpu_power_w")},
		PrimaryLoadW:    permissiveNumber(m, "primary_total_load_w", "whole_mac_watts_estimate"),
		CollectorStatus: legacyCollectorStatus(m),
	}
	sample.Battery.SetTemperatureAvailability(err == nil && !math.IsNaN(temp) && !math.IsInf(temp, 0), false, false, false)
	return sample
}

func recordMap(headers, row []string) map[string]string {
	m := map[string]string{}
	for i, k := range headers {
		m[k] = row[i]
	}
	return m
}

func permissiveNumber(m map[string]string, keys ...string) float64 {
	for _, key := range keys {
		if value := m[key]; value != "" {
			parsed, _ := strconv.ParseFloat(value, 64)
			return parsed
		}
	}
	return 0
}

func parseLegacyTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, errors.New("must not be empty")
	}
	if parsed, err := time.ParseInLocation("2006-01-02T15:04:05", raw, time.Local); err == nil {
		return parsed, nil
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("%q is not producer-compatible local time or RFC3339", raw)
}

func legacyCollectorStatus(m map[string]string) map[string]string {
	status := m["pm_status"]
	if strings.TrimSpace(status) == "" {
		return nil
	}
	return map[string]string{"powermetrics": status}
}

// RunScript executes one legacy script without a shell.
func RunScript(ctx context.Context, legacyDir, script string, args ...string) error {
	path := filepath.Join(legacyDir, filepath.Base(script))
	if _, err := os.Stat(path); err != nil {
		return err
	}
	all := append([]string{path}, args...)
	return execx.RunInteractive(ctx, "/bin/zsh", all...)
}
func Python() string {
	if p, e := exec.LookPath("python3"); e == nil {
		return p
	}
	return "python3"
}
func Explain() string {
	return fmt.Sprintf("legacy compatibility uses %s and v0.x scripts", strings.TrimSpace(Python()))
}
