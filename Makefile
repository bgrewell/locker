# Pull versioning info from git (or set defaults if desired).
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_DATE  ?= $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "0000000")
BRANCH      ?= $(shell git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "unknown")

GO          ?= go
CC          ?= cc
DIST_DIR    ?= build/dist
TOOLS_DIR   := $(CURDIR)/bin/tools

# Plugin versions that produced the checked-in api/go/*.pb.go files. Bump
# them deliberately and regenerate with `make proto`.
PROTOC_GEN_GO_VERSION      := v1.36.5
PROTOC_GEN_GO_GRPC_VERSION := v1.5.1
GOLANGCI_LINT_VERSION      := v2.14.0

LDFLAGS := -X 'main.version=$(VERSION)' \
           -X 'main.builddate=$(BUILD_DATE)' \
           -X 'main.commit=$(COMMIT)' \
           -X 'main.branch=$(BRANCH)'

.PHONY: all locker lockerd pam_locker install_deps proto install_protoc \
        test test-scripts cover lint lint-scripts dist clean install_dart test-e2e

## all: build the CLI, the daemon and the PAM module. No network, no sudo.
all: locker lockerd pam_locker

locker:
	CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o bin/locker ./cmd/locker

lockerd:
	CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o bin/lockerd ./cmd/lockerd

pam_locker: install_deps
	CGO_ENABLED=1 $(GO) build -buildmode=c-shared -ldflags "$(LDFLAGS)" -o bin/pam_locker.so ./cmd/module

## install_deps: check that the libpam headers are present (installs nothing).
install_deps:
	@printf '#include <security/pam_appl.h>\n#include <security/pam_modules.h>\n' | \
		$(CC) -E -x c - >/dev/null 2>&1 || { \
		echo "error: the libpam development headers were not found (or no C compiler is installed)." >&2; \
		echo "Install them, then run make again:" >&2; \
		echo "  Debian/Ubuntu: sudo apt-get install -y gcc libpam0g-dev" >&2; \
		echo "  Fedora/RHEL:   sudo dnf install -y gcc pam-devel" >&2; \
		exit 1; }

## proto: regenerate api/go from api/locker.proto with the pinned plugins.
proto: install_protoc
	@command -v protoc >/dev/null 2>&1 || { \
		echo "error: protoc is not installed (Debian/Ubuntu: sudo apt-get install -y protobuf-compiler)" >&2; \
		exit 1; }
	PATH="$(TOOLS_DIR):$$PATH" protoc --proto_path=api/. \
		--go_out=paths=source_relative:api/go/ \
		--go-grpc_out=paths=source_relative:api/go/ locker.proto

install_protoc:
	GOBIN="$(TOOLS_DIR)" $(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOBIN="$(TOOLS_DIR)" $(GO) install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

## test: run the unit tests (including the install/uninstall script tests).
test:
	$(GO) test -race ./...

## cover: run the unit tests with coverage. Prints each package's coverage and
## the total, and writes build/coverage.out and build/coverage.html.
cover:
	mkdir -p build
	$(GO) test -race -covermode=atomic -coverprofile=build/coverage.out ./...
	$(GO) tool cover -func=build/coverage.out | tail -n 1
	$(GO) tool cover -html=build/coverage.out -o build/coverage.html
	@echo "Coverage report: build/coverage.html"

## test-scripts: run only the install.sh/uninstall.sh tests.
test-scripts:
	$(GO) test -race -count=1 ./scripts/...

## lint: run golangci-lint and, when available, shellcheck.
lint: lint-scripts
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

lint-scripts:
	@if command -v shellcheck >/dev/null 2>&1; then \
		shellcheck scripts/install.sh scripts/uninstall.sh scripts/check-glibc.sh; \
	else \
		echo "shellcheck not installed; skipping the shell script lint" >&2; \
	fi

## dist: stage a local install tree for `scripts/install.sh --from-dir $(DIST_DIR)`.
## The PAM module is built against this system's glibc, so it only loads on
## systems with the same or a newer glibc. Release builds use an older floor
## (see .github/workflows/goreleaser.yml).
dist: all
	rm -rf $(DIST_DIR)
	mkdir -p $(DIST_DIR)/service $(DIST_DIR)/config $(DIST_DIR)/scripts
	install -m 0755 bin/locker bin/lockerd $(DIST_DIR)/
	install -m 0644 bin/pam_locker.so $(DIST_DIR)/
	install -m 0644 service/lockerd.service $(DIST_DIR)/service/
	install -m 0644 config/config.yaml $(DIST_DIR)/config/
	install -m 0755 scripts/install.sh scripts/uninstall.sh $(DIST_DIR)/scripts/
	install -m 0644 LICENSE README.md $(DIST_DIR)/
	@echo "Staged $(DIST_DIR). Install with: sudo $(DIST_DIR)/scripts/install.sh --from-dir $(DIST_DIR)"
	@echo "Note: pam_locker.so was built against this system's glibc ($$(ldd --version 2>/dev/null | head -n 1 | awk '{ print $$NF }'));"
	@echo "      it will not load on systems with an older glibc."

clean:
	rm -rf bin/ build/

## install_dart: install the 'dart' test tool for running E2E tests.
install_dart:
	@echo "Installing dart test tool..."
	$(GO) install github.com/bgrewell/dart/cmd/dart@latest

## test-e2e: run end-to-end tests using dart.
test-e2e: install_dart
	@echo "Running end-to-end tests..."
	dart -c testing/locker-e2e.yaml
