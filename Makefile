.PHONY: help build run test test-race test-adapter test-artifact test-integration \
        fmt fmt-check vet tidy-check golangci lint check hooks docker-build \
        release latest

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

help:
	@awk -F' — ' '/^## /{ sub(/^## /, ""); printf "  make %-18s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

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
check: lint test-race test-integration

## hooks — opt in to the pre-commit hook; unset core.hooksPath to opt out
hooks:
	git config core.hooksPath scripts/hooks
	@echo "core.hooksPath set to scripts/hooks"

## docker-build — build the image for this machine's arch
docker-build:
	docker build -t $(IMAGE):$(IMAGE_TAG) .

VERSION ?=
TYPE    ?= patch

## release — refuse an unreleased metacensus/library-api, then tag and push the next version (TYPE=patch|minor|major, or VERSION=1.2.3)
release:
	@set -e; \
	VERSION=$$(./scripts/version.sh "$(VERSION)" "$(TYPE)"); \
	TAG="v$$VERSION"; \
	API=$$(GOWORK=off go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}} {{.Version}}{{end}}' github.com/metacensus/library-api); \
	if printf '%s' "$$API" | grep -Eq '[0-9]{14}-[0-9a-f]{12}|=>'; then \
		echo "Error: go.mod requires github.com/metacensus/library-api $$API, not a release; refusing to tag"; \
		exit 1; \
	fi; \
	MSG="Release $$VERSION"; \
	if git ls-remote --exit-code --tags origin "refs/tags/$$TAG" >/dev/null 2>&1; then \
		echo "Error: Tag $$TAG already exists on origin"; \
		exit 1; \
	fi; \
	git tag -a "$$TAG" -m "$$MSG" && \
	git push origin "$$TAG" && \
	echo "Released: $$TAG"

## latest — print the most recent version tag
latest:
	@bash -c '. scripts/version.sh && get_latest_version'
