// Package collector reads macOS power sources and powermetrics data.
package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/execx"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	plistx "github.com/Sil3ntVip3r/Mac-Power-Lab/internal/plist"
)

const batteryCommandOutputLimit = 16 << 20

// BatteryDiagnostics records optional source availability separately from the
// mandatory AppleSmartBattery source. A missing optional source must not make
// the complete monitor fail, but it must be visible to callers.
type BatteryDiagnostics struct {
	Status   map[string]string
	Warnings []string
}

// BatteryFieldAvailability records whether parity-relevant values were
// actually present and decoded. A measured zero remains available.
type BatteryFieldAvailability struct {
	Percent      bool
	NetWatts     bool
	VoltageV     bool
	CurrentA     bool
	TemperatureC bool
	AdapterWatts bool
}

// BatterySnapshot is one battery/adapter collection plus source diagnostics.
type BatterySnapshot struct {
	Battery      model.BatterySample
	Adapter      model.AdapterSample
	Availability BatteryFieldAvailability
	Diagnostics  BatteryDiagnostics
}

// BatteryCollector reads AppleSmartBattery, AppleSmartBatteryBank, and pmset.
type BatteryCollector struct{}

type commandOutcome struct {
	result execx.Result
	err    error
}

// Collect returns one battery/adapter snapshot. It preserves the original
// compact API while CollectDetailed exposes partial-source diagnostics.
func (collector BatteryCollector) Collect(
	ctx context.Context,
) (model.BatterySample, model.AdapterSample, error) {
	snapshot, err := collector.CollectDetailed(ctx)
	return snapshot.Battery, snapshot.Adapter, err
}

// CollectDetailed runs independent macOS power-source commands concurrently.
// AppleSmartBattery is mandatory. Battery-bank and pmset failures degrade the
// snapshot and are reported through Diagnostics rather than being swallowed.
func (BatteryCollector) CollectDetailed(ctx context.Context) (BatterySnapshot, error) {
	now := time.Now()
	snapshot := BatterySnapshot{
		Battery: model.BatterySample{CollectedAt: now},
		Diagnostics: BatteryDiagnostics{Status: map[string]string{
			"apple_smart_battery":      "pending",
			"apple_smart_battery_bank": "pending",
			"pmset_batt":               "pending",
		}},
	}
	if ctx == nil {
		return snapshot, errors.New("battery collector context must not be nil")
	}
	if runtime.GOOS != "darwin" {
		return snapshot, errors.New("battery collector requires macOS")
	}

	rootCh := make(chan commandOutcome, 1)
	bankCh := make(chan commandOutcome, 1)
	pmsetCh := make(chan commandOutcome, 1)

	go func() {
		result, err := execx.Run(
			ctx,
			batteryCommandOutputLimit,
			"/usr/sbin/ioreg",
			"-r", "-c", "AppleSmartBattery", "-a",
		)
		rootCh <- commandOutcome{result: result, err: err}
	}()
	go func() {
		result, err := execx.Run(
			ctx,
			batteryCommandOutputLimit,
			"/usr/sbin/ioreg",
			"-r", "-c", "AppleSmartBatteryBank", "-a",
		)
		bankCh <- commandOutcome{result: result, err: err}
	}()
	go func() {
		result, err := execx.Run(ctx, 1<<20, "/usr/bin/pmset", "-g", "batt")
		pmsetCh <- commandOutcome{result: result, err: err}
	}()

	rootOutcome := <-rootCh
	bankOutcome := <-bankCh
	pmsetOutcome := <-pmsetCh

	if rootOutcome.err != nil {
		snapshot.Diagnostics.Status["apple_smart_battery"] = "failed"
		return snapshot, fmt.Errorf("read AppleSmartBattery: %w", rootOutcome.err)
	}
	root, err := parseBatteryRoot(rootOutcome.result.Stdout)
	if err != nil {
		snapshot.Diagnostics.Status["apple_smart_battery"] = "failed"
		return snapshot, err
	}
	snapshot.Diagnostics.Status["apple_smart_battery"] = "ok"

	banks := []any(nil)
	if bankOutcome.err != nil {
		snapshot.Diagnostics.Status["apple_smart_battery_bank"] = "unavailable"
		snapshot.Diagnostics.Warnings = append(
			snapshot.Diagnostics.Warnings,
			"AppleSmartBatteryBank unavailable: "+shortError(bankOutcome.err),
		)
	} else {
		var parseErr error
		banks, snapshot.Diagnostics.Status["apple_smart_battery_bank"], parseErr =
			parseOptionalBatteryBanks(bankOutcome.result.Stdout)
		if parseErr != nil {
			snapshot.Diagnostics.Warnings = append(
				snapshot.Diagnostics.Warnings,
				"AppleSmartBatteryBank parse failed: "+shortError(parseErr),
			)
		}
	}

	pmset := ""
	if pmsetOutcome.err != nil {
		snapshot.Diagnostics.Status["pmset_batt"] = "unavailable"
		snapshot.Diagnostics.Warnings = append(
			snapshot.Diagnostics.Warnings,
			"pmset battery status unavailable: "+shortError(pmsetOutcome.err),
		)
	} else {
		pmset = string(pmsetOutcome.result.Stdout)
		snapshot.Diagnostics.Status["pmset_batt"] = "ok"
	}

	var unitWarnings []string
	snapshot.Battery, snapshot.Adapter, snapshot.Availability, unitWarnings =
		parseBatteryDataDetailed(root, banks, pmset, now)
	snapshot.Diagnostics.Warnings = append(snapshot.Diagnostics.Warnings, unitWarnings...)
	return snapshot, nil
}

