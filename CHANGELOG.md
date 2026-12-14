# Changelog

All notable changes to Mac Power Lab are documented here. Detailed historical notes are available in [`docs/releases`](docs/releases/).

## [Unreleased]

### Fixed
- Rejected unsupported memory allocations before launch and in the native memory workload. Requests below 128 MiB no longer expand to automatic sizing.
- Validated every benchmark phase before monitor startup. Invalid API requests now return HTTP 400 without replacing previous progress.
- CPU and GPU workloads now exit nonzero when worker creation or a Metal command fails. The GPU completion count excludes failed commands.
- Kept benchmark ownership through delayed workload cleanup. Stop callers can time out while progress continues to show the pending cleanup.
- Kept the session open for terminal benchmark recording during orderly CLI and API shutdown, including live-only sessions. Recording failures now remain visible alongside cancellation.
- Preserved measured zero battery temperatures and trends across JSONL, terminal and SwiftUI display. Reports now include negative maxima and show unavailable temperatures and comparison deltas as `n/a`. Missing physical temperature produces a source warning.
- Preserved measured zero battery current, net watts, and equal-cell voltage delta through JSON persistence and SwiftUI display without treating missing historical or unavailable fields as zero. Battery Flow now distinguishes positive, negative, zero, and unavailable finite net flow independently of the charging flag.
- Made legacy `--once --log FILE` synchronously collect requested `powermetrics` data and write exactly one CSV sample without changing bare `--once` or creating debug sidecars.
- Made parity accept the active legacy battery-amperage column while retaining the historical alias, strictly validate compared CSV fields, require successful Go and legacy `powermetrics` samples, and bound both collectors under one cancelable iteration context.
- Removed temporary self-committing pull-request workflows, kept CI read-only, and added legacy Python, manifest, and macOS diagnostics regressions to the standard validation path.
- Preserved fractional benchmark durations, rejected materially early successful workload exits, and honored explicit native source and binary directory overrides.
- Gave benchmark workloads one `Wait` owner, terminated complete process groups under a shared grace period, cleaned up descendants after partial startup failures, and capped retained workload output while continuing to drain subprocess pipes.
- Kept interactive sudo prompts in the terminal foreground, propagated termination signals through privilege, priority, build, benchmark, and collector startup work, and reaped continuous `powermetrics` process groups when their output streams end.
- Made monitor shutdown wait for session-store closure and return the same terminal close error from every completed `Stop` call.
- Prevented stale mandatory battery snapshots and known receipt gaps from becoming persisted or energy-integrated observations while retaining a stale live view and marking recovered durable samples so reports skip unavailable intervals.
- Made API discovery publication single-owner for the server lifetime, protected unrelated token/address files during failures and cleanup, and required the SwiftUI launcher to authenticate the exact versioned status contract at a numeric loopback address.
- Resolved caller-relative server data and token paths without changing the process working directory while keeping bundled resource paths explicit.
- Added checkpoint-based type, permission, and filesystem-identity validation for private data, SQLite, session discovery, report generation, and support-bundle paths. These checks fail when a changed path is observed but are not an atomic no-follow guarantee against concurrent same-user pathname replacement between checkpoints.
- Added fixed internal bounds for archive entries and directories, session/report metadata, retained report records, warning sets, application identities, benchmark identities, and workload output; over-limit inputs now fail before session, report, or archive publication.
- Validated supported report schemas, required timestamps, session identity, and immutable artifact/summary consistency while accepting equivalent physical path aliases and supported historical session metadata.
- Removed magnitude-based battery temperature and private telemetry-power unit guessing from the Go collector and active legacy monitor. Both decode only source-defined root `AppleSmartBattery` temperature keys; undocumented private power values remain unavailable rather than being promoted into watt fields.
- Preserved cloned battery source statuses and warnings in one-shot samples together with the current `powermetrics` status.
- Made legacy monitor and macOS security-diagnostic outputs private and symlink-resistant, and bounded CLI parsing of legacy CSV, plist, and `powermetrics` inputs.
- Built source releases and SwiftUI app resources from tracked-file allowlists plus fixed build outputs, excluded untracked local files, derived package names from the authoritative version, and published archive/checksum sets checksum-last with rollback.
- Made cross-builds keep a host-native local `bin/macpowerlab` alias, while portable source archives include only architecture-qualified binaries instead of a producer-native generic alias.
- Forced explicit native-workload builds to recompile into a transactional staging set, pinned their deployment target to the app's macOS 14 minimum, validated prebuilt and compiled workloads as compatible current-architecture Mach-O executables, and rejected incompatible executables before app-resource staging.

