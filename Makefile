.PHONY: run build test test-integration bench lint fmt vuln packages deadcode binary-budget ratchet touched-coverage check-gates check

# Link-time version stamp read by `kode --version` (see cmd/kode/version.go).
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS = -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

run:
	go run ./cmd/kode

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kode ./cmd/kode

# A test binary can end itself with status 0 before a single test runs, and go
# test then reports ok. The repository gates are therefore counted from go
# test's own JSON event stream in the same pass, outside the test binary.
TEST_TAGS :=
test-integration: TEST_TAGS = -tags=integration
test test-integration:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	pkg="$$(go list -m)/cmd/kode"; \
	rc=0; go test -race $(TEST_TAGS) -timeout 25m -json ./... > "$$tmp/events.json" || rc=$$?; \
	awk -v pkg="$$pkg" -v rc="$$rc" ' \
		function field(line, key,    i, s) { \
			i = index(line, "\"" key "\":\""); if (!i) return ""; \
			s = substr(line, i + length(key) + 4); \
			i = index(s, "\""); return i ? substr(s, 1, i - 1) : "" \
		} \
		function unescape(line,    i, s) { \
			i = index(line, "\"Output\":\""); if (!i) return ""; \
			s = substr(line, i + 10); sub(/"\}$$/, "", s); \
			gsub(/\\n/, "\n", s); gsub(/\\t/, "\t", s); gsub(/\\r/, "\r", s); \
			gsub(/\\"/, "\"", s); gsub(/\\\\/, "\\", s); return s \
		} \
		FNR == NR { \
			act = field($$0, "Action"); p = field($$0, "Package"); t = field($$0, "Test"); \
			if (act == "fail") { if (t != "") failt[p "\034" t] = 1; else failp[p] = 1 } \
			if (act == "pass" && p == pkg && !index($$0, "\"Output\":")) { \
				if (t == "TestArchitectureGatesOnRepository") arch = 1; \
				if (t == "TestQualityGatesOnRepository") qual = 1; \
			} \
			next \
		} \
		{ \
			act = field($$0, "Action"); p = field($$0, "Package"); t = field($$0, "Test"); \
			if (act == "build-output") { printf "%s", unescape($$0); next } \
			if (act != "output") next; \
			if (t == "") { s = unescape($$0); if (s != "PASS\n") printf "%s", s } \
			else if (failt[p "\034" t] || (rc != 0 && failp[p])) printf "%s", unescape($$0); \
		} \
		END { if (rc == 0 && !(arch && qual)) exit 2 } \
	' "$$tmp/events.json" "$$tmp/events.json" || { \
		if [ "$$rc" != 0 ]; then exit "$$rc"; fi; \
		echo "$@: the two repository gates did not both run and pass"; exit 1; \
	}; \
	[ "$$rc" = 0 ] || exit "$$rc"

bench:
	go test -bench=. -benchmem -run=^$$ ./internal/codeindex ./internal/agent

# The second pass lints the _linux.go files (Landlock, terminal, orphan
# reaping) from non-Linux hosts; on Linux the host pass already covers them.
# The third lints what only a macOS build without cgo compiles. Each pass runs
# in parallel with its own cache subdir so builds never thrash one another.
# `GOOS=linux go tool golangci-lint` would build the linter itself for Linux,
# so the host binary path is resolved first. The config is named: golangci-lint
# would take a .golangci.json, .toml or .yaml over the .yml the ratchet compares.
lint:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	cache=$${GOLANGCI_LINT_CACHE:-$$(go env GOCACHE)/glc}; \
	pids=""; \
	GOLANGCI_LINT_CACHE="$$cache/host" go tool golangci-lint run --config .golangci.yml --allow-parallel-runners --build-tags=integration > "$$tmp/host.out" 2>&1 & pids="$$pids $$!"; \
	if [ "$$(go env GOOS)" != "linux" ]; then \
		GOOS=linux GOLANGCI_LINT_CACHE="$$cache/linux" $$(go tool -n golangci-lint) run --config .golangci.yml --allow-parallel-runners --build-tags=integration > "$$tmp/linux.out" 2>&1 & pids="$$pids $$!"; \
	fi; \
	GOOS=darwin CGO_ENABLED=0 GOLANGCI_LINT_CACHE="$$cache/darwin0" $$(go tool -n golangci-lint) run --config .golangci.yml --allow-parallel-runners --build-tags=integration > "$$tmp/darwin0.out" 2>&1 & pids="$$pids $$!"; \
	fail=0; for p in $$pids; do wait "$$p" || fail=1; done; \
	for f in "$$tmp/host.out" "$$tmp/linux.out" "$$tmp/darwin0.out"; do if [ -s "$$f" ]; then cat "$$f"; fi; done; \
	exit $$fail

