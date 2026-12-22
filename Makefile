# artex-mcp build targets. `make` runs lint, vet, test and build.

GO        ?= go
IMAGE     ?= artex-mcp:local
VERSION   ?= dev

.PHONY: all build test test-integration vet lint image clean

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

vet:
	$(GO) vet ./...

# gofmt check: fails and lists the files that need formatting.
lint:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

clean:
	rm -rf bin
