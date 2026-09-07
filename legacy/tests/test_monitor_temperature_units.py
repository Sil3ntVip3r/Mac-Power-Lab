#!/usr/bin/env python3
"""Regression tests for the active legacy monitor's temperature contract."""

from __future__ import annotations

import math
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from mac_power_watch import (  # noqa: E402
    battery_data_stats,
    power_distribution_stats,
    power_telemetry_stats,
    primary_total_load,
    telemetry_power_to_watts,
    temperature_from_battery,
)


class MonitorTemperatureUnitTests(unittest.TestCase):
    def test_root_temperature_uses_deci_kelvin(self) -> None:
        raw, celsius, fahrenheit, virtual_raw, virtual_c, virtual_f = temperature_from_battery(
            {"Temperature": 3000}
        )
        self.assertEqual(raw, 3000.0)
        self.assertAlmostEqual(celsius, 26.85)
        self.assertAlmostEqual(fahrenheit, 80.33)
        self.assertIsNone(virtual_raw)
        self.assertIsNone(virtual_c)
        self.assertIsNone(virtual_f)

    def test_root_virtual_temperature_uses_centi_celsius(self) -> None:
        result = temperature_from_battery({"VirtualTemperature": 3400})
        self.assertEqual(result[3], 3400.0)
        self.assertAlmostEqual(result[4], 34.0)
        self.assertAlmostEqual(result[5], 93.2)

    def test_unknown_aliases_and_nested_or_bank_values_are_unavailable(self) -> None:
        result = temperature_from_battery(
            {
                "BatteryTemperature": 3000,
                "temperature": 3000,
                "BatteryData": {
                    "Temperature": 3000,
                    "VirtualTemperature": 3400,
                },
            },
            [
                {
                    "Temperature": 3000,
                    "VirtualTemperature": 3400,
                    "BatteryData": {"Temperature": 3000},
                }
            ],
        )
        self.assertEqual(result, (None, None, None, None, None, None))

    def test_malformed_zero_nonfinite_and_out_of_range_values_are_unavailable(self) -> None:
        for key, value in (
            ("Temperature", "unknown"),
            ("Temperature", True),
            ("Temperature", 0),
            ("Temperature", math.nan),
            ("Temperature", math.inf),
            ("Temperature", 5000),
            ("VirtualTemperature", -math.inf),
            ("VirtualTemperature", False),
            ("VirtualTemperature", 10000),
        ):
            with self.subTest(key=key, value=value):
                self.assertEqual(
                    temperature_from_battery({key: value}),
                    (None, None, None, None, None, None),
                )


class MonitorPrivatePowerUnitTests(unittest.TestCase):
    def test_private_registry_power_values_remain_raw_and_unavailable_as_watts(self) -> None:
        self.assertIsNone(telemetry_power_to_watts(24_175))

        bms = battery_data_stats(
            {"BatteryData": {"SystemPower": 42, "AdapterPower": 96}}
        )
        self.assertIsNone(bms["bms_system_power_w"])
        self.assertIsNone(bms["bms_adapter_power_w"])

        telemetry = power_telemetry_stats(
            {
                "PowerTelemetryData": {
                    "BatteryPower": 10_000,
                    "SystemLoad": 20_000,
                    "SystemPowerIn": 30_000,
                    "SystemEffectiveTotalLoad": 40_000,
                }
            }
        )
        self.assertEqual(telemetry["telemetry_system_effective_total_load_raw"], 40_000)
        for key in (
            "telemetry_battery_power_w",
            "telemetry_system_load_w",
            "telemetry_system_power_in_w",
            "telemetry_system_effective_total_load_w",
        ):
            self.assertIsNone(telemetry[key])

        distribution = power_distribution_stats(
            {
                "PowerDistribution": {
                    "IPDInputPower": 50_000,
                    "IPDInputVoltage": 20_000,
                    "IPDInputCurrent": 2_500,
                }
            }
        )
        self.assertEqual(distribution["pd_ipd_input_power_raw"], 50_000)
        self.assertIsNone(distribution["pd_ipd_input_power_w"])
        self.assertEqual(distribution["pd_ipd_input_voltage_raw"], 20_000)
        self.assertIsNone(distribution["pd_ipd_input_voltage_v"])
        self.assertEqual(distribution["pd_ipd_input_current_raw"], 2_500)
        self.assertIsNone(distribution["pd_ipd_input_current_a"])

    def test_primary_load_ignores_private_and_adapter_guesses(self) -> None:
        unsupported = {
            "mode": "PLUGGED IN",
            "power_source": "AC Power",
            "net_battery_watts": 5,
            "bms_system_power_w": 42,
            "telemetry_system_effective_total_load_w": 50,
            "pd_ipd_input_power_w": 60,
            "adapter_calculated_watts": 140,
            "adapter_reported_watts": 140,
            "soc_power_w": None,
        }
        self.assertEqual(
            primary_total_load(unsupported),
            (None, "no source-defined total-load signal"),
        )

        with_powermetrics = dict(unsupported, soc_power_w=7.5)
        self.assertEqual(
            primary_total_load(with_powermetrics),
            (7.5, "powermetrics SoC/component estimate"),
        )

        on_battery = dict(unsupported, mode="DISCHARGING", net_battery_watts=-12)
        self.assertEqual(primary_total_load(on_battery), (12, "battery discharge watts"))


if __name__ == "__main__":
    unittest.main()
