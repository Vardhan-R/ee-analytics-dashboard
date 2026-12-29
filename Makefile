# Engineering activity analytics — build and verification targets.
#
# Needs only Go, git and make. `test`, `race` and `check` also use a local PostgreSQL server for the
# database-backed tests (see README: "Build and test"). Nothing here contacts a corporate system.

GO      ?= go
BIN     := bin/scraper
PKG     := ./cmd/scraper
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
# `demo` needs a readable configuration file; the sample is enough (no credentials are used).
CONFIG  ?= $(if $(wildcard config.yaml),config.yaml,config.example.yaml)

.PHONY: build fmt-check vet test race check ui-test demo clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) $(PKG)

fmt-check:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then \
		echo "gofmt: these files need formatting (run: gofmt -w <file>):"; \
		echo "$$out"; \
		exit 1; \
	fi; \
	echo "gofmt: ok"

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

check: fmt-check vet race build

# Browser check of the dashboard. Needs Node 24, Chrome and a running dashboard with demo data;
# point it at the server with EE_UI_BASE (see the header of scripts/ui-test.mjs).
ui-test:
	node scripts/ui-test.mjs

# Synthetic demo data in the separate "<database>_demo" database; prints the command to serve it.
demo: build
	./$(BIN) --config $(CONFIG) demo

clean:
	rm -rf bin coverage.out
