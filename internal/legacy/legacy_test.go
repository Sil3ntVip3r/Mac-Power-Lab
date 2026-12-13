package legacy

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
)

func TestReadLatestCSVRow(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "testdata", "golden", "legacy.csv")
	s, err := ReadLatestCSVRow(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Battery.Percent != 80 || s.PrimaryLoadW != 48.2 {
		t.Fatalf("sample=%+v", s)
	}
}

func TestReadLatestCSVRowPrefersActiveCurrentAndCarriesStatus(t *testing.T) {
	path := writeLegacyCSV(t, strings.Join([]string{
		"timestamp,battery_current_a,battery_amperage_a,pm_status",
		"2026-07-24T12:34:56,99,-2.5,ok",
	}, "\n")+"\n")
	sample, err := ReadLatestCSVRow(path)
	if err != nil {
		t.Fatal(err)
	}
	if sample.Battery.CurrentA != -2.5 {
		t.Fatalf("current=%v want=-2.5", sample.Battery.CurrentA)
	}
	if !sample.Timestamp.Equal(time.Date(2026, 7, 24, 12, 34, 56, 0, time.Local)) {
		t.Fatalf("timestamp=%s", sample.Timestamp)
	}
	if sample.CollectorStatus["powermetrics"] != "ok" {
		t.Fatalf("collector status=%v", sample.CollectorStatus)
	}
}

func TestReadLatestCSVRowSupportsHistoricalCurrentAlias(t *testing.T) {
	path := writeLegacyCSV(t, strings.Join([]string{
		"timestamp,battery_current_a",
		"2026-07-24T12:34:56Z,-1.25",
	}, "\n")+"\n")
	sample, err := ReadLatestCSVRow(path)
	if err != nil {
		t.Fatal(err)
	}
	if sample.Battery.CurrentA != -1.25 {
		t.Fatalf("current=%v want=-1.25", sample.Battery.CurrentA)
	}
}

func TestReadLatestCSVRowFallsBackWhenActiveCurrentIsBlank(t *testing.T) {
	path := writeLegacyCSV(t, strings.Join([]string{
		"timestamp,battery_amperage_a,battery_current_a",
		"2026-07-24T12:34:56,,-1.75",
	}, "\n")+"\n")
	sample, err := ReadLatestCSVRow(path)
	if err != nil {
		t.Fatal(err)
	}
	if sample.Battery.CurrentA != -1.75 {
		t.Fatalf("current=%v want historical fallback -1.75", sample.Battery.CurrentA)
	}
}

func TestReadLatestCSVRowDoesNotInferCurrentUnitsFromMagnitude(t *testing.T) {
	path := writeLegacyCSV(t, strings.Join([]string{
		"timestamp,battery_amperage_a",
		"2026-07-24T12:34:56,1200",
	}, "\n")+"\n")
	sample, err := ReadLatestCSVRow(path)
	if err != nil {
		t.Fatal(err)
	}
	if sample.Battery.CurrentA != 1200 {
		t.Fatalf("current=%v want explicit CSV amperes unchanged", sample.Battery.CurrentA)
	}
}