func parseOptionalBatteryBanks(data []byte) ([]any, string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		// Some Macs do not expose AppleSmartBatteryBank. ioreg exits successfully
		// with empty stdout in that case; absence is not a parse failure and must
		// not generate one warning per sample.
		return nil, "not-present", nil
	}
	value, err := plistx.Parse(data)
	if err != nil {
		return nil, "invalid", err
	}
	return asSlice(value), "ok", nil
}

func parseBatteryRoot(data []byte) (map[string]any, error) {
	rootAny, err := plistx.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse AppleSmartBattery: %w", err)
	}
	roots := asSlice(rootAny)
	if len(roots) > 0 {
		if root := asMap(roots[0]); root != nil {
			return root, nil
		}
	}
	if root := asMap(rootAny); root != nil {
		return root, nil
	}
	return nil, errors.New("AppleSmartBattery plist did not contain a dictionary")
}

func parseBatteryData(
	root map[string]any,
	banks []any,
	pmset string,
	collectedAt time.Time,
) (model.BatterySample, model.AdapterSample) {
	battery, adapter, _, _ := parseBatteryDataDetailed(root, banks, pmset, collectedAt)
	return battery, adapter
}

func parseBatteryDataDetailed(
	root map[string]any,
	banks []any,
	pmset string,
	collectedAt time.Time,
) (model.BatterySample, model.AdapterSample, BatteryFieldAvailability, []string) {
	battery := model.BatterySample{CollectedAt: collectedAt}
	adapter := model.AdapterSample{}
	availability := BatteryFieldAvailability{}
	var warnings []string
	combined := make([]any, 0, 1+len(banks))
	combined = append(combined, root)
	combined = append(combined, banks...)

	battery.ExternalConnected = asBool(first(root, "ExternalConnected", "AppleRawExternalConnected")) ||
		strings.Contains(pmset, "AC Power")
	battery.Charging = asBool(first(root, "IsCharging", "AppleRawBatteryCharging")) ||
		pmsetReportsCharging(pmset)
	if battery.ExternalConnected {
		battery.PowerSource = "AC Power"
	} else {
		battery.PowerSource = "Battery Power"
	}
	battery.State = parseBatteryState(pmset, battery.ExternalConnected, battery.Charging)
	if percent, ok := percentFromPMSet(pmset); ok {
		battery.Percent = percent
		availability.Percent = true
	} else {
		battery.Percent = asFloat(first(root, "CurrentCapacity"))
		_, availability.Percent = number(direct(root, "CurrentCapacity"))
	}

	// AppleSmartBattery electrical fields are documented/observed in millivolts
	// and milliamps. Unit conversion must not depend on magnitude: a legitimate
	// 50 mA idle current is still 0.050 A, not 50 A.
	voltage, voltageNumeric := number(first(root, "Voltage"))
	if voltageNumeric {
		battery.VoltageV = millivoltsToVolts(voltage)
	}
	_, availability.VoltageV = number(direct(root, "Voltage"))
	current, currentNumeric := number(first(root, "Amperage", "InstantAmperage"))
	if currentNumeric {
		battery.CurrentA = milliampsToAmps(current)
	}
	_, availability.CurrentA = number(direct(root, "Amperage", "InstantAmperage"))
	battery.NetWatts = battery.VoltageV * battery.CurrentA
	availability.NetWatts = availability.VoltageV && availability.CurrentA
	temperature := firstSourcedBatteryValue(root, banks, "Temperature", "BatteryTemperature")
	raw, rawAvailable := number(temperature.value)
	if rawAvailable {
		battery.TemperatureRaw = raw
	}
	if !temperature.present {
		warnings = append(warnings, unavailableUnitDiagnostic(appleSmartBatterySource, "Temperature", "property missing"))
	} else {
		var available bool
		var diagnostic string
		battery.TemperatureC, available, diagnostic = decodeTemperature(
			temperature.source,
			temperature.key,
			temperature.value,
		)
		if diagnostic != "" {
			warnings = append(warnings, diagnostic)
		}
		availability.TemperatureC = available
		if available {
			battery.TemperatureF = battery.TemperatureC*9/5 + 32
		}
	}
	virtualTemperature := firstSourcedBatteryValue(root, banks, "VirtualTemperature")
	var virtualAvailable bool
	if virtualTemperature.present {
		var diagnostic string
		battery.VirtualTemperatureC, virtualAvailable, diagnostic = decodeTemperature(
			virtualTemperature.source,
			virtualTemperature.key,
			virtualTemperature.value,
		)
		if diagnostic != "" {
			warnings = append(warnings, diagnostic)
		}
	}
	battery.SetTemperatureAvailability(availability.TemperatureC, availability.TemperatureC, rawAvailable, virtualAvailable)
	battery.CycleCount = asInt(first(root, "CycleCount"))
	battery.CurrentCapacityMAh = asFloat(first(root, "AppleRawCurrentCapacity", "CurrentCapacity"))
	battery.FullChargeCapacityMAh = asFloat(first(root, "AppleRawMaxCapacity", "MaxCapacity"))
	battery.DesignCapacityMAh = asFloat(first(root, "DesignCapacity"))
	if battery.DesignCapacityMAh > 0 && battery.FullChargeCapacityMAh > 0 {
		battery.HealthPercent = battery.FullChargeCapacityMAh / battery.DesignCapacityMAh * 100
	}
	if battery.VoltageV > 0 {
		battery.EstimatedRemainingWh = battery.CurrentCapacityMAh / 1000 * battery.VoltageV
		battery.EstimatedFullWh = battery.FullChargeCapacityMAh / 1000 * battery.VoltageV
	}
	battery.CellDisconnectCount = asInt(first(root, "BatteryCellDisconnectCount"))
	battery.TimeToEmptyMinutes = validBatteryMinutes(asFloat(first(root, "TimeRemaining", "AvgTimeToEmpty")))
	battery.TimeToFullMinutes = validBatteryMinutes(asFloat(first(root, "AvgTimeToFull")))

	var diagnostic string
	// These private power fields have no published unit contract. Keep their
	// versioned watt fields unavailable instead of promoting a same-named value
	// from an arbitrary nested dictionary or guessing an encoding by magnitude.
	battery.BMSSystemPowerW, diagnostic = registryBMSSystemPower(root, banks)
	if diagnostic != "" {
		warnings = append(warnings, diagnostic)
	}
	battery.SystemEffectiveTotalLoadW, diagnostic = registryTelemetryPower(
		root,
		"PowerTelemetryData",
		"SystemEffectiveTotalLoad",
	)
	if diagnostic != "" {
		warnings = append(warnings, diagnostic)
	}
	battery.PowerDistributionInputW, diagnostic = registryTelemetryPower(
		root,
		"PowerDistribution",
		"IPDInputPower",
	)
	if diagnostic != "" {
		warnings = append(warnings, diagnostic)
	}

	cells := positiveFinite(collectNumbers(combined, "CellVoltage"))
	if len(cells) > 0 {
		sort.Float64s(cells)
		battery.CellVoltageMinMV = cells[0]
		battery.CellVoltageMaxMV = cells[len(cells)-1]
		battery.CellVoltageDeltaMV = battery.CellVoltageMaxMV - battery.CellVoltageMinMV
	}
	// Preserve the existing source selection and formulas, but carry individual
	// evidence to JSON. Invalid recursive aliases must not become available
	// zeros merely because another direct alias or the overall collector is OK.
	battery.SetPresentationAvailability(
		availability.CurrentA && currentNumeric,
		availability.NetWatts && currentNumeric && voltageNumeric,
		len(cells) > 1, // A cell-to-cell delta needs two usable measurements.
	)
	qmax := positiveFinite(collectNumbers(combined, "Qmax"))
	if len(qmax) > 1 {
		sort.Float64s(qmax)
		battery.QMaxDelta = qmax[len(qmax)-1] - qmax[0]
	}
	ra := positiveFinite(collectNumbers(combined, "WeightedRa"))
	if len(ra) > 1 {
		sort.Float64s(ra)
		battery.WeightedRADelta = ra[len(ra)-1] - ra[0]
	}

	details := asMap(first(root, "AdapterDetails"))
	rawDetails := first(root, "AppleRawAdapterDetails")
	if details == nil {
		if values := asSlice(rawDetails); len(values) > 0 {
			details = asMap(values[0])
		} else {
			details = asMap(rawDetails)
		}
	}
	directDetails := asMap(direct(root, "AdapterDetails"))
	directRawDetails := direct(root, "AppleRawAdapterDetails")
	if directDetails == nil {
		if values := asSlice(directRawDetails); len(values) > 0 {
			directDetails = asMap(values[0])
		} else {
			directDetails = asMap(directRawDetails)
		}
	}
	if details != nil {
		adapter.Name = asString(first(details, "Name", "Description", "Manufacturer"))
		adapter.RatedWatts = asFloat(first(details, "Watts"))
		adapter.ContractVoltageV = millivoltsToVolts(asFloat(first(details, "AdapterVoltage", "Voltage")))
		adapter.ContractCurrentA = milliampsToAmps(asFloat(first(details, "Current")))
		adapter.ContractWatts = adapter.ContractVoltageV * adapter.ContractCurrentA
	}
	if directDetails != nil {
		_, availability.AdapterWatts = number(direct(directDetails, "Watts"))
	}
	adapter.Connected = battery.ExternalConnected
	adapter.PortControllerMaxPowerW = milliwattsToWatts(
		maxNumber(positiveFinite(collectNumbers(root, "PortControllerMaxPower"))),
	)
	return battery, adapter, availability, warnings
}

