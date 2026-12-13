package model

import (
	"bytes"
	"encoding/json"
	"math"
)

type measurementPresence uint8

const (
	presenceUnknown measurementPresence = iota
	presenceUnavailable
	presenceAvailable
)

// SetPresentationAvailability records field-specific source evidence without
// changing measurement values or exposing additional JSON properties. A healthy
// collector alone cannot establish that an individual zero was measured.
func (b *BatterySample) SetPresentationAvailability(currentA, netWatts, cellDelta bool) {
	b.currentAPresence = measuredPresence(currentA)
	b.netWattsPresence = measuredPresence(netWatts)
	b.cellDeltaPresence = measuredPresence(cellDelta)
}

func measuredPresence(available bool) measurementPresence {
	if available {
		return presenceAvailable
	}
	return presenceUnavailable
}

func presentationNumber(value float64, presence measurementPresence) *float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) || presence == presenceUnavailable {
		return nil
	}
	// Preserve nonzero values from existing Go callers that have no explicit
	// presence metadata. An unmarked zero is ambiguous and remains omitted.
	if presence == presenceUnknown && value == 0 {
		return nil
	}
	return &value
}

// SetTemperatureAvailability keeps each signal independent, including raw
// readings whose source does not support conversion to physical units.
func (b *BatterySample) SetTemperatureAvailability(celsius, fahrenheit, raw, virtual bool) {
	b.temperatureCPresence = measuredPresence(celsius)
	b.temperatureFPresence = measuredPresence(fahrenheit)
	b.temperatureRawPresence = measuredPresence(raw)
	b.virtualTemperatureCPresence = measuredPresence(virtual)
}

func (b BatterySample) HasTemperatureC() bool {
	return presentationNumber(b.TemperatureC, b.temperatureCPresence) != nil
}

// Initialize the wire pointer from the receiver so omitted fields retain
// existing values. An explicit null clears it.
func decodedMeasurement(value *float64) (float64, measurementPresence) {
	if value == nil {
		return 0, presenceUnknown
	}
	return *value, presenceAvailable
}

// MarshalJSON preserves measured zeros in optional numeric fields.
func (b BatterySample) MarshalJSON() ([]byte, error) {
	type plain BatterySample
	return json.Marshal(struct {
		plain
		TemperatureC        *float64 `json:"temperature_c,omitempty"`
		TemperatureF        *float64 `json:"temperature_f,omitempty"`
		TemperatureRaw      *float64 `json:"temperature_raw,omitempty"`
		VirtualTemperatureC *float64 `json:"virtual_temperature_c,omitempty"`
		CurrentA            *float64 `json:"current_a,omitempty"`
		NetWatts            *float64 `json:"net_w,omitempty"`
		CellVoltageDeltaMV  *float64 `json:"cell_voltage_delta_mv,omitempty"`
	}{
		plain:               plain(b),
		TemperatureC:        presentationNumber(b.TemperatureC, b.temperatureCPresence),
		TemperatureF:        presentationNumber(b.TemperatureF, b.temperatureFPresence),
		TemperatureRaw:      presentationNumber(b.TemperatureRaw, b.temperatureRawPresence),
		VirtualTemperatureC: presentationNumber(b.VirtualTemperatureC, b.virtualTemperatureCPresence),
		CurrentA:            presentationNumber(b.CurrentA, b.currentAPresence),
		NetWatts:            presentationNumber(b.NetWatts, b.netWattsPresence),
		CellVoltageDeltaMV:  presentationNumber(b.CellVoltageDeltaMV, b.cellDeltaPresence),
	})
}

// UnmarshalJSON retains explicit numeric presence through persisted-data
// readback. Missing historical fields are not promoted to measured zeros.
func (b *BatterySample) UnmarshalJSON(data []byte) error {
	type plain BatterySample
	decoded := plain(*b)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields struct {
		TemperatureC        json.RawMessage `json:"temperature_c"`
		TemperatureF        json.RawMessage `json:"temperature_f"`
		TemperatureRaw      json.RawMessage `json:"temperature_raw"`
		VirtualTemperatureC json.RawMessage `json:"virtual_temperature_c"`
		CurrentA            json.RawMessage `json:"current_a"`
		NetWatts            json.RawMessage `json:"net_w"`
		CellVoltageDeltaMV  json.RawMessage `json:"cell_voltage_delta_mv"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	updatePresence := func(raw json.RawMessage, current *measurementPresence) {
		if raw != nil {
			*current = measuredPresence(!bytes.Equal(bytes.TrimSpace(raw), []byte("null")))
		}
	}
	updatePresence(fields.CurrentA, &decoded.currentAPresence)
	updatePresence(fields.NetWatts, &decoded.netWattsPresence)
	updatePresence(fields.CellVoltageDeltaMV, &decoded.cellDeltaPresence)
	updatePresence(fields.TemperatureC, &decoded.temperatureCPresence)
	updatePresence(fields.TemperatureF, &decoded.temperatureFPresence)
	updatePresence(fields.TemperatureRaw, &decoded.temperatureRawPresence)
	updatePresence(fields.VirtualTemperatureC, &decoded.virtualTemperatureCPresence)
	*b = BatterySample(decoded)
	return nil
}

func (s *ThermalSample) SetBatteryTrendCPerMin(value float64) {
	s.BatteryTrendCPerMin = value
	s.trendPresence = presenceAvailable
}

func (s ThermalSample) HasBatteryTrend() bool {
	return presentationNumber(s.BatteryTrendCPerMin, s.trendPresence) != nil
}

func (s ThermalSample) MarshalJSON() ([]byte, error) {
	type plain ThermalSample
	return json.Marshal(struct {
		plain
		Value *float64 `json:"battery_trend_c_per_min,omitempty"`
	}{plain(s), presentationNumber(s.BatteryTrendCPerMin, s.trendPresence)})
}

func (s *ThermalSample) UnmarshalJSON(data []byte) error {
	type plain ThermalSample
	decoded := struct {
		plain
		Value *float64 `json:"battery_trend_c_per_min"`
	}{plain: plain(*s), Value: presentationNumber(s.BatteryTrendCPerMin, s.trendPresence)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	decoded.BatteryTrendCPerMin, decoded.trendPresence = decodedMeasurement(decoded.Value)
	*s = ThermalSample(decoded.plain)
	return nil
}

func (s *SessionSummary) SetMaxBatteryTempC(value float64) {
	s.MaxBatteryTempC = value
	s.maxTempPresence = presenceAvailable
}

func (s SessionSummary) HasMaxBatteryTempC() bool {
	return presentationNumber(s.MaxBatteryTempC, s.maxTempPresence) != nil
}

func (s SessionSummary) MarshalJSON() ([]byte, error) {
	type plain SessionSummary
	return json.Marshal(struct {
		plain
		Value *float64 `json:"max_battery_temp_c,omitempty"`
	}{plain(s), presentationNumber(s.MaxBatteryTempC, s.maxTempPresence)})
}

func (s *SessionSummary) UnmarshalJSON(data []byte) error {
	type plain SessionSummary
	decoded := struct {
		plain
		Value *float64 `json:"max_battery_temp_c"`
	}{plain: plain(*s), Value: presentationNumber(s.MaxBatteryTempC, s.maxTempPresence)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	decoded.MaxBatteryTempC, decoded.maxTempPresence = decodedMeasurement(decoded.Value)
	*s = SessionSummary(decoded.plain)
	return nil
}
