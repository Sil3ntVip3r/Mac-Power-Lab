package collector

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseBatteryDataUsesExplicitElectricalUnits(t *testing.T) {
	root := map[string]any{
		"ExternalConnected":       false,
		"Voltage":                 float64(12_500),
		"Amperage":                float64(50),
		"CurrentCapacity":         float64(50),
		"AppleRawCurrentCapacity": float64(5_000),
		"AppleRawMaxCapacity":     float64(8_000),
		"DesignCapacity":          float64(8_500),
		"AdapterDetails": map[string]any{
			"Name":           "140W USB-C Power Adapter",
			"Watts":          float64(140),
			"AdapterVoltage": float64(28_000),
			"Current":        float64(5_000),
		},
		"PortControllerMaxPower": float64(140_000),
	}

	battery, adapter := parseBatteryData(root, nil, "Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t50%; discharging", time.Unix(1, 0))

	if battery.VoltageV != 12.5 {
		t.Fatalf("voltage=%v want=12.5", battery.VoltageV)
	}
	if battery.CurrentA != 0.05 {
		t.Fatalf("current=%v want=0.05", battery.CurrentA)
	}
	if math.Abs(battery.NetWatts-0.625) > 1e-9 {
		t.Fatalf("net watts=%v want=0.625", battery.NetWatts)
	}
	if adapter.ContractVoltageV != 28 || adapter.ContractCurrentA != 5 || adapter.ContractWatts != 140 {
		t.Fatalf("adapter=%+v", adapter)
	}
	if adapter.PortControllerMaxPowerW != 140 {
		t.Fatalf("port max=%v want=140", adapter.PortControllerMaxPowerW)
	}
}

func TestParseBatteryDataPreservesSmallNegativeCurrent(t *testing.T) {
	root := map[string]any{
		"Voltage":  float64(12_000),
		"Amperage": float64(-50),
	}
	battery, _ := parseBatteryData(root, nil, "Battery Power; discharging", time.Unix(1, 0))
	if battery.CurrentA != -0.05 {
		t.Fatalf("current=%v want=-0.05", battery.CurrentA)
	}
	if math.Abs(battery.NetWatts-(-0.6)) > 1e-9 {
		t.Fatalf("net watts=%v want=-0.6", battery.NetWatts)
	}
}

