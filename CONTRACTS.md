# Contracts

The canonical schema version is `v1`. Contract files live in `contracts/v1` and are mirrored to `schemas/` for compatibility.

- `macpowerlab.power_sample.v1`
- `macpowerlab.app_power.v1`
- `macpowerlab.event.v1`
- `macpowerlab.test_run.v1`
- `macpowerlab.session.v1`
- `macpowerlab.status.v1`
- `macpowerlab.session_summary.v1`
- `macpowerlab.report_artifact.v1`
- `macpowerlab.parity_report.v1`
- `macpowerlab.runtime_settings.v1`

Changes that remove or reinterpret existing fields require a new schema version. Additive optional fields may be introduced within v1. JSONL is the canonical streaming format; reports and SQLite are derived views.

`macpowerlab.session.v1` now permits the additive `runtime_settings` property. New monitoring sessions always include it; readers of older session documents must continue to accept its absence. The standalone settings schema is strict and rejects unknown fields, invalid profile identifiers, out-of-range values, and inconsistent logging state.

The existing optional battery numbers `current_a`, `net_w`, and
`cell_voltage_delta_mv` retain their names, numeric types, units, and formulas.
An available zero is serialized as `0`; unavailable values remain omitted.
Availability is field-specific source evidence, not general collector health;
cell delta requires at least two usable positive finite cell readings. No
presence metadata is added to the wire. Explicit numeric presence survives
JSONL readback, while absent or null
historical values remain unavailable. Unmarked zero values constructed by older
Go callers retain their previous omission behavior.

## Battery temperature

The optional v1 numbers `temperature_c`, `temperature_f`, `temperature_raw`,
`virtual_temperature_c`, `battery_trend_c_per_min` and `max_battery_temp_c`
preserve explicit numeric zero. Missing and null fields in historical records
are unavailable. Decode independent records into fresh Go values. On a reused
receiver, omission retains existing evidence and explicit null clears it.
Unmarked finite nonzero Go values remain supported. Unmarked zeros are omitted.

Only the root AppleSmartBattery `Temperature` reading in deci-Kelvin supplies
physical Celsius and derived Fahrenheit. A finite selected raw number can be
shown even if its schema or range prevents conversion. Raw zero does not mean
zero Celsius. Root `VirtualTemperature` uses centi-Celsius independently.
Missing physical temperature still fails the required parity check.

A trend needs two available points separated in time within five minutes.
Missing readings add no point and produce no battery trend or state. The
existing estimator uses composition times, so a fresh cached reading can
contribute more than once and a later reading can bridge a gap in that window.
A stale live view retains its last fresh timestamp and warning. Resetting history
on gaps or requiring distinct sensor timestamps would change the estimator
and needs a separate decision.

Reports take the maximum of available physical Celsius readings. Without any,
the maximum is omitted. Comparisons require both maxima to compute a delta.

## Timestamped cumulative reports

Each report request captures flushed JSONL byte boundaries and generates an immutable artifact under:

```text
sessions/<session-id>/reports/<timestamp>/
  MacPowerLab_Summary_<timestamp>.json
  MacPowerLab_Report_<timestamp>.md
  MacPowerLab_Report_<timestamp>.html
  artifact.json
```

`reports/latest.json` points to the newest completed artifact. Historical report directories are never overwritten. Each artifact contains all session records from the session start through its `data_through` boundary.