func parseBatteryState(_ string, external, charging bool) string {
	switch {
	case charging:
		return "Charging"
	case external:
		return "Plugged In"
	default:
		return "Discharging"
	}
}

func pmsetReportsCharging(value string) bool {
	lower := strings.ToLower(value)
	if strings.Contains(lower, "discharging") ||
		strings.Contains(lower, "not charging") ||
		strings.Contains(lower, "charged") {
		return false
	}
	return strings.Contains(lower, "charging") || strings.Contains(lower, "finishing charge")
}

func percentFromPMSet(value string) (float64, bool) {
	for _, field := range strings.Fields(value) {
		if !strings.HasSuffix(field, "%;") && !strings.HasSuffix(field, "%") {
			continue
		}
		field = strings.TrimSuffix(strings.TrimSuffix(field, ";"), "%")
		var percent float64
		if _, err := fmt.Sscanf(field, "%f", &percent); err == nil && percent >= 0 && percent <= 100 {
			return percent, true
		}
	}
	return 0, false
}

func validBatteryMinutes(value float64) float64 {
	if value <= 0 || value >= 65535 {
		return 0
	}
	return value
}

func millivoltsToVolts(value float64) float64 { return value / 1000 }
func milliampsToAmps(value float64) float64   { return value / 1000 }
func milliwattsToWatts(value float64) float64 { return value / 1000 }

