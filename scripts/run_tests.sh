#!/bin/zsh
set -euo pipefail
source "${0:A:h}/lib.sh"
require go
require python3
UNFORMATTED=$(gofmt -l cmd internal || true)
[[ -z "$UNFORMATTED" ]] || { echo "$UNFORMATTED"; exit 1; }
go vet ./...
go test -count=1 ./...
python3 -m compileall -q legacy
python3 -m unittest discover -s legacy/tests -v
python3 legacy/mac_power_watch.py --help >/dev/null
(
  cd legacy
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c MANIFEST_SHA256.txt
  else
    require shasum
    shasum -a 256 -c MANIFEST_SHA256.txt
  fi
)
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /tmp/macpowerlab-darwin-arm64 ./cmd/macpowerlab
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o /tmp/macpowerlab-darwin-amd64 ./cmd/macpowerlab
rm -f /tmp/macpowerlab-darwin-arm64 /tmp/macpowerlab-darwin-amd64
if command -v swiftc >/dev/null 2>&1; then swiftc -frontend -parse swiftui/Sources/MacPowerLabApp/*.swift; fi
echo "All validation passed."
