# artex-mcp build targets. `make` runs lint, vet, test and build.

GO        ?= go
IMAGE     ?= artex-mcp:local
LAB_IMAGE ?= artex-mcp-labupstream:local
VERSION   ?= dev

ARTEX_SRC ?= $(HOME)/artexv2
E2E_RUN   ?= .

.PHONY: all build test test-integration vet lint image image-labupstream clean e2e headercheck compat

all: lint vet test build

# Static binary in bin/ (no cgo, reproducible paths).
build:
	CGO_ENABLED=0 $(GO) build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=$(VERSION)" -o bin/artex-mcp ./cmd/artex-mcp

test:
	$(GO) test -race ./...

# Needs ARTEX_MCP_TEST_PG_DSN: an admin DSN for a scratch database with
# ARTEX's schema (see internal/artexdb/integration_test.go). One package at a
# time: the packages share the read-only role.
test-integration:
	$(GO) test -race -p 1 -count=1 -tags integration ./internal/artexdb/ ./internal/setup/

# End-to-end suite E1–E9 and more against artex-lab (test/e2e): needs the
# lab up with artex-mcp set up and both agents' tokens in lab/.env
# (lab/README.md). E2E_RUN selects tests, e.g. E2E_RUN=TestE1.
e2e:
	$(GO) test -tags e2e -count=1 -v -timeout 60m -run '$(E2E_RUN)' ./test/e2e/

# Phase 0 header check: (a) in process, ARTEX's own provider (the checkout
# at ARTEX_SRC, only read) against an httptest server (test/headercheck);
# (b) live, E1 in artex-lab: ARTEX's real session ids in the turn log and
# status.json.
headercheck:
	ARTEX_SRC='$(ARTEX_SRC)' GO='$(GO)' test/compat.sh headercheck

# ARTEX main and the Norma it pins, fetched into a temporary directory
# (ARTEX_SRC is only read): header check, N1–N13, then E1 in artex-lab rebuilt
# on ARTEX main. The lab's state is saved first and put back afterwards, with
# the lab rebuilt on ARTEX_SRC (test/compat.sh restore after an interruption).
compat:
	ARTEX_SRC='$(ARTEX_SRC)' GO='$(GO)' test/compat.sh

vet:
	$(GO) vet ./...
	$(GO) vet -tags e2e ./test/e2e/

# gofmt check: fails and lists the files that need formatting.
lint:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

image-labupstream:
	docker build --target labupstream -t $(LAB_IMAGE) .

clean:
	rm -rf bin
