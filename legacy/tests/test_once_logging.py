#!/usr/bin/env python3
"""Regression tests for the active legacy monitor's one-shot lifecycle."""

from __future__ import annotations

import csv
import inspect
import io
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

import mac_power_watch as monitor  # noqa: E402


def sample_row():
    return {
        "timestamp": "2026-07-26T00:00:00+00:00",
        "version": monitor.VERSION,
        "display_time": "2026-07-26 00:00:00",
        "phase": "test",
        "mode": "discharging",
        "power_source": "Battery Power",
        "battery_percent": 50.0,
        "battery_temp_c": 30.0,
        "battery_temp_f": 86.0,
        "virtual_temp_c": 30.0,
        "net_battery_watts": -12.0,
        "bms_system_power_w": 12.0,
        "preferred_system_power_w": 12.0,
        "charger_live_verdict": "battery power",
        "whole_mac_watts_estimate": 12.0,
        "whole_mac_watts_note": "test",
        "battery_voltage_v": 12.0,
        "battery_amperage_a": -1.0,
        "adapter_reported_watts": 0.0,
        "battery_health_percent": 95.0,
        "pm_status": "off",
    }


def once_args(**overrides):
    values = {
        "phase_file": "/tmp/phase",
        "powermetrics": False,
        "powermetrics_sample_ms": 1000,
        "log": "auto",
        "no_log": False,
        "debug_every": 30,
        "no_debug_json": False,
    }
    values.update(overrides)
    return SimpleNamespace(**values)