func TestParseBatteryDataDetailedTracksRequiredFieldAvailability(t *testing.T) {
	baseRoot := func() map[string]any {
		return map[string]any{
			"CurrentCapacity": float64(0),
			"Voltage":         float64(0),
			"Amperage":        float64(0),
			"Temperature":     float64(2731.5),
			"AdapterDetails": map[string]any{
				"Watts": float64(0),
			},
		}
	}

	battery, adapter, available, _ := parseBatteryDataDetailed(
		baseRoot(),
		nil,
		"Battery Power; discharging",
		time.Unix(1, 0),
	)
	if battery.Percent != 0 || battery.VoltageV != 0 || battery.CurrentA != 0 ||
		battery.NetWatts != 0 || battery.TemperatureC != 0 || adapter.RatedWatts != 0 {
		t.Fatalf("zero-valued sample changed: battery=%+v adapter=%+v", battery, adapter)
	}
	if !available.Percent || !available.VoltageV || !available.CurrentA ||
		!available.NetWatts || !available.TemperatureC || !available.AdapterWatts {
		t.Fatalf("measured zero values marked unavailable: %+v", available)
	}

	nestedOnly := map[string]any{
		"Nested": map[string]any{
			"CurrentCapacity": float64(55),
			"Voltage":         float64(12_000),
			"Amperage":        float64(500),
			"AdapterDetails": map[string]any{
				"Watts": float64(96),
			},
		},
	}
	battery, adapter, available, _ = parseBatteryDataDetailed(
		nestedOnly,
		nil,
		"Battery Power; discharging",
		time.Unix(1, 0),
	)
	if battery.Percent != 55 || battery.VoltageV != 12 || battery.CurrentA != 0.5 ||
		battery.NetWatts != 6 || adapter.RatedWatts != 96 {
		t.Fatalf("compatibility values changed: battery=%+v adapter=%+v", battery, adapter)
	}
	if available.Percent || available.VoltageV || available.CurrentA ||
		available.NetWatts || available.AdapterWatts {
		t.Fatalf("nested compatibility values marked available: %+v", available)
	}

	tests := []struct {
		name        string
		mutate      func(map[string]any)
		unavailable func(BatteryFieldAvailability) bool
	}{
		{
			name:        "percent absent",
			mutate:      func(root map[string]any) { delete(root, "CurrentCapacity") },
			unavailable: func(value BatteryFieldAvailability) bool { return !value.Percent },
		},
		{
			name:        "percent nonnumeric",
			mutate:      func(root map[string]any) { root["CurrentCapacity"] = "unknown" },
			unavailable: func(value BatteryFieldAvailability) bool { return !value.Percent },
		},
		{
			name:   "voltage absent",
			mutate: func(root map[string]any) { delete(root, "Voltage") },
			unavailable: func(value BatteryFieldAvailability) bool {
				return !value.VoltageV && !value.NetWatts
			},
		},
		{
			name:   "voltage nonnumeric",
			mutate: func(root map[string]any) { root["Voltage"] = "unknown" },
			unavailable: func(value BatteryFieldAvailability) bool {
				return !value.VoltageV && !value.NetWatts
			},
		},
		{
			name:   "current absent",
			mutate: func(root map[string]any) { delete(root, "Amperage") },
			unavailable: func(value BatteryFieldAvailability) bool {
				return !value.CurrentA && !value.NetWatts
			},
		},
		{
			name:   "current nonnumeric",
			mutate: func(root map[string]any) { root["Amperage"] = "unknown" },
			unavailable: func(value BatteryFieldAvailability) bool {
				return !value.CurrentA && !value.NetWatts
			},
		},
		{
			name:        "temperature absent",
			mutate:      func(root map[string]any) { delete(root, "Temperature") },
			unavailable: func(value BatteryFieldAvailability) bool { return !value.TemperatureC },
		},
		{
			name:        "temperature nonnumeric",
			mutate:      func(root map[string]any) { root["Temperature"] = "unknown" },
			unavailable: func(value BatteryFieldAvailability) bool { return !value.TemperatureC },
		},
		{
			name:        "adapter watts absent",
			mutate:      func(root map[string]any) { delete(root, "AdapterDetails") },
			unavailable: func(value BatteryFieldAvailability) bool { return !value.AdapterWatts },
		},
		{
			name: "adapter watts nested in direct container",
			mutate: func(root map[string]any) {
				root["AdapterDetails"] = map[string]any{
					"Nested": map[string]any{"Watts": float64(96)},
				}
			},
			unavailable: func(value BatteryFieldAvailability) bool { return !value.AdapterWatts },
		},
		{
			name: "adapter watts nonnumeric",
			mutate: func(root map[string]any) {
				root["AdapterDetails"].(map[string]any)["Watts"] = "unknown"
			},
			unavailable: func(value BatteryFieldAvailability) bool { return !value.AdapterWatts },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := baseRoot()
			test.mutate(root)
			_, _, availability, _ := parseBatteryDataDetailed(
				root,
				nil,
				"Battery Power; discharging",
				time.Unix(1, 0),
			)
			if !test.unavailable(availability) {
				t.Fatalf("availability=%+v", availability)
			}
		})
	}
}

func TestPMSetDischargingIsNotCharging(t *testing.T) {
	if pmsetReportsCharging("Now drawing from 'Battery Power'\n -InternalBattery-0 50%; discharging; 2:00 remaining") {
		t.Fatal("discharging contains the substring charging but is not charging")
	}
	if !pmsetReportsCharging("Now drawing from 'AC Power'\n -InternalBattery-0 50%; charging; 1:00 remaining") {
		t.Fatal("expected charging")
	}
	if pmsetReportsCharging("Now drawing from 'AC Power'\n -InternalBattery-0 100%; charged; 0:00 remaining") {
		t.Fatal("charged battery is not actively charging")
	}
}

func TestParseOptionalBatteryBanksTreatsEmptyOutputAsAbsent(t *testing.T) {
	banks, status, err := parseOptionalBatteryBanks(nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != "not-present" || len(banks) != 0 {
		t.Fatalf("status=%q banks=%v", status, banks)
	}
}

func TestParseOptionalBatteryBanksRejectsMalformedOutput(t *testing.T) {
	if _, status, err := parseOptionalBatteryBanks([]byte("not a plist")); err == nil || status != "invalid" {
		t.Fatalf("status=%q err=%v", status, err)
	}
}

func TestNormalizeTelemetryPowerDoesNotGuessUndocumentedUnits(t *testing.T) {
	tests := []struct {
		name   string
		source string
		key    string
		raw    float64
	}{
		{
			name:   "PowerTelemetry low value",
			source: powerTelemetrySource,
			key:    "SystemEffectiveTotalLoad",
			raw:    500,
		},
		{
			name:   "PowerTelemetry high value",
			source: powerTelemetrySource,
			key:    "SystemEffectiveTotalLoad",
			raw:    50_000,
		},
		{
			name:   "PowerDistribution low value",
			source: powerDistributionSource,
			key:    "IPDInputPower",
			raw:    250,
		},
		{
			name:   "PowerDistribution high value",
			source: powerDistributionSource,
			key:    "IPDInputPower",
			raw:    240_000,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, available, diagnostic := normalizeTelemetryPower(test.source, test.key, test.raw)
			if available || got != 0 {
				t.Fatalf("got=%v available=%v; want unavailable", got, available)
			}
			if !strings.Contains(diagnostic, "power unit is not documented") {
				t.Fatalf("diagnostic=%q", diagnostic)
			}
		})
	}
}