fmt:
	go tool golangci-lint fmt --config .golangci.yml

vuln:
	go tool govulncheck ./...

# lint, deadcode, test and vuln check what ./... matches. Anything of this
# module that is built but not matched (testdata, an underscore or hidden
# directory, a go.mod ignore, a replaced module, vendor) would ship unchecked.
# The command is named too: ignored in go.mod, nothing matched would build it.
# go list writes to files, so that a failing go list fails the target.
packages:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	gomod=$$(go env GOMOD); root=$$(dirname "$$gomod"); \
	pids=""; \
	for os in darwin linux; do for cgo in 0 1; do \
		( set -e; tag="$$os$$cgo"; \
			GOOS=$$os CGO_ENABLED=$$cgo go list -tags integration -f '{{.Dir}}' ./... > "$$tmp/listed.$$tag"; \
			GOOS=$$os CGO_ENABLED=$$cgo go list -tags integration -deps -test -f '{{if not .Standard}}{{.Dir}}{{end}}' \
				./... $$([ ! -d cmd/kode ] || echo ./cmd/kode) > "$$tmp/built.$$tag"; \
			sort -u "$$tmp/listed.$$tag" > "$$tmp/matched.$$tag"; \
			awk -v root="$$root" '$$0 == root || index($$0, root "/") == 1' "$$tmp/built.$$tag" | sort -u > "$$tmp/own.$$tag"; \
			comm -13 "$$tmp/matched.$$tag" "$$tmp/own.$$tag" > "$$tmp/unchecked.$$tag"; \
		) & pids="$$pids $$!"; \
	done; done; \
	fail=0; for p in $$pids; do wait "$$p" || fail=1; done; \
	[ "$$fail" = 0 ] || exit 1; \
	cat "$$tmp"/unchecked.* > "$$tmp/unchecked"; \
	if [ -s "$$tmp/unchecked" ]; then echo "built, but not matched by ./..., so nothing lints or tests it:"; sort -u "$$tmp/unchecked"; exit 1; fi

# A function is dead when every build that compiles its file finds no command
# reaching it. The builds are darwin and linux without cgo, so any host gets the
# same answer for them, and the host with cgo, which release builds use; cgo for
# another platform needs its C compiler, so CI covers each host. The result must
# match the baseline exactly: a new dead function fails, and so does a paid
# entry left behind. As with lint, the deadcode binary path is resolved for the
# host first. Output goes through files, so that a failing command fails the
# target.
DEADCODE_BASELINE = cmd/kode/testdata/deadcode_baseline.txt
deadcode:
	@set -e; dc=$$(go tool -n deadcode); tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	root=$$(dirname "$$(go env GOMOD)"); builds="darwin/0 linux/0 $$(go env GOHOSTOS)/1"; \
	pids=""; \
	for b in $$builds; do \
		( set -e; n=$${b%/*}$${b#*/}; \
			GOOS=$${b%/*} CGO_ENABLED=$${b#*/} $$dc -tags integration ./... > "$$tmp/$$n.out"; \
			sed -E 's#^(.*):[0-9]+:[0-9]+: unreachable func: (.*)$$#\1 \2#' "$$tmp/$$n.out" > "$$tmp/$$n.dead"; \
			GOOS=$${b%/*} CGO_ENABLED=$${b#*/} go list -tags integration \
				-f '{{range .GoFiles}}{{$$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .CgoFiles}}{{$$.Dir}}/{{.}}{{"\n"}}{{end}}' ./... > "$$tmp/$$n.rawfiles"; \
			sed "s#^$$root/##" "$$tmp/$$n.rawfiles" > "$$tmp/$$n.files"; \
		) & pids="$$pids $$!"; \
	done; \
	fail=0; for p in $$pids; do wait "$$p" || fail=1; done; \
	[ "$$fail" = 0 ] || exit 1; \
	sort -u "$$tmp"/*.dead > "$$tmp/listed"; : > "$$tmp/alive"; \
	for b in $$builds; do n=$${b%/*}$${b#*/}; \
		awk 'FILENAME == ARGV[1] {built[$$0]; next} FILENAME == ARGV[2] {dead[$$0]; next} ($$1 in built) && !($$0 in dead)' \
			"$$tmp/$$n.files" "$$tmp/$$n.dead" "$$tmp/listed" >> "$$tmp/alive"; \
	done; \
	sort -u "$$tmp/alive" | comm -23 "$$tmp/listed" - | sed -E 's#/[^/ ]+\.go # #' | sort -u > "$$tmp/dead"; \
	bad=$$(awk '!/^#/ && NF && ($$1 != "debt" && $$1 != "allow" || NF < 5 || $$4 !~ /^[0-9]{4}-[0-9]{2}-[0-9]{2}$$/)' $(DEADCODE_BASELINE)); \
	if [ -n "$$bad" ]; then echo "$(DEADCODE_BASELINE): each entry is: debt|allow package function review_by reason"; echo "$$bad"; exit 1; fi; \
	awk '!/^#/ && NF {print $$2, $$3}' $(DEADCODE_BASELINE) | sort -u > "$$tmp/base"; \
	new=$$(comm -23 "$$tmp/dead" "$$tmp/base"); paid=$$(comm -13 "$$tmp/dead" "$$tmp/base"); \
	if [ -n "$$new" ]; then echo "dead code (unreachable in every build that compiles it; test-only callers do not count):"; echo "$$new"; fi; \
	if [ -n "$$paid" ]; then echo "no longer dead, remove from $(DEADCODE_BASELINE):"; echo "$$paid"; fi; \
	[ -z "$$new" ] && [ -z "$$paid" ]

