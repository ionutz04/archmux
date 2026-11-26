# archmox developer Makefile (owned by WP-core; `pkg` targets by WP-pkg)
GO        ?= go
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS   := -X archmox.dev/archmox/internal/version.Version=$(VERSION) -X archmox.dev/archmox/internal/version.Commit=$(COMMIT)
GOTAGS    ?=

.PHONY: all build web test test-race test-integration test-root vet fmt fmt-check check lint routes route-drift run-dev run-proxy-dev web-check web-check-if-installed pkg pkg-test install-dev ansible-test spdx spdx-check clean openapi-check

all: build

build:
	$(GO) build -tags '$(GOTAGS)' -ldflags '$(LDFLAGS)' -o bin/archmoxd ./cmd/archmoxd
	$(GO) build -ldflags '$(LDFLAGS)' -o bin/archmox ./cmd/archmox

web:
	cd web && npm ci && npm run build

test:
	$(GO) test ./...

test-integration:
	ARCHMOX_IT=1 $(GO) test -tags integration ./...

test-root:
	sudo -E ARCHMOX_IT=1 $(GO) test -tags 'integration root pam' ./...

test-race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

# What every commit must pass (docs/WORKPLAN.md §1.2), plus gofmt.
check: fmt-check vet test web-check-if-installed
	$(GO) build ./...

# Web UI checks (~25 s): generated API types up to date, typecheck, lint,
# unit/component tests. Needs web/node_modules (`cd web && npm ci`).
web-check:
	cd web && npm run --silent check:api && npm run typecheck && npm run lint && npm test

# `make check` runs web-check only where the npm dependencies are
# installed, so Go-only worktrees keep a working `make check`.
web-check-if-installed:
	@if [ -d web/node_modules ]; then $(MAKE) --no-print-directory web-check; \
	else echo "web-check skipped: web/node_modules missing (cd web && npm ci)"; fi

fmt-check:
	@test -z "$$(gofmt -l cmd internal web/embed.go)" || { echo "gofmt needed:"; gofmt -l cmd internal web/embed.go; exit 1; }

fmt:
	gofmt -s -w cmd internal web/embed.go

routes: build
	./bin/archmoxd routes

# Routes implemented but missing from api/openapi.yaml are errors.
route-drift:
	scripts/route-drift.sh --quiet

openapi-check:
	python3 -c "import yaml; yaml.safe_load(open('api/openapi.yaml'))" && echo "openapi.yaml parses"

run-dev: build
	sudo ./bin/archmoxd daemon --config dev/dev.yaml

run-proxy-dev: build
	./bin/archmoxd proxy --config dev/dev.yaml

pkg:
	cd packaging && makepkg -f

# Offline tests of packaging/libexec (archmox-serve, qemu-check).
pkg-test:
	packaging/test/test.sh

# Build AND install the local package (needs root; never run by agents).
install-dev:
	cd packaging && makepkg -fsi

# Ansible collection tests in a container (unit, yamllint, syntax, ansible-test sanity).
ansible-test:
	ansible/test.sh

# SPDX headers (AGPL-3.0-or-later) on all source files.
spdx:
	packaging/spdx.sh

spdx-check:
	packaging/spdx.sh --check

clean:
	rm -rf bin packaging/src packaging/pkg packaging/*.pkg.tar.*