const (
	appleSmartBatterySource       = "AppleSmartBattery"
	batteryDataSource             = appleSmartBatterySource + ".BatteryData"
	powerTelemetrySource          = appleSmartBatterySource + ".PowerTelemetryData"
	powerDistributionSource       = appleSmartBatterySource + ".PowerDistribution"
	appleSmartBatteryBankSource   = "AppleSmartBatteryBank"
	batteryBankDataSource         = appleSmartBatteryBankSource + ".BatteryData"
	unsupportedNestedSourceSuffix = ".nested"
)

type sourcedBatteryValue struct {
	source  string
	key     string
	value   any
	present bool
}

type batteryRegistrySource struct {
	name  string
	value map[string]any
}

func normalizeTelemetryPower(source, key string, value any) (float64, bool, string) {
	_, ok := number(value)
	if !ok {
		return 0, false, unavailableUnitDiagnostic(source, key, "value is not numeric")
	}
	return 0, false, unavailableUnitDiagnostic(source, key, "power unit is not documented for this registry key")
}

func maxNumber(values []float64) float64 {
	var maximum float64
	for _, value := range values {
		if value > maximum {
			maximum = value
		}
	}
	return maximum
}

func decodeTemperature(source, key string, value any) (float64, bool, string) {
	raw, ok := number(value)
	if !ok {
		return 0, false, unavailableUnitDiagnostic(source, key, "value is not numeric")
	}
	var celsius float64
	switch {
	case source == appleSmartBatterySource && key == "Temperature":
		// Apple publishes the macOS Smart Battery Temperature property in
		// deci-Kelvin, matching the Smart Battery Data specification.
		celsius = raw/10 - 273.15
	case source == appleSmartBatterySource && key == "VirtualTemperature":
		// AppleSmartBattery converts this Apple Silicon property to centi-Celsius
		// before publishing it in the registry.
		celsius = raw / 100
	default:
		return 0, false, unavailableUnitDiagnostic(source, key, "unit is not defined for this registry schema")
	}
	if celsius < -20 || celsius > 85 {
		return 0, false, unavailableUnitDiagnostic(source, key, "decoded value is outside the supported battery range")
	}
	return celsius, true, ""
}