# The stripped binary, built the way a release is, must stay within its
# platform's budget in cmd/kode/testdata/resource_budgets.json. The check runs
# from the cmd/kode test binary, which holds the budget logic and its tests.
binary-budget:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	go build -trimpath -ldflags "-s -w" -o "$$tmp/kode" ./cmd/kode; \
	go test -c -o "$$tmp/kode.test" ./cmd/kode; \
	"$$tmp/kode.test" binary-budget cmd/kode/testdata/resource_budgets.json "$$tmp/kode"

# The debt lists, the budgets and the linter config, compared with the merge
# base: a change may tighten them but not loosen them. CI passes BASE and must
# find it behind HEAD; a copy without the base branch (a source archive) only
# says so. Locally a base at HEAD still judges the uncommitted changes. The run
# must give its verdict: an exit status of 0 alone says nothing was judged.
BASE ?= origin/main
ratchet:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	if ! base=$$(git merge-base $(BASE) HEAD 2>/dev/null); then \
		echo "ratchet: no merge base with $(BASE), nothing to compare with"; [ -z "$$CI" ]; exit; \
	fi; \
	if [ -n "$$CI" ] && [ "$$base" = "$$(git rev-parse HEAD)" ]; then \
		echo "ratchet: $(BASE) is HEAD itself, nothing to compare with"; exit 1; \
	fi; \
	mkdir "$$tmp/base"; git archive "$$base" | tar -x -C "$$tmp/base"; \
	go test -c -o "$$tmp/kode.test" ./cmd/kode; \
	if ! "$$tmp/kode.test" ratchet "$$tmp/base" > "$$tmp/said"; then cat "$$tmp/said"; exit 1; fi; \
	cat "$$tmp/said"; \
	grep -q '^ratchet: .*, nothing loosened$$' "$$tmp/said" || { echo "ratchet: the run gave no verdict"; exit 1; }

# Warns, without failing, about every hunk changed since COVER_BASE that no
# test executes. Coverage spans packages (-coverpkg) so a cmd/kode test that
# drives internal code counts; -race already ran in make test, which is also
# the gate for test failures: a test that fails only under coverage
# instrumentation (wall-clock budgets) is reported as a warning here.
COVER_BASE ?= $(BASE)
touched-coverage:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	if ! go test -count=1 -coverpkg=./... -coverprofile="$$tmp/cover.out" ./... > "$$tmp/test.log" 2>&1; then \
		echo "::warning title=Coverage run had failures::make test is the gate for failures; these also failed in the coverage run, which slows wall-clock tests:"; \
		grep -E -- '--- FAIL|^FAIL' "$$tmp/test.log" || true; \
	fi; \
	[ -s "$$tmp/cover.out" ] || { echo "::warning title=No coverage profile::touched coverage was not computed"; exit 0; }; \
	git diff -U0 --no-color $$(git merge-base $(COVER_BASE) HEAD) -- '*.go' ':(exclude)*_test.go' > "$$tmp/diff"; \
	go test -c -o "$$tmp/kode.test" ./cmd/kode; \
	"$$tmp/kode.test" touched-coverage "$$tmp/diff" "$$tmp/cover.out"

# Static and binary gates plus a compile check of the non-integration build,
# for CI where test-integration runs every unit and integration test in a
# parallel job. Local definition of done stays `make check`.
check-gates: fmt lint packages deadcode binary-budget ratchet vuln
	go test -run=^$$ ./...

# Definition of done for every change.
check: fmt lint packages deadcode binary-budget ratchet test vuln
