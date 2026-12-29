#!/usr/bin/env bash
# Regenerates the go:doc blocks of every Markdown page below the given paths (default: the current directory).
# Builds the generator with the toolchain its go.mod names, so a local run and CI write the same bytes.
set -euo pipefail

src=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT

# Set, not emptied: an empty value falls back to `go env -w`, and the build must not follow the caller's target.
GOOS=$(go env GOHOSTOS) GOARCH=$(go env GOHOSTARCH) CGO_ENABLED=0 GOFLAGS=-trimpath GOWORK=off \
  GOTOOLCHAIN=$(sed -n 's/^toolchain //p' "$src/go.mod") \
  go build -C "$src" -o "$bin/genapidocs" .
"$bin/genapidocs" "$@"