func TestNormalizeTelemetryPowerRejectsUnknownEncodings(t *testing.T) {
	tests := []struct {
		name   string
		source string
		key    string
		value  any
	}{
		{name: "same key at root", source: appleSmartBatterySource, key: "SystemEffectiveTotalLoad", value: 50},
		{name: "same key in BatteryData", source: appleSmartBatterySource + ".BatteryData", key: "SystemEffectiveTotalLoad", value: 50_000},
		{name: "unknown telemetry key", source: powerTelemetrySource, key: "SystemLoad", value: 50_000},
		{name: "non numeric known key", source: powerTelemetrySource, key: "SystemEffectiveTotalLoad", value: "unknown"},
		{name: "negative known key", source: powerDistributionSource, key: "IPDInputPower", value: -1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, available, diagnostic := normalizeTelemetryPower(test.source, test.key, test.value)
			if available || got != 0 {
				t.Fatalf("got=%v available=%v; want unavailable", got, available)
			}
			if !strings.Contains(diagnostic, test.source+"."+test.key+" unavailable") {
				t.Fatalf("diagnostic=%q does not identify source and key", diagnostic)
			}
		})
	}
}

func TestRegistryBMSSystemPowerRejectsUndocumentedSources(t *testing.T) {
	tests := []struct {
		name        string
		root        map[string]any
		banks       []any
		wantWarning string
	}{
		{
			name: "exact root BatteryData source",
			root: map[string]any{
				"BatteryData": map[string]any{"SystemPower": float64(42)},
			},
			wantWarning: batteryDataSource + ".SystemPower unavailable",
		},
		{
			name: "exact battery bank source",
			banks: []any{map[string]any{
				"BatteryData": map[string]any{"SystemPower": float64(42)},
			}},
			wantWarning: batteryBankDataSource + ".SystemPower unavailable",
		},
		{
			name: "same key in unrelated nested source",
			root: map[string]any{
				"PowerTelemetryData": map[string]any{"SystemPower": float64(50_000)},
			},
			wantWarning: appleSmartBatterySource + unsupportedNestedSourceSuffix + ".SystemPower unavailable",
		},
		{
			name: "non numeric exact value",
			root: map[string]any{
				"BatteryData": map[string]any{"SystemPower": "unknown"},
			},
			wantWarning: batteryDataSource + ".SystemPower unavailable: value is not numeric",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, diagnostic := registryBMSSystemPower(test.root, test.banks)
			if got != 0 {
				t.Fatalf("power=%v want unavailable", got)
			}
			if !strings.Contains(diagnostic, test.wantWarning) {
				t.Fatalf("diagnostic=%q missing %q", diagnostic, test.wantWarning)
			}
		})
	}
}

func TestRegistryBMSSystemPowerWithoutKeyDoesNotWarn(t *testing.T) {
	got, diagnostic := registryBMSSystemPower(
		map[string]any{"BatteryData": map[string]any{"Voltage": float64(12_000)}},
		nil,
	)
	if got != 0 || diagnostic != "" {
		t.Fatalf("power=%v diagnostic=%q", got, diagnostic)
	}
}

func TestDecodeTemperatureUsesFixedSourceKeyUnits(t *testing.T) {
	tests := []struct {
		name string
		key  string
		raw  float64
		want float64
	}{
		{name: "deci Kelvin lower value", key: "Temperature", raw: 3_000, want: 26.85},
		{name: "deci Kelvin higher value", key: "Temperature", raw: 3_400, want: 66.85},
		{name: "centi Celsius lower value", key: "VirtualTemperature", raw: 34, want: 0.34},
		{name: "centi Celsius higher value", key: "VirtualTemperature", raw: 8_000, want: 80},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, available, diagnostic := decodeTemperature(appleSmartBatterySource, test.key, test.raw)
			if !available || diagnostic != "" {
				t.Fatalf("available=%v diagnostic=%q", available, diagnostic)
			}
			if math.Abs(got-test.want) > 1e-9 {
				t.Fatalf("decodeTemperature(%q, %q, %v)=%v want=%v", appleSmartBatterySource, test.key, test.raw, got, test.want)
			}
		})
	}
}