func TestReadLatestParityCSVRowRequiresFiniteComparisonFields(t *testing.T) {
	validHeader := "timestamp,battery_percent,net_battery_watts,battery_voltage_v,battery_amperage_a,battery_temp_c,adapter_reported_watts,cpu_power_w,gpu_power_w,pm_status"
	validRow := "2026-07-24T12:34:56,80,-48.2,24.1,-2,34.5,0,20,10,ok"

	t.Run("explicit Celsius zero", func(t *testing.T) {
		path := writeLegacyCSV(t, validHeader+"\n"+strings.Replace(validRow, "34.5", "0", 1)+"\n")
		for _, read := range []func(string) (model.PowerSample, error){ReadLatestCSVRow, ReadLatestParityCSVRow} {
			sample, err := read(path)
			if err != nil || !sample.Battery.HasTemperatureC() || sample.Battery.TemperatureC != 0 {
				t.Fatalf("missing measured zero: %+v %v", sample.Battery, err)
			}
		}
		for _, value := range []string{"", "unknown", "NaN", "Inf"} {
			if decodeCSVRow([]string{"battery_temp_c"}, []string{value}).Battery.HasTemperatureC() {
				t.Errorf("accepted %q", value)
			}
		}
	})
	t.Run("valid active schema", func(t *testing.T) {
		sample, err := ReadLatestParityCSVRow(writeLegacyCSV(t, validHeader+"\n"+validRow+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if sample.Battery.CurrentA != -2 || sample.Components.GPUWatts != 10 {
			t.Fatalf("sample=%+v", sample)
		}
	})

	t.Run("historical current alias", func(t *testing.T) {
		header := strings.Replace(validHeader, "battery_amperage_a", "battery_current_a", 1)
		sample, err := ReadLatestParityCSVRow(writeLegacyCSV(t, header+"\n"+validRow+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if sample.Battery.CurrentA != -2 {
			t.Fatalf("current=%v want=-2", sample.Battery.CurrentA)
		}
	})

	t.Run("active current takes precedence", func(t *testing.T) {
		header := strings.Replace(
			validHeader,
			"battery_amperage_a",
			"battery_amperage_a,battery_current_a",
			1,
		)
		row := strings.Replace(validRow, ",-2,34.5", ",-2,99,34.5", 1)
		sample, err := ReadLatestParityCSVRow(writeLegacyCSV(t, header+"\n"+row+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if sample.Battery.CurrentA != -2 {
			t.Fatalf("current=%v want active value -2", sample.Battery.CurrentA)
		}
	})

	t.Run("blank active current falls back to historical alias", func(t *testing.T) {
		header := strings.Replace(
			validHeader,
			"battery_amperage_a",
			"battery_amperage_a,battery_current_a",
			1,
		)
		row := strings.Replace(validRow, ",-2,34.5", ",,-2,34.5", 1)
		sample, err := ReadLatestParityCSVRow(writeLegacyCSV(t, header+"\n"+row+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if sample.Battery.CurrentA != -2 {
			t.Fatalf("current=%v want historical fallback -2", sample.Battery.CurrentA)
		}
	})

	for _, field := range []string{
		"battery_percent",
		"net_battery_watts",
		"battery_voltage_v",
		"battery_amperage_a",
		"battery_temp_c",
		"adapter_reported_watts",
		"cpu_power_w",
		"gpu_power_w",
	} {
		t.Run("missing_"+field, func(t *testing.T) {
			headers := strings.Split(validHeader, ",")
			values := strings.Split(validRow, ",")
			for index, header := range headers {
				if header == field {
					values[index] = ""
				}
			}
			_, err := ReadLatestParityCSVRow(writeLegacyCSV(
				t,
				strings.Join(headers, ",")+"\n"+strings.Join(values, ",")+"\n",
			))
			if err == nil {
				t.Fatalf("expected missing %s to fail", field)
			}
		})
	}

	for _, test := range []struct {
		name string
		row  string
	}{
		{name: "not numeric", row: strings.Replace(validRow, ",20,10,", ",bad,10,", 1)},
		{name: "nan", row: strings.Replace(validRow, ",20,10,", ",NaN,10,", 1)},
		{name: "positive infinity", row: strings.Replace(validRow, ",20,10,", ",+Inf,10,", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ReadLatestParityCSVRow(writeLegacyCSV(t, validHeader+"\n"+test.row+"\n"))
			if err == nil {
				t.Fatal("expected strict field validation error")
			}
		})
	}

	// The generic historical importer deliberately retains its permissive
	// conversion semantics; strictness is confined to live parity.
	generic, err := ReadLatestCSVRow(writeLegacyCSV(
		t,
		validHeader+"\n"+strings.Replace(validRow, ",20,10,", ",NaN,10,", 1)+"\n",
	))
	if err != nil {
		t.Fatal(err)
	}
	if !math.IsNaN(generic.Components.CPUWatts) {
		t.Fatalf("generic CPU=%v want NaN", generic.Components.CPUWatts)
	}
}

func TestReadLatestParityCSVRowValidatesTimestamp(t *testing.T) {
	header := "timestamp,battery_percent,net_battery_watts,battery_voltage_v,battery_amperage_a,battery_temp_c,adapter_reported_watts,cpu_power_w,gpu_power_w"
	values := ",80,-48.2,24.1,-2,34.5,0,20,10\n"
	for _, valid := range []string{
		"2026-07-24T12:34:56",
		"2026-07-24T12:34:56Z",
		"2026-07-24T12:34:56-04:00",
	} {
		t.Run("valid_"+strings.NewReplacer(":", "_", "+", "_").Replace(valid), func(t *testing.T) {
			if _, err := ReadLatestParityCSVRow(writeLegacyCSV(t, header+"\n"+valid+values)); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, invalid := range []string{"", "2026-07-24", "2026-07-24 12:34:56", "not-a-time"} {
		t.Run("invalid_"+strings.ReplaceAll(invalid, " ", "_"), func(t *testing.T) {
			if _, err := ReadLatestParityCSVRow(writeLegacyCSV(t, header+"\n"+invalid+values)); err == nil {
				t.Fatalf("expected timestamp %q to fail", invalid)
			}
		})
	}
}

func TestReadLatestParityCSVRowReportsMalformedRecord(t *testing.T) {
	path := writeLegacyCSV(t, strings.Join([]string{
		"timestamp,battery_percent,net_battery_watts,battery_voltage_v,battery_amperage_a,battery_temp_c,adapter_reported_watts,cpu_power_w,gpu_power_w",
		"2026-07-24T12:34:56,80,-48.2,24.1,-2,34.5,0,20,10",
		"2026-07-24T12:35:56,broken",
	}, "\n")+"\n")
	if _, err := ReadLatestParityCSVRow(path); err == nil || !strings.Contains(err.Error(), "read legacy CSV record") {
		t.Fatalf("error=%v want malformed-record error", err)
	}

	// Historical import keeps returning the most recent complete row before a
	// malformed tail, matching its established recovery behavior.
	sample, err := ReadLatestCSVRow(path)
	if err != nil {
		t.Fatal(err)
	}
	if sample.Battery.Percent != 80 {
		t.Fatalf("sample=%+v", sample)
	}
}

func TestLegacyCSVReadersRejectOversizedInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oversized.csv")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxLegacyCSVBytes+1); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		read func(string) (model.PowerSample, error)
	}{
		{name: "historical", read: ReadLatestCSVRow},
		{name: "parity", read: ReadLatestParityCSVRow},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := test.read(path); err == nil || !strings.Contains(err.Error(), "input limit") {
				t.Fatalf("error=%v want bounded-input rejection", err)
			}
		})
	}
}

func TestLegacyCSVReadersRejectStructuralFanoutBelowByteLimit(t *testing.T) {
	tests := []struct {
		name     string
		contents string
		want     string
	}{
		{
			name:     "columns",
			contents: strings.Repeat("header,", maxLegacyCSVColumns) + "header\n",
			want:     "column count",
		},
		{
			name:     "records",
			contents: "timestamp\n" + strings.Repeat("value\n", maxLegacyCSVRecords),
			want:     "record count",
		},
	}
	readers := []struct {
		name string
		read func(string) (model.PowerSample, error)
	}{
		{name: "historical", read: ReadLatestCSVRow},
		{name: "parity", read: ReadLatestParityCSVRow},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeLegacyCSV(t, test.contents)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() >= maxLegacyCSVBytes {
				t.Fatalf("fixture size=%d must remain below byte limit", info.Size())
			}
			for _, reader := range readers {
				t.Run(reader.name, func(t *testing.T) {
					_, err := reader.read(path)
					if err == nil || !strings.Contains(err.Error(), test.want) {
						t.Fatalf("error=%v want %q rejection", err, test.want)
					}
				})
			}
		})
	}
}

func TestValidateLegacyCSVShapeHandlesQuotedSeparatorsAndExactLimits(t *testing.T) {
	input := []byte("\n\r\n\"header,one\",header2\n\n\"line one\nline two\",value\r\n\n")
	limits := legacyCSVShapeLimits{
		records:     2,
		columns:     2,
		fieldBytes:  24,
		recordBytes: 32,
	}
	if err := validateLegacyCSVShape(input, limits); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		limits legacyCSVShapeLimits
		want   string
	}{
		{
			name: "field bytes",
			limits: legacyCSVShapeLimits{
				records: 2, columns: 2, fieldBytes: 8, recordBytes: 32,
			},
			want: "field exceeds",
		},
		{
			name: "record bytes",
			limits: legacyCSVShapeLimits{
				records: 2, columns: 2, fieldBytes: 24, recordBytes: 16,
			},
			want: "record exceeds",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateLegacyCSVShape(input, test.limits); err == nil ||
				!strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v want %q", err, test.want)
			}
		})
	}
}

func writeLegacyCSV(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.csv")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
