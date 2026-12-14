package model

import (
	"encoding/json"
	"math"
	"testing"
)

func TestBatteryJSONPreservesHistoricalPresence(t *testing.T) {
	for _, input := range []string{
		`{}`, `{"charging":false}`, `{"current_a":null,"net_w":null,"cell_voltage_delta_mv":null}`,
		`{"current_a":0,"net_w":0,"cell_voltage_delta_mv":0}`,
		`{"current_a":-1,"net_w":12,"cell_voltage_delta_mv":4}`,
	} {
		t.Run(input, func(t *testing.T) {
			var battery BatterySample
			if err := json.Unmarshal([]byte(input), &battery); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(battery)
			if err != nil {
				t.Fatal(err)
			}
			var before, after map[string]json.RawMessage
			_ = json.Unmarshal([]byte(input), &before)
			_ = json.Unmarshal(raw, &after)
			for _, key := range []string{"current_a", "net_w", "cell_voltage_delta_mv"} {
				want := before[key]
				if string(want) == "null" {
					want = nil
				}
				if string(after[key]) != string(want) {
					t.Errorf("%s=%s want=%s", key, after[key], want)
				}
			}
		})
	}
}

func TestBatteryJSONConstructedValueCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name      string
		value     float64
		available *bool
		want      bool
	}{
		{name: "unmarked_zero"},
		{name: "unmarked_nonzero", value: -2, want: true},
		{name: "available_zero", available: boolPointer(true), want: true},
		{name: "unavailable_nonzero", value: 2, available: boolPointer(false)},
		{name: "nan", value: math.NaN(), available: boolPointer(true)},
		{name: "positive_infinity", value: math.Inf(1), available: boolPointer(true)},
		{name: "negative_infinity", value: math.Inf(-1), available: boolPointer(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			battery := BatterySample{CurrentA: tc.value, NetWatts: tc.value, CellVoltageDeltaMV: tc.value}
			if tc.available != nil {
				battery.SetPresentationAvailability(*tc.available, *tc.available, *tc.available)
			}
			raw, err := json.Marshal(battery)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"current_a", "net_w", "cell_voltage_delta_mv"} {
				value, present := fields[key]
				if present != tc.want {
					t.Errorf("%s present=%t want=%t", key, present, tc.want)
				}
				if present {
					var number float64
					if err := json.Unmarshal(value, &number); err != nil || number != tc.value {
						t.Errorf("%s numeric value changed: %s (%v)", key, value, err)
					}
				}
				delete(fields, key)
			}
			// Existing required fields are unchanged; no new wire properties appear.
			delete(fields, "collected_at")
			delete(fields, "charging")
			delete(fields, "external_connected")
			if len(fields) != 0 {
				t.Fatalf("unexpected wire properties: %v", fields)
			}
		})
	}
}

func boolPointer(value bool) *bool { return &value }

func TestBatteryJSONReusedReceiverPresence(t *testing.T) {
	var battery BatterySample
	for _, input := range []string{
		`{"current_a":0,"net_w":0,"cell_voltage_delta_mv":0}`, `{}`, `null`,
	} {
		if err := json.Unmarshal([]byte(input), &battery); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(battery)
		if err != nil || string(raw) != `{"external_connected":false,"charging":false,"collected_at":"0001-01-01T00:00:00Z","current_a":0,"net_w":0,"cell_voltage_delta_mv":0}` {
			t.Fatalf("omitted update must preserve receiver state: %s (%v)", raw, err)
		}
	}
	if err := json.Unmarshal([]byte(`{"current_a":null,"net_w":null,"cell_voltage_delta_mv":null}`), &battery); err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(battery); err != nil || string(raw) != `{"external_connected":false,"charging":false,"collected_at":"0001-01-01T00:00:00Z"}` {
		t.Fatalf("explicit null must remain unavailable: %s (%v)", raw, err)
	}
}

func TestBatteryJSONRejectsInvalidNumbers(t *testing.T) {
	for _, key := range []string{"current_a", "net_w", "cell_voltage_delta_mv"} {
		for _, value := range []string{`"0"`, `true`, `{}`, `[]`, `1e999`} {
			var battery BatterySample
			if err := json.Unmarshal([]byte(`{"`+key+`":`+value+`}`), &battery); err == nil {
				t.Errorf("accepted invalid numeric property %s=%s", key, value)
			}
		}
	}
}

func TestBatteryJSONTemperaturePresence(t *testing.T) {
	for key, receiver := range map[string]any{
		"temperature_c": &BatterySample{}, "temperature_f": &BatterySample{}, "temperature_raw": &BatterySample{}, "virtual_temperature_c": &BatterySample{},
		"battery_trend_c_per_min": &ThermalSample{}, "max_battery_temp_c": &SessionSummary{},
	} {
		t.Run(key, func(t *testing.T) {
			for _, tc := range []struct{ value, want string }{
				{"", ""}, {"-5", "-5"}, {"0", "0"}, {"", "0"}, {"null", ""}, {"", ""}, {"12", "12"},
			} {
				input := "{}"
				if tc.value != "" {
					input = `{"` + key + `":` + tc.value + `}`
				}
				if err := json.Unmarshal([]byte(input), receiver); err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(receiver)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				if string(fields[key]) != tc.want {
					t.Fatalf("%s => %s, want %q", input, data, tc.want)
				}
			}
			if err := json.Unmarshal([]byte(`{"`+key+`":false}`), receiver); err == nil {
				t.Fatal("accepted boolean")
			}
		})
	}
}

func TestBatteryJSONNonfiniteTemperatures(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		b := BatterySample{TemperatureC: v, TemperatureF: v, TemperatureRaw: v, VirtualTemperatureC: v}
		b.SetTemperatureAvailability(true, true, true, true)
		var s SessionSummary
		s.SetMaxBatteryTempC(v)
		var thermal ThermalSample
		thermal.SetBatteryTrendCPerMin(v)
		if b.HasTemperatureC() || s.HasMaxBatteryTempC() || thermal.HasBatteryTrend() {
			t.Fatal("nonfinite measurement marked available")
		}
		if _, err := json.Marshal([]any{b, s, thermal}); err != nil {
			t.Fatal(err)
		}
	}
}
