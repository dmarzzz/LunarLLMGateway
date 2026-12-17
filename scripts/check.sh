#!/usr/bin/env bash
# check: gofmt, go vet and go test -race for the Go module. Run on orbital-one:
#   scripts/ob 'bash scripts/check.sh'
set -euo pipefail
cd "$(dirname "$0")/.."
unformatted="$(gofmt -l cmd internal)"
if [ -n "$unformatted" ]; then
  echo "gofmt needed on:" >&2
  echo "$unformatted" >&2
  exit 1
fi
go vet ./...
go test -race ./...
