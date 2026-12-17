BINARY_NAME := cephdecl
BUILD_DIR   := bin
DIST_DIR    := dist

# --- Version metadata -------------------------------------------------------
# Derive defaults from git when inside a checkout; fall back gracefully otherwise so the
# build works from an unpacked source tarball (no .git). Override any of these on the CLI,
# e.g. `make build VERSION=0.2.0`.
GIT_IN_TREE := $(shell git rev-parse --is-inside-work-tree 2>/dev/null)

ifeq ($(GIT_IN_TREE),true)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null)
else
VERSION ?= 0.1.0
COMMIT  ?= unknown
endif

# Guard against empty results (e.g. a fresh git repo with no commits).
ifeq ($(strip $(VERSION)),)
VERSION := 0.1.0
endif
ifeq ($(strip $(COMMIT)),)
COMMIT := unknown
endif

BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# RPM Version must not contain '-'. Mirror of normalizeRPMVersion() in version.go:
# strip a leading 'v', turn the first '-' into '~' (pre-release), the rest into '.'.
RPM_VERSION := $(shell printf '%s' '$(VERSION)' | sed -e 's/^v//' -e 's/-/~/' -e 's/-/./g')
RPM_RELEASE ?= 1

LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)

# --- Packaging layout -------------------------------------------------------
STAGE_NAME   := $(BINARY_NAME)-$(RPM_VERSION)
STAGE_DIR    := $(DIST_DIR)/$(STAGE_NAME)
TARBALL      := $(DIST_DIR)/$(STAGE_NAME).tar.gz
RPMBUILD_DIR := $(DIST_DIR)/rpmbuild
SPEC_SRC     := packaging/$(BINARY_NAME).spec
SPEC_OUT     := $(RPMBUILD_DIR)/SPECS/$(BINARY_NAME).spec

.PHONY: build test test-race cover vet test-e2e clean dist srpm rpm rpmprep

build:
	CGO_ENABLED=1 go build -trimpath \
		-ldflags "$(LDFLAGS)" \
		-o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/$(BINARY_NAME)

test:
	CGO_ENABLED=1 go test -v ./...

# vet: static analysis across all packages (CGO on for the librados-linked packages).
vet:
	CGO_ENABLED=1 go vet ./...

# test-race: run the concurrency-sensitive packages under the race detector.
test-race:
	CGO_ENABLED=1 go test -race ./internal/runstate ./internal/ui ./internal/clients ./cmd/$(BINARY_NAME)

# cover: run the full suite and report total statement coverage.
cover:
	CGO_ENABLED=1 go test -cover ./...

# test-e2e: run the destructive end-to-end suite against a throwaway SSH-accessible VM. Gated by the
# `e2e` build tag so it never runs under `make test`. Requires E2E_HOST and E2E_ALLOW_DESTRUCTIVE=1
# (see test/e2e/README.md). Build the binary first with `make build`.
test-e2e:
	CGO_ENABLED=1 go test -tags=e2e -v -count=1 -timeout=20m ./test/e2e/...

clean:
	rm -rf $(BUILD_DIR) $(DIST_DIR)

# dist: stage a clean copy of the source tree, vendor dependencies inside the staged copy
# (so the working tree stays clean), and produce a reproducible tarball.
dist:
	rm -rf $(STAGE_DIR) $(TARBALL)
	mkdir -p $(STAGE_DIR)
	tar \
		--exclude='./.git' \
		--exclude='./$(DIST_DIR)' \
		--exclude='./$(BUILD_DIR)' \
		--exclude='./vendor' \
		-cf - . | tar -C $(STAGE_DIR) -xf -
	cd $(STAGE_DIR) && CGO_ENABLED=1 GOFLAGS= go mod vendor
	tar -C $(DIST_DIR) -czf $(TARBALL) $(STAGE_NAME)
	@echo "Wrote $(TARBALL)"

# rpmprep: lay out a private rpmbuild tree and render the spec with matching Version/Release.
rpmprep: dist
	mkdir -p $(RPMBUILD_DIR)/BUILD $(RPMBUILD_DIR)/RPMS $(RPMBUILD_DIR)/SOURCES \
		$(RPMBUILD_DIR)/SPECS $(RPMBUILD_DIR)/SRPMS
	cp $(TARBALL) $(RPMBUILD_DIR)/SOURCES/
	sed \
		-e 's/^Version:.*/Version:        $(RPM_VERSION)/' \
		-e 's/^Release:.*/Release:        $(RPM_RELEASE)%{?dist}/' \
		$(SPEC_SRC) > $(SPEC_OUT)

# srpm: build a source RPM from the vendored tarball.
srpm: rpmprep
	rpmbuild -bs \
		--define "_topdir $(CURDIR)/$(RPMBUILD_DIR)" \
		$(SPEC_OUT)

# rpm: build a binary RPM locally, strictly offline from the vendored tarball.
rpm: rpmprep
	rpmbuild -bb \
		--define "_topdir $(CURDIR)/$(RPMBUILD_DIR)" \
		$(SPEC_OUT)
