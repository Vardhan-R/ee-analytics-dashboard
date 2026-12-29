#!/usr/bin/env sh
# Build bin/scraper on a host without `make` or Go module proxy access (the analytics VM).
#
#   scripts/server/build.sh                 # uses `go` from PATH, else /opt/ee-analytics/tools/go/bin/go
#
# Offline and reproducible: dependencies come from the committed vendor/ directory (GOFLAGS=-mod=vendor,
# GOPROXY=off), the toolchain is the local one (GOTOOLCHAIN=local). The previous binary is kept as
# bin/scraper.previous; the new one replaces it only after a successful build.
#
# The binary never chooses its database itself: it uses storage.database_url from the configuration, or
# ENGINEERING_EXCELLENCE_DATABASE_URL when set. On the VM the wrapper /opt/ee-analytics/ee sets both
# (--config /opt/ee-analytics/config.yaml, environment from /opt/ee-analytics/ee.env), so the server always
# works with its own database.
set -eu
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
GO="$(command -v go || true)"
[ -n "$GO" ] || GO=/opt/ee-analytics/tools/go/bin/go
[ -x "$GO" ] || { echo "error: no Go toolchain (PATH or /opt/ee-analytics/tools/go)" >&2; exit 1; }
VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
mkdir -p bin
GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local CGO_ENABLED=0 \
  "$GO" build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o bin/scraper.new ./cmd/scraper
[ -f bin/scraper ] && cp -p bin/scraper bin/scraper.previous
mv bin/scraper.new bin/scraper
./bin/scraper version