func TestDecodeTemperatureRejectsUnknownEncodings(t *testing.T) {
	tests := []struct {
		name   string
		source string
		key    string
		value  any
	}{
		{name: "plain Celsius is not inferred", source: appleSmartBatterySource, key: "Temperature", value: 34},
		{name: "deci Celsius is not inferred", source: appleSmartBatterySource, key: "Temperature", value: 300},
		{name: "undocumented alias", source: appleSmartBatterySource, key: "BatteryTemperature", value: 34},
		{name: "case variant", source: appleSmartBatterySource, key: "temperature", value: 3_000},
		{name: "nested key", source: appleSmartBatterySource + unsupportedNestedSourceSuffix, key: "Temperature", value: 3_000},
		{name: "battery bank key", source: appleSmartBatteryBankSource, key: "Temperature", value: 3_000},
		{name: "non numeric known key", source: appleSmartBatterySource, key: "VirtualTemperature", value: "unknown"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, available, diagnostic := decodeTemperature(test.source, test.key, test.value)
			if available || got != 0 {
				t.Fatalf("got=%v available=%v; want unavailable", got, available)
			}
			if !strings.Contains(diagnostic, test.source+"."+test.key+" unavailable") {
				t.Fatalf("diagnostic=%q does not identify source and key", diagnostic)
			}
		})
	}
}

func TestParseBatteryDataDetailedRejectsCaseVariantTemperatureAlias(t *testing.T) {
	battery, _, _, warnings := parseBatteryDataDetailed(
		map[string]any{"temperature": float64(3_000)},
		nil,
		"Battery Power; discharging",
		time.Unix(1, 0),
	)
	if battery.TemperatureRaw != 3_000 || battery.TemperatureC != 0 || battery.TemperatureF != 0 {
		t.Fatalf("battery=%+v", battery)
	}
	if !containsWarning(warnings, "AppleSmartBattery.nested.Temperature unavailable") {
		t.Fatalf("warnings=%v", warnings)
	}
}

func TestParseBatteryDataDetailedDecodesOnlyDocumentedTemperatureUnits(t *testing.T) {
	root := map[string]any{
		"Temperature":        float64(3_000),
		"VirtualTemperature": float64(3_400),
		"BatteryData": map[string]any{
			"SystemPower": float64(42),
		},
		"PowerTelemetryData": map[string]any{
			"SystemEffectiveTotalLoad": float64(500),
		},
		"PowerDistribution": map[string]any{
			"IPDInputPower": float64(50_000),
		},
	}

	battery, _, _, warnings := parseBatteryDataDetailed(root, nil, "Battery Power; discharging", time.Unix(1, 0))
	if math.Abs(battery.TemperatureC-26.85) > 1e-9 ||
		math.Abs(battery.TemperatureF-80.33) > 1e-9 ||
		math.Abs(battery.VirtualTemperatureC-34) > 1e-9 ||
		battery.BMSSystemPowerW != 0 ||
		battery.SystemEffectiveTotalLoadW != 0 ||
		battery.PowerDistributionInputW != 0 {
		t.Fatalf("battery=%+v", battery)
	}
	for _, want := range []string{
		"AppleSmartBattery.BatteryData.SystemPower unavailable",
		"AppleSmartBattery.PowerTelemetryData.SystemEffectiveTotalLoad unavailable",
		"AppleSmartBattery.PowerDistribution.IPDInputPower unavailable",
	} {
		if !containsWarning(warnings, want) {
			t.Fatalf("warnings=%v missing %q", warnings, want)
		}
	}
}

func TestParseBatteryDataDetailedReportsUnknownUnitSources(t *testing.T) {
	root := map[string]any{
		"BatteryData": map[string]any{
			"Temperature": float64(3_000),
		},
		"PowerTelemetryData": map[string]any{
			"nested": map[string]any{"SystemEffectiveTotalLoad": float64(50_000)},
		},
		"IPDInputPower": float64(50_000),
	}

	battery, _, _, warnings := parseBatteryDataDetailed(root, nil, "Battery Power; discharging", time.Unix(1, 0))
	if battery.TemperatureRaw != 3_000 {
		t.Fatalf("temperature raw=%v want=3000", battery.TemperatureRaw)
	}
	if battery.TemperatureC != 0 || battery.TemperatureF != 0 ||
		battery.SystemEffectiveTotalLoadW != 0 || battery.PowerDistributionInputW != 0 {
		t.Fatalf("ambiguous values must be unavailable: %+v", battery)
	}
	for _, want := range []string{
		"AppleSmartBattery.nested.Temperature unavailable",
		"AppleSmartBattery.PowerTelemetryData.nested.SystemEffectiveTotalLoad unavailable",
		"AppleSmartBattery.nested.IPDInputPower unavailable",
	} {
		if !containsWarning(warnings, want) {
			t.Fatalf("warnings=%v missing %q", warnings, want)
		}
	}
}

func containsWarning(warnings []string, wanted string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, wanted) {
			return true
		}
	}
	return false
}
