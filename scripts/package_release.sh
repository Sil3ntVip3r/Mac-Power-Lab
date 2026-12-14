#!/bin/zsh
set -euo pipefail
source "${0:A:h}/lib.sh"
./scripts/run_tests.sh
./scripts/build_go.sh
go run ./cmd/releasepack archive --root "$ROOT" --output "$ROOT/dist"
