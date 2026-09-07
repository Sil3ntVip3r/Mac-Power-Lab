#!/bin/zsh
set -euo pipefail
source "${0:A:h}/lib.sh"
require go
mkdir -p bin/linux-amd64 bin/darwin-arm64 bin/darwin-amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o bin/linux-amd64/macpowerlab ./cmd/macpowerlab
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o bin/darwin-arm64/macpowerlab ./cmd/macpowerlab
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o bin/darwin-amd64/macpowerlab ./cmd/macpowerlab

case "$(uname -s):$(uname -m)" in
  Darwin:arm64)
    cp bin/darwin-arm64/macpowerlab bin/macpowerlab
    ;;
  Darwin:x86_64)
    cp bin/darwin-amd64/macpowerlab bin/macpowerlab
    ;;
  Linux:x86_64|Linux:amd64)
    cp bin/linux-amd64/macpowerlab bin/macpowerlab
    ;;
  *)
    echo "No host-native macpowerlab binary was built for $(uname -s)/$(uname -m)." >&2
    rm -f bin/macpowerlab
    exit 1
    ;;
esac
echo "Go builds complete."
