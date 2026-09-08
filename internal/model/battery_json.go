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

// MarshalJSON preserves available zeros for these three existing optional
// numeric fields. All other fields retain their original omitempty behavior.
func (b BatterySample) MarshalJSON() ([]byte, error) {
	type plain BatterySample
	return json.Marshal(struct {
		plain
		CurrentA           *float64 `json:"current_a,omitempty"`
		NetWatts           *float64 `json:"net_w,omitempty"`
		CellVoltageDeltaMV *float64 `json:"cell_voltage_delta_mv,omitempty"`
	}{
		plain:              plain(b),
		CurrentA:           presentationNumber(b.CurrentA, b.currentAPresence),
		NetWatts:           presentationNumber(b.NetWatts, b.netWattsPresence),
		CellVoltageDeltaMV: presentationNumber(b.CellVoltageDeltaMV, b.cellDeltaPresence),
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
		CurrentA           json.RawMessage `json:"current_a"`
		NetWatts           json.RawMessage `json:"net_w"`
		CellVoltageDeltaMV json.RawMessage `json:"cell_voltage_delta_mv"`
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
	*b = BatterySample(decoded)
	return nil
}
