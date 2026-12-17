.PHONY: run build test test-integration bench lint fmt vuln check

# Link-time version stamp read by `kode --version` (see cmd/kode/version.go).
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS = -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

run:
	go run ./cmd/kode

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kode ./cmd/kode

test:
	go test -race ./...

test-integration:
	go test -race -tags=integration ./...

bench:
	go test -bench=. -benchmem -run=^$$ ./internal/codeindex ./internal/agent

# The second pass lints the _linux.go files (Landlock, terminal, orphan
# reaping) from any host. `GOOS=linux go tool golangci-lint` would build the
# linter itself for Linux, so the host binary path is resolved first.
lint:
	go tool golangci-lint run --build-tags=integration
	GOOS=linux $$(go tool -n golangci-lint) run --build-tags=integration

fmt:
	go tool golangci-lint fmt

vuln:
	go tool govulncheck ./...

# Definition of done for every change.
check: fmt lint test vuln
