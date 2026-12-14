# Architecture

## Layering

1. `internal/collector` owns macOS subprocesses and raw sensor parsing.
2. `internal/model` owns stable versioned domain contracts.
3. `internal/attribution` converts process/coalition activity into confidence-labelled power estimates.
4. `internal/store` persists streaming JSONL and an optional SQLite mirror.
5. `internal/benchmark` owns validated plans, native workload builds, locks, cancellation, and progress.
6. `internal/report` and `internal/archive` consume stable contracts without collector dependencies.
7. `internal/server` exposes a loopback-only, bearer-token API to SwiftUI.
8. `internal/tui` renders the terminal dashboard.
9. `internal/config` owns the versioned runtime-settings contract, presets, strict validation, and private atomic persistence.
10. `internal/priority` owns ordinary macOS niceness and benchmark-child normalization; it exposes no real-time scheduling policy.

Dependencies point inward toward models and contracts. Collectors do not own reporting, benchmark plans do not parse sensor formats, and the SwiftUI app never reads privileged sensors directly.

## Sensor hierarchy

On Battery Power:

1. Battery discharge watts.
2. `powermetrics` package estimate.
3. `powermetrics` component sum.
4. Unavailable when none of those source-defined signals is present.

Private registry values such as `BatteryData.SystemPower`,
`PowerTelemetryData.SystemEffectiveTotalLoad`, and
`PowerDistribution.IPDInputPower` are not promoted into versioned watt fields:
their published registry schemas do not establish a power unit. A present value
therefore remains unavailable and produces one bounded source warning rather
than being recursively selected or normalized by magnitude.

On AC Power, MacPowerLab estimates charger output from system load plus battery charge acceptance, or subtracts battery assist. Exact wall draw still requires external metering.

## Application attribution

The process collector prefers resource coalitions, then responsible PID, then task PID. CPU power is distributed by CPU time, GPU power by GPU time, and residual dynamic power by Apple Energy Impact, wakeups, disk, and network activity. Baseline platform power is learned separately for AC and battery states.

Attribution is explicitly estimated, bounded, streaming, and confidence-labelled.

## Persistence

Canonical records are append-only JSONL. Session metadata and summaries use atomic JSON replacement. SQLite is an optional query mirror, not the source of truth. This allows recovery if SQLite is missing or a process is interrupted.

Live publication and durable persistence are separate paths. The collector manager is the single owner of both live and durable deadlines, composing once when deadlines coincide. The store never calculates a second cadence; it retains one deep-copied latest pending sample between explicit durable writes. Periodic buffer flushes do not publish that pending sample. Report snapshots, shutdown, runtime-profile restarts, and benchmark phase boundaries explicitly flush it.

The manager tracks requested and exponentially smoothed observed cadences for live publication, battery collection, `powermetrics`, application attribution, and durable logging. SwiftUI additionally measures successful status-poll delivery so backend and client responsiveness can be distinguished.

Live-only sessions still persist session metadata, events, and benchmark results, but leave canonical power-sample and app-attribution logs empty.

## Runtime settings and restart ownership

The effective `macpowerlab.runtime_settings.v1` document is embedded in every new monitoring session. CLI monitoring commands load `<data-dir>/runtime-settings.json` before applying explicit flags. The SwiftUI app reads and updates the same settings through authenticated loopback endpoints.

The server serializes monitor, benchmark, and settings transitions. It rejects settings changes during an active benchmark. A settings change while monitoring flushes and closes the old session, starts a new monitor with the requested configuration, atomically persists the settings, and publishes the new monitor. A failed start or persistence attempt makes a best-effort rollback to the previous configuration in another fresh session; samples from different effective configurations are never appended to one session.

## Benchmark cancellation and session ownership

A benchmark holds the controller mutex, the advisory lock and, for API runs,
the engine reservation through workload cleanup and the terminal phase write
attempt. After ten seconds of waiting for canceled phase cleanup, progress
remains running and displays a warning. Stop callers can time out while this
ownership continues. New runs and runtime settings changes remain blocked.

```text
CLI signal or API root cancellation
  -> reject new work and cancel the workload
  -> wait for the worker, including owned child waits and log finalization
  -> flush the phase boundary and attempt the terminal test_run write
  -> finish controller teardown and release the run
  -> cancel the monitor and drain its producers
  -> close the session store and publish the monitor result
```

The CLI forwards signals to monitor startup, then owns monitor cancellation
until Run returns. Each API monitor has a root cancellation callback that
waits for the reserved run. Explicit monitor stop and settings replacement
unregister that callback and cancel their own monitor. A stop deadline limits
the caller's wait for the worker. It cannot force a blocked worker to finish.
An unresolved worker can keep the session open indefinitely.

Worker completion covers the direct children and cleanup routines the backend
owns. It cannot establish that every descendant exited or that GPU operations
finished. A natural exit before the phase deadline remains valid during slow
log finalization. Live-only sessions retain benchmark records. Recording and
store close errors are reported separately from ordinary cancellation. A write
attempt alone does not guarantee persistence through I/O failure or process death.

## Native workload exit status

If CPU thread creation fails, the workload stops and joins every worker
it started before returning a nonzero exit status. If a Metal command
fails, the GPU workload waits for the rest of the submitted batch, counts
only successful commands and exits nonzero. SIGINT or SIGTERM alone
still requests a graceful stop with exit status zero.

The controller can still miss a native failure when cancellation races
with child exit. Preserving both errors is deferred to Batch 2B.

## Benchmark priority evidence

Benchmark phases record an additive priority observation while workload processes are alive. Each final `test_run` stores the requested and observed backend nice value plus the PID, label, and observed nice value of every workload process. Reports surface this evidence so benchmark neutrality can be verified without manually catching short-lived processes with `ps`.

## Sanitized support archives

All archives use a deny policy before file contents are opened. Local API token files, token-address files, launcher commands, transient SQLite sidecars, Finder metadata, and private-key formats are omitted and listed by reason in the archive manifest. `macpowerlab support pack` packages the application data directory to an output outside that directory.