## [1.5.0] - 2026-07-16

### Added
- Added observed cadence diagnostics for SwiftUI polling, backend live publication, battery, `powermetrics`, app attribution, and durable logging.
- Added live benchmark priority observations that record the backend and each running workload process while the phase is active.
- Added `macpowerlab support pack`, with archive-level credential and private-key exclusion.
- Added versioned runtime profiles with independent live, collector, application-attribution, and durable-log cadences.
- Added local-only Live-only mode, strict private settings persistence, settings API/CLI/SwiftUI controls, and conservative ordinary process priority.
- Added complete effective collection options to new session metadata and durable product, UX, privacy, and roadmap documentation.

### Fixed
- Scaled the bounded benchmark phase-completion grace for long soaks and treated successful workload exits as authoritative when a deadline races with final cleanup.
- Recorded the actual support-bundle creation time in `MANIFEST_macpowerlab.json` while retaining normalized TAR member and gzip header timestamps.
- Removed the duplicate store-level cadence calculation so the collector manager is the single owner of durable log deadlines.
- Prevented support bundles from including local API tokens, token-address files, launcher scripts, SQLite sidecars, Finder metadata, or private-key material.
- Made settings restarts transactional so persistence or shutdown failure cannot launch overlapping collectors.
- Disabled misleading historical report generation while durable logging is off and extended the settings-update client timeout.
- Corrected Apple Silicon `powermetrics` CPU, GPU, package, ANE, DRAM, and cluster power fields from milliwatts to watts using explicit source units.
- Treated an empty optional `AppleSmartBatteryBank` result as not present instead of producing a repeated parse warning.
- Generated immutable timestamped report snapshots that remain cumulative from session start and preserve every earlier report.
- Made **Generate Report** visibly show progress, open the generated HTML report, and retain actions to reopen it or reveal it in Finder.
- Displayed valid zero application-attribution values as `0.00 W` instead of `n/a` while preserving `n/a` for unavailable attribution.

## [1.4.0] - 2026-07-13

### Fixed
- Corrected battery electrical unit conversion and charging-state parsing.
- Hardened telemetry freshness, channel closure, and bounded process collection.
- Enforced power-conserving application attribution.
- Strengthened benchmark lifecycle ownership and terminal-state reporting.
- Added graceful SQLite mirror degradation and stronger JSONL/report validation.
- Hardened archive creation against symlinks, special files, and partial publication.
- Improved API shutdown, parity timing, plist bounds, and deterministic field selection.

## [1.3.0] - 2026-07-13

### Changed
- Principal Go concurrency, lifecycle, storage, report, and archive hardening.
- Added narrow dependency interfaces and expanded race/integration coverage.

## [1.2.0] - 2026-07-13

### Added
- Dedicated Overview, Battery & Charging, Performance, Applications, and Full Monitor workspaces.
- Full-height sortable application table with Power, Activity, I/O, and Identity modes.

## [1.1.0] - 2026-07-13

### Added
- Expanded benchmark catalog and validated custom benchmark builder.
- Sortable application attribution columns and richer benchmark explanations.

## [1.0.0] - 2026-07-13

### Added
- Go monitoring engine, native workloads, SwiftUI application, CLI/TUI, local API, versioned contracts, storage, reports, and legacy parity implementation.
