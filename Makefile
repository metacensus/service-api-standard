.PHONY: shared build run test test-race test-adapter test-artifact test-integration api-check \
        fmt fmt-check vet tidy-check golangci lint check docker-build release-guard

.DEFAULT_GOAL := help

IMAGE     ?= metacensus/service-api-standard
IMAGE_TAG ?= dev

# Read out of go.mod so no copy can drift from what CI's setup-go uses.
GOTOOLCHAIN_PIN ?= $(shell awk '/^toolchain /{t=$$2} /^go /{if (g == "") g = "go" $$2} END{print (t != "" ? t : g)}' go.mod)
ifeq ($(GOTOOLCHAIN_PIN),)
$(error could not read the Go toolchain from go.mod; refusing to run unpinned)
endif
# A go.work above the checkout would lift the pins; ignore it.
export GOTOOLCHAIN := $(GOTOOLCHAIN_PIN)
export GOWORK := off

# Tools run at a pinned version rather than whatever is installed: a linter
# built with an older Go refuses a newer module, and CI must agree with a laptop.
GOLANGCI_VERSION := v2.14.0
GOLANGCI_BIN     := $(CURDIR)/bin/golangci-lint-$(GOLANGCI_VERSION)-$(GOTOOLCHAIN_PIN)/golangci-lint

# help, hooks, latest and release come from metacensus/skills' make/release.mk
# at this commit; make fetches it into the gitignored .shared/ when it is missing.
SHARED_REF    := 503d3aed962cb244d76d8220ffbd564d5bac2fb7
SHARED        := .shared/$(SHARED_REF)
FIRST_VERSION := 1.0.0
-include $(SHARED)/release.mk

## shared — fetch the shared make fragment at SHARED_REF
shared: $(SHARED)/release.mk

$(SHARED)/release.mk:
	mkdir -p $(@D) && curl -fsSL https://raw.githubusercontent.com/metacensus/skills/$(SHARED_REF)/make/release.mk -o $@.tmp && mv $@.tmp $@

## build — compile the service to ./bin/service
build:
	go build -trimpath -o bin/service ./cmd/service

## run — run the service (needs DATABASE_URL)
run:
	go run ./cmd/service

## test — unit tests
test:
	go test ./...

## test-race — unit tests under the race detector
test-race:
	go test -race -count=1 ./...

## test-adapter — the Postgres adapter suite against a container (needs Docker)
test-adapter:
	@# The first pass compiles every test binary in parallel and runs nothing; the second
	@# runs them at -p 1 so no two race to start testcontainers' Ryuk reaper.
	go test -tags=integration -race -count=1 -run '^$$' ./...
	go test -tags=integration -race -count=1 -p 1 -timeout 15m ./...

## test-artifact — the built image against Postgres (needs Docker; SERVICE_IMAGE skips the build)
test-artifact:
	@image='$(SERVICE_IMAGE)'; \
	if [ -z "$$image" ]; then \
		$(MAKE) --no-print-directory docker-build; \
		image='$(IMAGE):$(IMAGE_TAG)'; \
	fi; \
	SERVICE_IMAGE="$$image" go test -tags=artifact -count=1 -timeout 15m ./integration/...

## test-integration — the adapter suite, then the artifact suite
test-integration: test-adapter test-artifact

## api-check — what a library-api change can break here: build, unit tests, every storetest harness (needs Docker)
#
# Pull requests run it against library-api's main, with this module's library-api
# requirement replaced by it. Nothing that reflects only this service's own state
# (lint, format, vuln scan, images, artifact suite) runs.
api-check:
	go build ./...
	go test -count=1 ./...
	@# -p 1: no two test binaries race to start testcontainers' Ryuk reaper
	go test -tags=integration -count=1 -p 1 -timeout 15m -run '_Conformance$$' ./internal/postgres/ ./internal/objectstore/ ./internal/keyrequests/

## fmt — rewrite with gofmt
fmt:
	gofmt -w .

## fmt-check — fail if gofmt would rewrite anything
fmt-check:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt would rewrite:"; echo "$$unformatted"; exit 1; \
	fi

## vet — go vet, integration- and artifact-tagged code included
vet:
	go vet -tags=integration,artifact ./...

## tidy-check — fail if go mod tidy would change go.mod or go.sum
tidy-check:
	go mod tidy -diff

## golangci — golangci-lint, from .golangci.yml
golangci:
	@[ -x '$(GOLANGCI_BIN)' ] || GOBIN='$(dir $(GOLANGCI_BIN))' go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	'$(GOLANGCI_BIN)' run ./...

## lint — formatting, vet, module freshness and golangci-lint
lint: fmt-check vet tidy-check golangci

## check — lint, race tests and both integration suites
check: shared lint test-race test-integration

## docker-build — build the image for this machine's arch
docker-build:
	docker build -t $(IMAGE):$(IMAGE_TAG) .

## release-guard — refuse a release while go.mod requires an unreleased metacensus/library-api
release-guard:
	@set -e; \
	API=$$(GOWORK=off go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}} {{.Version}}{{end}}' github.com/metacensus/library-api); \
	if printf '%s' "$$API" | grep -Eq '[0-9]{14}-[0-9a-f]{12}|=>'; then \
		echo "Error: go.mod requires github.com/metacensus/library-api $$API, not a release; refusing to tag"; \
		exit 1; \
	fi