func registryBMSSystemPower(root map[string]any, banks []any) (float64, string) {
	if raw, present := exactNestedValue(root, "BatteryData", "SystemPower"); present {
		watts, _, diagnostic := normalizeTelemetryPower(batteryDataSource, "SystemPower", raw)
		return watts, diagnostic
	}
	for _, bank := range banks {
		if raw, present := exactNestedValue(asMap(bank), "BatteryData", "SystemPower"); present {
			watts, _, diagnostic := normalizeTelemetryPower(batteryBankDataSource, "SystemPower", raw)
			return watts, diagnostic
		}
	}
	if _, present := findKey(root, "SystemPower"); present {
		return 0, unavailableUnitDiagnostic(
			appleSmartBatterySource+unsupportedNestedSourceSuffix,
			"SystemPower",
			"unit is not defined outside "+batteryDataSource,
		)
	}
	for _, bank := range banks {
		if _, present := findKey(bank, "SystemPower"); present {
			return 0, unavailableUnitDiagnostic(
				appleSmartBatteryBankSource+unsupportedNestedSourceSuffix,
				"SystemPower",
				"unit is not defined outside "+batteryBankDataSource,
			)
		}
	}
	return 0, ""
}

func exactNestedValue(root map[string]any, container, key string) (any, bool) {
	if root == nil {
		return nil, false
	}
	values, ok := root[container].(map[string]any)
	if !ok {
		return nil, false
	}
	value, present := values[key]
	return value, present
}

func registryTelemetryPower(root map[string]any, container, key string) (float64, string) {
	source := appleSmartBatterySource + "." + container
	containerValue, containerPresent := directValue(root, container)
	if containerPresent {
		values := asMap(containerValue)
		if values == nil {
			return 0, unavailableUnitDiagnostic(source, key, "source is not a dictionary")
		}
		if raw, present := directValue(values, key); present {
			watts, _, diagnostic := normalizeTelemetryPower(source, key, raw)
			return watts, diagnostic
		}
		if _, present := findKey(values, key); present {
			return 0, unavailableUnitDiagnostic(source+unsupportedNestedSourceSuffix, key, "unit is not defined for this registry schema")
		}
	}
	if _, present := findKey(root, key); present {
		return 0, unavailableUnitDiagnostic(appleSmartBatterySource+unsupportedNestedSourceSuffix, key, "unit is not defined outside "+source)
	}
	return 0, ""
}

func firstSourcedBatteryValue(root map[string]any, banks []any, keys ...string) sourcedBatteryValue {
	sources := make([]batteryRegistrySource, 0, 1+len(banks))
	sources = append(sources, batteryRegistrySource{name: appleSmartBatterySource, value: root})
	for _, bank := range banks {
		if bankMap := asMap(bank); bankMap != nil {
			sources = append(sources, batteryRegistrySource{name: appleSmartBatteryBankSource, value: bankMap})
		}
	}

	for _, key := range keys {
		for _, source := range sources {
			if value, present := directValue(source.value, key); present {
				return sourcedBatteryValue{source: source.name, key: key, value: value, present: true}
			}
			if value, present := findKey(source.value, key); present {
				return sourcedBatteryValue{
					source:  source.name + unsupportedNestedSourceSuffix,
					key:     key,
					value:   value,
					present: true,
				}
			}
		}
	}
	return sourcedBatteryValue{}
}

func directValue(root map[string]any, wanted string) (any, bool) {
	if root == nil {
		return nil, false
	}
	value, present := root[wanted]
	return value, present
}

func unavailableUnitDiagnostic(source, key, reason string) string {
	if source == "" {
		source = "unknown battery source"
	}
	return fmt.Sprintf("%s.%s unavailable: %s", source, key, reason)
}

func shortError(err error) string {
	if err == nil {
		return ""
	}
	message := strings.TrimSpace(err.Error())
	const maximum = 240
	if len(message) > maximum {
		return message[:maximum] + "…"
	}
	return message
}
