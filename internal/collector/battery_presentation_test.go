package collector

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/store"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

func TestBatteryPresentationJSON(t *testing.T) {
	type fixture struct {
		Name             string            `json:"name"`
		Sample           model.PowerSample `json:"sample"`
		CurrentAvailable bool              `json:"currentAvailable"`
		NetAvailable     bool              `json:"netAvailable"`
		DeltaAvailable   bool              `json:"deltaAvailable"`
		ExpectedDeltaMV  float64           `json:"expectedDeltaMV"`
	}
	var fixtures []fixture
	cases := []struct {
		name            string
		root            map[string]any
		banks           []any
		present         [3]bool
		expectedDeltaMV float64
		cellBoundsMV    [2]float64
	}{
		{"physical_zero", map[string]any{"Temperature": 2731.5}, nil, [3]bool{}, 0, [2]float64{}},
		{"virtual_zero", map[string]any{"VirtualTemperature": 0}, nil, [3]bool{}, 0, [2]float64{}},
		{"negative", map[string]any{"Temperature": 2721.5}, nil, [3]bool{}, 0, [2]float64{}},
		{"positive", map[string]any{"Temperature": 3001.5}, nil, [3]bool{}, 0, [2]float64{}},
		{"available_zero", map[string]any{"Voltage": 12000, "Amperage": 0, "CellVoltage": []any{4000, 4000}}, nil, [3]bool{true, true, true}, 0, [2]float64{4000, 4000}},
		{"current_only_zero", map[string]any{"Amperage": 0}, nil, [3]bool{true, false, false}, 0, [2]float64{}},
		{"bank_equal_cells", map[string]any{}, []any{map[string]any{"CellVoltage": []any{4000, 4000}}}, [3]bool{false, false, true}, 0, [2]float64{4000, 4000}},
		{"missing", map[string]any{}, nil, [3]bool{}, 0, [2]float64{}},
		{"invalid_current", map[string]any{"Voltage": 12000, "Amperage": "invalid"}, nil, [3]bool{}, 0, [2]float64{}},
		{"null_current", map[string]any{"Voltage": 12000, "Amperage": nil}, nil, [3]bool{}, 0, [2]float64{}},
		{"boolean_current", map[string]any{"Voltage": 12000, "Amperage": false}, nil, [3]bool{}, 0, [2]float64{}},
		{"nonfinite_current", map[string]any{"Voltage": 12000, "Amperage": math.NaN()}, nil, [3]bool{}, 0, [2]float64{}},
		{"nonfinite_voltage", map[string]any{"Voltage": math.Inf(1), "Amperage": 0}, nil, [3]bool{true, false, false}, 0, [2]float64{}},
		{"invalid_voltage", map[string]any{"Voltage": "invalid", "Amperage": 0}, nil, [3]bool{true, false, false}, 0, [2]float64{}},
		{"invalid_cells", map[string]any{"CellVoltage": []any{0, -1, "invalid", math.Inf(1)}}, nil, [3]bool{}, 0, [2]float64{}},
		{"nested_unavailable", map[string]any{"Nested": map[string]any{"Voltage": 12000, "Amperage": 50}}, nil, [3]bool{}, 0, [2]float64{}},
		{"invalid_selected_alias", map[string]any{"Voltage": 12000, "InstantAmperage": 0, "Nested": map[string]any{"Amperage": "invalid"}}, nil, [3]bool{}, 0, [2]float64{}},
		{"single_root_cell", map[string]any{"CellVoltage": []any{4000}}, nil, [3]bool{}, 0, [2]float64{4000, 4000}},
		{"single_root_cell_with_invalid", map[string]any{"CellVoltage": []any{4000, "invalid", nil}}, nil, [3]bool{}, 0, [2]float64{4000, 4000}},
		{"single_root_cell_with_nonfinite", map[string]any{"CellVoltage": []any{4000, math.NaN(), math.Inf(1)}}, nil, [3]bool{}, 0, [2]float64{4000, 4000}},
		{"single_bank_cell", map[string]any{}, []any{map[string]any{"CellVoltage": []any{4000}}}, [3]bool{}, 0, [2]float64{4000, 4000}},
		{"single_bank_cell_with_invalid", map[string]any{}, []any{map[string]any{"CellVoltage": []any{4000, "invalid", nil}}}, [3]bool{}, 0, [2]float64{4000, 4000}},
		{"single_bank_cell_with_nonfinite", map[string]any{}, []any{map[string]any{"CellVoltage": []any{4000, math.NaN(), math.Inf(1)}}}, [3]bool{}, 0, [2]float64{4000, 4000}},
		{"root_unequal_cells", map[string]any{"CellVoltage": []any{4080, 4000}}, nil, [3]bool{false, false, true}, 80, [2]float64{4000, 4080}},
		{"bank_unequal_cells", map[string]any{}, []any{map[string]any{"CellVoltage": []any{4080, 4000}}}, [3]bool{false, false, true}, 80, [2]float64{4000, 4080}},
		{"bank_invalid_cells", map[string]any{}, []any{map[string]any{"CellVoltage": []any{0, -1, "invalid", nil, math.NaN(), math.Inf(1)}}}, [3]bool{}, 0, [2]float64{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1, 0).UTC()
			battery, adapter, _, warnings := parseBatteryDataDetailed(tc.root, tc.banks, "", now)
			if bounds := [2]float64{battery.CellVoltageMinMV, battery.CellVoltageMaxMV}; bounds != tc.cellBoundsMV {
				t.Errorf("cell min/max=%v want=%v", bounds, tc.cellBoundsMV)
			}
			if battery.CellVoltageDeltaMV != tc.expectedDeltaMV {
				t.Errorf("cell delta calculation=%v want=%v", battery.CellVoltageDeltaMV, tc.expectedDeltaMV)
			}
			cfg := config.Default()
			cfg.AppAttribution, cfg.SQLite = false, false
			manager, err := NewManager(cfg)
			if err != nil {
				t.Fatal(err)
			}
			// Exercise real composition and copying without starting any collectors.
			if tc.name == "physical_zero" {
				manager.updateThermal(now.Add(-time.Minute), battery)
			}
			sample := manager.compose(now, "presentation", "", battery, adapter,
				PowermetricsSnapshot{Timestamp: now, Status: "ok"}, nil,
				map[string]string{"apple_smart_battery": "ok"}, warnings)
			manager.latest = &sample
			status := model.Status{Schema: version.StatusSchema, LastSample: manager.LastSample()}
			encoded, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				LastSample struct {
					Battery map[string]json.RawMessage `json:"battery"`
				} `json:"last_sample"`
			}
			if err := json.Unmarshal(encoded, &wire); err != nil {
				t.Fatal(err)
			}
			for i, key := range []string{"current_a", "net_w", "cell_voltage_delta_mv"} {
				raw, present := wire.LastSample.Battery[key]
				if present != tc.present[i] {
					t.Errorf("%s present=%t want=%t", key, present, tc.present[i])
				}
				if present && tc.present[i] {
					want := [3]float64{0, 0, tc.expectedDeltaMV}[i]
					var value float64
					if err := json.Unmarshal(raw, &value); err != nil || value != want {
						t.Errorf("%s=%s want numeric %v (%v)", key, raw, want, err)
					}
				}
			}
			if t.Failed() {
				return
			}
			// Final JSONL flush, readback, and re-serialization must preserve presence.
			st, err := store.NewSession(t.TempDir(), model.Session{
				ID: sample.SessionID, Schema: version.SessionSchema, StartedAt: now,
			}, false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if err := st.WriteSample(sample); err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			var restored model.PowerSample
			if err := store.ReadJSONL(filepath.Join(st.Dir, "samples.jsonl"), func(v model.PowerSample) error {
				restored = v
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before, err := json.Marshal(sample.Battery)
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(restored.Battery)
			if err != nil || string(before) != string(after) {
				t.Fatalf("battery presence changed after persistence: %v", err)
			}
			fixtures = append(fixtures, fixture{tc.name, restored, tc.present[0], tc.present[1], tc.present[2], tc.expectedDeltaMV})
		})
	}
	// Optional cross-language validation output contains synthetic data only.
	if path := os.Getenv("MPL_BATTERY_PRESENTATION_FIXTURES"); path != "" && !t.Failed() {
		encoded, err := json.Marshal(fixtures)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBatteryPresentationPreservesSystemPowerRejection(t *testing.T) {
	battery, _, _, warnings := parseBatteryDataDetailed(map[string]any{
		"Voltage": 12000, "Amperage": 0,
		"BatteryData": map[string]any{"SystemPower": 42},
	}, nil, "", time.Unix(1, 0))
	raw, err := json.Marshal(battery)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "bms_system_power_w") || !strings.Contains(strings.Join(warnings, "\n"),
		"AppleSmartBattery.BatteryData.SystemPower unavailable: power unit is not documented for this registry key") {
		t.Fatalf("undocumented SystemPower safeguard changed")
	}
}

func TestBatteryPresentationTemperatureDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		root   map[string]any
		reason string
		raw    bool
	}{
		{"missing", map[string]any{"VirtualTemperature": 3400}, "property missing", false},
		{"null", map[string]any{"Temperature": nil}, "not numeric", false},
		{"boolean", map[string]any{"Temperature": true}, "not numeric", false},
		{"nan", map[string]any{"Temperature": math.NaN()}, "not numeric", false},
		{"infinity", map[string]any{"Temperature": math.Inf(1)}, "not numeric", false},
		{"raw zero", map[string]any{"Temperature": 0}, "outside the supported", true},
		{"too hot", map[string]any{"Temperature": 3600}, "outside the supported", true},
		{"alias", map[string]any{"BatteryTemperature": 2731.5}, "unit is not defined", true},
		{"nested", map[string]any{"BatteryData": map[string]any{"Temperature": 2731.5}}, "unit is not defined", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.root["Voltage"] = 12000
			b, _, available, warnings := parseBatteryDataDetailed(tc.root, nil, "", time.Unix(1, 0))
			if b.HasTemperatureC() || available.TemperatureC || b.VoltageV != 12 || len(warnings) != 1 || !containsWarning(warnings, tc.reason) {
				t.Fatalf("battery=%+v warnings=%v", b, warnings)
			}
			data, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["temperature_c"] != nil || fields["temperature_f"] != nil || (fields["temperature_raw"] != nil) != tc.raw {
				t.Fatalf("unexpected signals: %s", data)
			}
		})
	}
}

func TestBatteryPresentationThermalTrend(t *testing.T) {
	m := &Manager{}
	for _, tc := range []struct {
		minute int
		raw    any
		state  string
		trend  float64
	}{
		{0, nil, "", 0}, {1, 2721.5, "", 0}, {2, 2731.5, "rising", 1}, {3, nil, "", 0},
		{4, 2721.5, "stable", 0}, {5, 2711.5, "falling", -0.25}, {11, 3151.5, "", 0},
	} {
		now := time.Unix(int64(tc.minute*60), 0)
		b, a, _, warnings := parseBatteryDataDetailed(map[string]any{"Temperature": tc.raw}, nil, "", now)
		s := m.compose(now, "test", "", b, a, PowermetricsSnapshot{Timestamp: now}, nil, nil, warnings)
		if s.Thermal.BatteryState != tc.state || s.Thermal.HasBatteryTrend() != (tc.state != "") || s.Thermal.BatteryTrendCPerMin != tc.trend {
			t.Errorf("minute %d: %+v", tc.minute, s.Thermal)
		}
		if containsWarning(s.Warnings, "battery temperature high:") != (tc.minute == 11) {
			t.Errorf("minute %d warnings=%v", tc.minute, s.Warnings)
		}
	}
}
