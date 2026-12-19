.PHONY: run build test test-integration bench lint fmt vuln deadcode check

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

# A function is dead when no command reaches it on any platform: deadcode runs
# for darwin and linux (cgo off, so any host gets the same answer) and only
# functions unreachable on both count. The result must match the baseline
# exactly: a new dead function fails, and so does a paid entry left behind.
# As with lint, the deadcode binary path is resolved for the host first.
DEADCODE_BASELINE = cmd/kode/testdata/deadcode_baseline.txt
deadcode:
	@set -e; dc=$$(go tool -n deadcode); tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for os in darwin linux; do \
		GOOS=$$os CGO_ENABLED=0 $$dc -tags integration ./... \
			| sed -E 's#^(.*)/[^/]+\.go:[0-9]+:[0-9]+: unreachable func: (.*)$$#\1 \2#' | sort -u > "$$tmp/$$os"; \
	done; \
	comm -12 "$$tmp/darwin" "$$tmp/linux" > "$$tmp/dead"; \
	bad=$$(awk '!/^#/ && NF && ($$1 != "debt" && $$1 != "allow" || NF < 5 || $$4 !~ /^[0-9]{4}-[0-9]{2}-[0-9]{2}$$/)' $(DEADCODE_BASELINE)); \
	if [ -n "$$bad" ]; then echo "$(DEADCODE_BASELINE): each entry is: debt|allow package function review_by reason"; echo "$$bad"; exit 1; fi; \
	awk '!/^#/ && NF {print $$2, $$3}' $(DEADCODE_BASELINE) | sort -u > "$$tmp/base"; \
	new=$$(comm -23 "$$tmp/dead" "$$tmp/base"); paid=$$(comm -13 "$$tmp/dead" "$$tmp/base"); \
	if [ -n "$$new" ]; then echo "dead code (unreachable on every platform; test-only callers do not count):"; echo "$$new"; fi; \
	if [ -n "$$paid" ]; then echo "no longer dead, remove from $(DEADCODE_BASELINE):"; echo "$$paid"; fi; \
	[ -z "$$new" ] && [ -z "$$paid" ]

# Definition of done for every change.
check: fmt lint deadcode test vuln
