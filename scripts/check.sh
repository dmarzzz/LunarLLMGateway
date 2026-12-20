#!/usr/bin/env bash
# Formatting, vet and race tests for the Go module.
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
