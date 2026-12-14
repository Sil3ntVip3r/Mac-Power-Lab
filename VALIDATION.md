# Validation

MacPowerLab combines ordinary CI, local pre-release validation, and tag-release
checks:

- CI verifies `gofmt`, `go vet ./...`, `go test ./...`, targeted race tests,
  Darwin arm64 and amd64 cross-builds, Swift parsing, and a native Swift build.
- `scripts/run_tests.sh`, which is also used by the local packaging and real-Mac
  validation scripts, verifies formatting, vetting, uncached Go tests, Darwin
  cross-builds, and Swift parsing when `swiftc` is available.
- CI, the local pre-release script, and the tag-release workflow all compile the
  active legacy Python tools, run their unit tests, smoke-test the legacy help
  command, and verify `legacy/MANIFEST_SHA256.txt`.
- The tag-release workflow repeats formatting, Go tests, and vetting; builds
  Darwin arm64, Darwin amd64, and Linux amd64 command-line binaries; and creates
  SHA-256 checksums for the release assets.

A full `go test -race ./...` pass remains a required pre-release check. Live
battery, charger, and `powermetrics` require a Mac and are exercised by
`scripts/validate_on_mac.sh`; native Metal workloads and SwiftUI linking are
validated by `scripts/bootstrap_macos.sh` and `scripts/build_swiftui_app.sh`.

Milestone 1 validation commands:

```bash
test -z "$(gofmt -l cmd internal)"
go test -count=1 ./...
go vet ./...
go test -race -count=1 ./internal/server ./internal/collector \
  ./internal/benchmark ./internal/store ./internal/attribution \
  ./internal/config ./internal/priority
GOMAXPROCS=2 go test -race -count=1 -p 1 ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./cmd/macpowerlab
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build ./cmd/macpowerlab
xcrun swiftc -parse swiftui/Sources/MacPowerLabApp/*.swift
swift build --package-path swiftui
./scripts/bootstrap_macos.sh
```

The final three commands must run on macOS. `scripts/validate_on_mac.sh` additionally exercises sudo-backed sensors, parity, safe monitoring, and full monitoring on real hardware.

## Battery presentation regression (no sensors)

The Go regression exercises battery parsing, sample composition, status JSON,
and JSONL flush/readback with synthetic inputs. Its optional fixture output is
consumed by the actual Swift model and presentation tests. Use a fresh private
directory so earlier evidence is preserved:

```bash
umask 077
BATTERY_TEST_DIR=$(mktemp -d "${TMPDIR:-/tmp}/macpowerlab-battery-test.XXXXXX")
export MPL_BATTERY_PRESENTATION_FIXTURES="$BATTERY_TEST_DIR/fixtures.json"
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
  GOCACHE="$BATTERY_TEST_DIR/go-cache" \
  go test -count=1 ./internal/model ./internal/collector -run 'TestBattery(JSON|Presentation)' && \
  xcrun swift test --package-path swiftui \
    --scratch-path "$BATTERY_TEST_DIR/swift-build" \
    --cache-path "$BATTERY_TEST_DIR/swift-cache" \
    --config-path "$BATTERY_TEST_DIR/swift-config" \
    --security-path "$BATTERY_TEST_DIR/swift-security"
```

Both commands must exit zero, including the Go-to-Swift fixture test. Without
`MPL_BATTERY_PRESENTATION_FIXTURES`, that cross-language test explicitly skips;
such a run alone does not establish the serialization-to-display regression.
This synthetic check does not replace hardware or app-launch validation.