class OnceLoggingTests(unittest.TestCase):
    def test_bare_once_keeps_stdout_only_behavior(self):
        with (
            patch.object(monitor, "collect_reading", return_value=(sample_row(), {})),
            patch.object(monitor, "RunLogger") as logger,
            redirect_stdout(io.StringIO()) as output,
        ):
            result = monitor.run_once(once_args(), log_requested=False)

        self.assertEqual(result["battery_percent"], 50.0)
        self.assertIn("MacBook Power Monitor", output.getvalue())
        logger.assert_not_called()
        self.assertEqual(list(inspect.signature(monitor.print_once).parameters), ["phase_file"])

    def test_explicit_log_writes_one_header_and_one_data_row(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "one-shot.csv"
            with (
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {"raw": True})),
                redirect_stdout(io.StringIO()),
            ):
                monitor.run_once(once_args(log=str(path)), log_requested=True)

            with path.open(newline="", encoding="utf-8") as handle:
                rows = list(csv.reader(handle))

        self.assertEqual(len(rows), 2)
        self.assertEqual(rows[0], monitor.CSV_HEADERS)
        self.assertEqual(rows[1][monitor.CSV_HEADERS.index("battery_percent")], "50.0")

    def test_no_log_overrides_explicit_log(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "disabled.csv"
            with (
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {})),
                patch.object(monitor, "RunLogger") as logger,
                redirect_stdout(io.StringIO()),
            ):
                monitor.run_once(once_args(log=str(path), no_log=True), log_requested=True)

            self.assertFalse(path.exists())
            logger.assert_not_called()

    def test_one_shot_log_does_not_create_sidecars(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "one-shot.csv"
            with (
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {"raw": True})),
                redirect_stdout(io.StringIO()),
            ):
                monitor.run_once(once_args(log=str(path)), log_requested=True)

            self.assertEqual([item.name for item in Path(directory).iterdir()], ["one-shot.csv"])

    def test_explicit_log_does_not_create_default_logs_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            script_dir = root / "script"
            output_path = root / "output" / "one-shot.csv"
            with (
                patch.object(monitor, "__file__", str(script_dir / "mac_power_watch.py")),
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {})),
                redirect_stdout(io.StringIO()),
            ):
                monitor.run_once(once_args(log=str(output_path)), log_requested=True)

            self.assertTrue(output_path.is_file())
            self.assertFalse((script_dir / "logs").exists())

    def test_explicit_log_creates_private_file_and_new_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            output_directory = Path(directory) / "private-output"
            path = output_directory / "one-shot.csv"
            with (
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {})),
                redirect_stdout(io.StringIO()),
            ):
                monitor.run_once(once_args(log=str(path)), log_requested=True)

            self.assertEqual(stat.S_IMODE(output_directory.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)

    def test_explicit_log_accepts_existing_directory_symlink(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            real_directory = root / "real-output"
            real_directory.mkdir()
            linked_directory = root / "linked-output"
            os.symlink(real_directory, linked_directory)
            path = linked_directory / "one-shot.csv"
            with (
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {})),
                redirect_stdout(io.StringIO()),
            ):
                monitor.run_once(once_args(log=str(path)), log_requested=True)

            self.assertTrue((real_directory / "one-shot.csv").is_file())
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)

    def test_explicit_log_refuses_symlink_without_changing_target(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            target = root / "target.csv"
            target.write_text("preserve\n", encoding="utf-8")
            path = root / "one-shot.csv"
            os.symlink(target, path)

            with (
                patch.object(monitor, "collect_reading", return_value=(sample_row(), {})),
                redirect_stdout(io.StringIO()),
                self.assertRaises(OSError),
            ):
                monitor.run_once(once_args(log=str(path)), log_requested=True)

            self.assertEqual(target.read_text(encoding="utf-8"), "preserve\n")

    def test_requested_powermetrics_snapshot_is_used_before_reading(self):
        snapshot = {"pm_status": "ok", "soc_power_w": 9.5}
        row = sample_row()
        row.update(snapshot)
        calls = []

        def collect_powermetrics(sample_ms):
            calls.append(("powermetrics", sample_ms))
            return snapshot

        def collect_reading(phase_file, powermetrics_snapshot):
            calls.append(("reading", phase_file, powermetrics_snapshot))
            return row, {}

        with (
            patch.object(monitor, "collect_powermetrics_once", side_effect=collect_powermetrics),
            patch.object(monitor, "collect_reading", side_effect=collect_reading),
            redirect_stdout(io.StringIO()),
        ):
            result = monitor.run_once(once_args(powermetrics=True, powermetrics_sample_ms=750))

        self.assertEqual(
            calls,
            [("powermetrics", 750), ("reading", "/tmp/phase", snapshot)],
        )
        self.assertEqual(result["pm_status"], "ok")

    def test_powermetrics_collection_runs_once_synchronously(self):
        worker = Mock()
        worker.snapshot.return_value = {"pm_status": "sudo required; run: sudo -v"}
        with patch.object(monitor, "PowermetricsWorker", return_value=worker) as worker_type:
            result = monitor.collect_powermetrics_once(625)

        worker_type.assert_called_once_with(sample_ms=625)
        worker._run_once.assert_called_once_with()
        worker.snapshot.assert_called_once_with()
        self.assertEqual(result, {"pm_status": "sudo required; run: sudo -v"})

    def test_powermetrics_permission_failure_retains_actionable_status(self):
        error = subprocess.CalledProcessError(
            1,
            ["sudo", "-n", "powermetrics"],
            output="sudo: a password is required",
        )
        with patch.object(monitor.PowermetricsWorker, "_try_powermetrics", side_effect=error) as run:
            snapshot = monitor.collect_powermetrics_once(500)

        self.assertEqual(run.call_count, 3)
        self.assertEqual(snapshot["pm_status"], "sudo required; run: sudo -v")
        self.assertIsNone(snapshot["soc_power_w"])

    def test_powermetrics_without_power_fields_retains_diagnostic_status(self):
        with patch.object(monitor.PowermetricsWorker, "_try_powermetrics", return_value="sample"):
            snapshot = monitor.collect_powermetrics_once(500)

        self.assertEqual(snapshot["pm_status"], "no power fields found")
        self.assertIsNone(snapshot["soc_power_w"])

    def test_main_distinguishes_default_and_explicit_log(self):
        with patch.object(monitor, "run_once") as run:
            monitor.main(["--once"])
            self.assertFalse(run.call_args.kwargs["log_requested"])
            self.assertEqual(run.call_args.args[0].log, "auto")

            monitor.main(["--once", "--log=/tmp/one-shot.csv"])
            self.assertTrue(run.call_args.kwargs["log_requested"])
            self.assertEqual(run.call_args.args[0].log, "/tmp/one-shot.csv")

            monitor.main(["--once", "--lo", "/tmp/abbreviated.csv"])
            self.assertTrue(run.call_args.kwargs["log_requested"])
            self.assertEqual(run.call_args.args[0].log, "/tmp/abbreviated.csv")

    def test_default_interactive_logger_still_creates_sidecars(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "interactive.csv"
            logger = monitor.RunLogger(str(path))
            try:
                self.assertTrue(path.is_file())
                self.assertTrue(Path(logger.events_path).is_file())
                self.assertTrue(Path(logger.debug_path).is_file())
                for private_path in (
                    path,
                    Path(logger.events_path),
                    Path(logger.debug_path),
                ):
                    self.assertEqual(stat.S_IMODE(private_path.stat().st_mode), 0o600)
            finally:
                logger.close()


if __name__ == "__main__":
    unittest.main()
