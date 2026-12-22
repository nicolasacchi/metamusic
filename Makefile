SHELL := /usr/bin/env bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := check

LOOP   := scripts/loop
# BEGIN T1-I1 toolchain pin (D-T1-3d): the DSP goldens are bit-exact, and GOAMD64=v3 lets the compiler fuse a*b+c (FMA), which changes
# Log1p, Sin, Cos and Atan2. v1 is Go's default; it is set explicitly (and overrides the caller's environment) so a stray
# GOAMD64=v3 cannot reach any `go build`/`go test` started by make. CI and the Dockerfile pin it the same way.
export GOAMD64 := v1
# internal/dsp/... and internal/score/... are single-goroutine pure packages: the race detector has nothing to find there, so the fast loop
# runs them without -race (CI shards do the same, scripts/ci-go-test.sh). `make test`, `make race` and `make cover` keep -race everywhere.
# Recursive (=) so `go list` only runs for the recipes that expand it; internal/score exists only from T1b.
NORACE_RE := /internal/(dsp|score)(/|$$)
RACE_PKGS   = $(shell go list ./... | grep -Ev '$(NORACE_RE)')
NORACE_PKGS = $(shell go list ./... | grep -E '$(NORACE_RE)')
# END T1-I1 toolchain pin
GOLINT = $(or $(wildcard bin/golangci-lint),golangci-lint)
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)
# Go test scratch (t.TempDir) goes to tmpfs when available: the suites fsync heavily and a
# disk-backed TMPDIR adds ~10 s to `make check`. Override with TEST_TMPDIR=<dir>.
# Per-package `go test` timeout for the full-instrumentation targets (test, race, cover). Go's 10 min default is a
# hang detector, but internal/jobs (property + chaos suites) needs ~7.5 min of wall on an idle 8-core host because the
# transpiled SQLite stack under -race costs ~10x (schema parse per connection), and every package of `./...` runs at once,
# so a busy host pushes it past 10 min with nothing wrong. 30 min still catches a real hang.
TEST_TIMEOUT ?= 30m
TEST_TMPDIR ?= $(shell [ -d /dev/shm ] && [ -w /dev/shm ] && echo /dev/shm || echo $${TMPDIR:-/tmp})

.PHONY: build web openapi regen regen-selftest dsp test test-long perf race lint check _check e2e e2e-cover verify gate gate-full hooks tools dev docker metrics clean fixture-db cover seed routing worker contract canary worker-acestep contract-acestep

build:
	$(LOOP) build -- sh -c 'mkdir -p bin && CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/metamusic ./cmd/metamusic'

web:
	$(LOOP) web -- sh -c 'cd web && bun install --frozen-lockfile && bun run build'

openapi:
	$(LOOP) openapi -- sh -c 'go run ./cmd/metamusic openapi > openapi.json.tmp && mv openapi.json.tmp openapi.json && cd web && bun run gen:api'

# Every generated file in one idempotent pass (G1 C329.1): openapi.json, schema.d.ts, the role matrix and mcpgen goldens, the jobs DDL
# check. Run it after every rebase; never merge a generated file by hand. regen-selftest proves a second run changes nothing.
regen:
	$(LOOP) regen -- scripts/regen.sh

regen-selftest:
	$(LOOP) regen -- scripts/regen-selftest.sh

# BEGIN T1-I1 make dsp: the DSP and score packages alone, short tier, no -race (the inner loop for the T1 DSP lanes).
dsp:
	$(LOOP) dsp -- env TMPDIR=$(TEST_TMPDIR) go test -short $(NORACE_PKGS)
# END T1-I1 make dsp

# Local full suites, three tiers with no overlap (scripts/go-suite.sh): `test` = -race, everything but the long tier and the
# perf tests, then the perf tests in plain mode (their one mode: budgets are only real uninstrumented); `test-long` = -race,
# the acceptance package and the property/chaos/fault-sweep tests. CI runs all of them: the race shards cover test + test-long
# (perf skipped), the perf job runs `perf`. `make race` stays the one-command everything-under-race pass.
test:
	$(LOOP) test -- env TMPDIR=$(TEST_TMPDIR) scripts/go-suite.sh test

test-long:
	$(LOOP) test-long -- env TMPDIR=$(TEST_TMPDIR) scripts/go-suite.sh test-long

perf:
	$(LOOP) perf -- env TMPDIR=$(TEST_TMPDIR) scripts/go-suite.sh perf

race:
	$(LOOP) race -- env TMPDIR=$(TEST_TMPDIR) CGO_ENABLED=1 go test -race -shuffle=on -timeout $(TEST_TIMEOUT) ./...

lint:
	$(LOOP) lint -- $(GOLINT) run ./...

# A green run is stamped with a hash of the whole working tree (scripts/check-stamp.sh): `make check` on an unchanged tree
# prints which run it reused and returns at once. `make check FORCE=1` always runs.
check:
	@if [ "$(FORCE)" != 1 ] && scripts/check-stamp.sh match; then exit 0; fi; \
	$(LOOP) check -- $(MAKE) --no-print-directory _check && scripts/check-stamp.sh write

# The C side of the SQLite stack is compiled without race/checkptr instrumentation: the transpiled SQLite
# (modernc.org/sqlite/lib), the transpiled libc (modernc.org/libc/...) and its allocator (modernc.org/memory,
# modernc.org/mathutil). It is C-to-Go code and its runtime with no project logic, and instrumenting it cost about
# two thirds of suite CPU. Everything else stays under -race: all of our code, database/sql, net/http and the
# hand-written driver (modernc.org/sqlite, modernc.org/sqlite/vtab). `make test`, `make cover` and the nightly
# (MM_FULL_RACE=1) keep full instrumentation everywhere.
# Never widen this to modernc.org/... or to any package that uses sync.Map, sync.Pool or atomic.Pointer[T]: such a
# package emits its own copy of the stdlib generics behind them (internal/sync.HashTrieMap[any,any], ...; golang/go#56718), compiled
# with -race=false, so its atomics are invisible to the detector. The linker keeps one copy per instantiation for the
# whole binary and may keep that one; then every sync.Map of the binary loses its happens-before edges and unrelated
# packages report races inside encoding/json, reflect and friends (the driver did exactly that from v1.61.0, where
# it began to use sync.Map). Check after a modernc bump, in a shell with G set to the value of CHECK_GCFLAGS:
#   go list -race $G -export -deps -f '{{if .Export}}{{.ImportPath}} {{.Export}}{{end}}' modernc.org/sqlite |
#     grep -E '^modernc.org/(libc|memory|mathutil|sqlite/lib)' | while read -r p e; do go tool nm "$e" | grep -E ' T (internal/)?sync[./]' | sed "s|.* T |$p: |"; done
# It lists the sync code these packages would hand to the linker. Today that is only libc's sync/atomic.Pointer[os.dirInfo]
# (directory reads of an os.File, the same before v1.61.0); anything from internal/sync or sync itself means the list is wrong.
# The same list, in the same order, is spelled out in scripts/ci-go-test.sh (PR shards) and scripts/verify.sh.
CHECK_GCFLAGS = -gcflags=modernc.org/libc/...=-race=false -gcflags=modernc.org/memory=-race=false -gcflags=modernc.org/mathutil=-race=false -gcflags=modernc.org/sqlite/lib=-race=false
# Also fast-loop only: no -shuffle. A shuffle flag disables Go's test result cache, so with it every `make check` re-ran all
# ~70 packages (about 47 s) even when nothing changed; without it an unchanged package is "(cached)" and an edit re-runs only
# its dependents (a no-change run is about 1 s). Order independence stays enforced where it counts: `make test`, `make race`,
# `make cover` and CI all run -shuffle=on (asserted by scripts/ci-selftest.sh).
# GORACE=atexit_sleep_ms=0 drops the race runtime's 1 s sleep at the exit of each of the ~45
# test binaries (about 2 s of wall time on 8 cores) and GOGC=400 trades memory for fewer collections.

# Internal: steps of `check` (run inside one metrics row). -short skips the heavy media-tool/acceptance
# tiers (testtools.Require, TestAcceptance_*); `make test` and CI run them.
_check:
	@out=$$(gofmt -l $$(git ls-files '*.go')); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	@# The web checks (bun, ~7 s) run beside vet/lint/go test: the Go side saturates the cores only while
	@# it links and runs the big packages, and the two sides are independent. Output is buffered and printed
	@# after the Go output; both must pass.
	@log=$$(mktemp); trap 'rm -f "$$log"' EXIT; scripts/web-check.sh >"$$log" 2>&1 & wp=$$!; \
	rc=0; \
	{ go vet ./... && $(GOLINT) run ./... && TMPDIR=$(TEST_TMPDIR) GORACE=atexit_sleep_ms=0 GOGC=400 CGO_ENABLED=1 go test -race $(CHECK_GCFLAGS) -short $(RACE_PKGS) && TMPDIR=$(TEST_TMPDIR) go test -short $(NORACE_PKGS); } || rc=1; \
	wait $$wp || rc=1; cat "$$log"; exit $$rc

# Plain server binary, cached SPA/binary builds (scripts/e2e-cache.sh); writes no covdata.
e2e:
	$(LOOP) e2e -- scripts/e2e.sh

# Coverage-instrumented binary: writes covdata/e2e (+ .stamp) for `make cover`.
e2e-cover:
	MM_E2E_COVER=1 $(LOOP) e2e -- scripts/e2e.sh

# Unit coverage (race, no -short) into covdata/unit, merged with covdata/e2e when `make e2e-cover` ran
# (refused as stale if sources changed since: covdata/e2e.stamp);
# scripts/coverage-gate.sh enforces coverage.thresholds (C23).
cover:
	$(LOOP) cover -- sh -c 'rm -rf covdata/unit && mkdir -p covdata/unit && TMPDIR=$(TEST_TMPDIR) CGO_ENABLED=1 go test -race -shuffle=on -timeout $(TEST_TIMEOUT) -cover ./... -args -test.gocoverdir="$$PWD/covdata/unit" && scripts/coverage-gate-selftest.sh && scripts/coverage-gate.sh covdata/unit $$(test -d covdata/e2e && echo covdata/e2e)'

# Seeds the dev data dir with the synthetic archive (needs the seed-synthetic command, M1-B9).
seed:
	$(LOOP) seed -- env MM_AUTH=local MM_DATA_DIR=./data/dev go run ./cmd/metamusic seed-synthetic --profile dev --force

# Edge routing contract (C24): real Traefik + stub forward-auth in docker, labels from
# deploy/labels.example.yml. Needs docker compose; fails (does not skip) without it.
routing:
	$(LOOP) routing -- env MM_REQUIRE_ROUTING=1 CGO_ENABLED=0 go test -tags routing -count=1 ./deploy/traefik-contract/

# The inner loop: only what changed versus origin/main (changed Go packages + reverse deps, web if web/ changed, the
# Playwright specs mapped from the changed files, the incremental gate). scripts/verify.sh runs itself under
# scripts/loop (target verify), heavy only when its plan runs the whole module or any spec. See scripts/verify.sh.
verify:
	scripts/verify.sh

# Incremental: origin/main..HEAD plus the working tree; a selftest runs only when the script it tests changed.
gate:
	$(LOOP) gate -- scripts/gate.sh incremental

# Complete: every selftest and the full-history scan with the private patterns required (what CI and the pre-push hook
# run). A green run clears HEAD for the pre-push hook, which then does not repeat it (scripts/gate.sh prepush).
# GATE_REQUIRE_PATTERNS=0 make gate-full runs it without the pattern requirement (no stamp is written).
gate-full:
	$(LOOP) gate-full -- env GATE_REQUIRE_PATTERNS=$(or $(GATE_REQUIRE_PATTERNS),1) scripts/gate.sh full

# Worker (Python, C83): unit tests with the 90 % coverage gate, no torch, no network.
worker:
	$(LOOP) worker -- sh -c 'cd worker && uv run pytest --cov=mmworker --cov-fail-under=90'

# Worker contract tests against the real yue2 (CPU torch), same steps as the worker-contract workflow.
contract:
	$(LOOP) contract -- scripts/worker-contract.sh

# BEGIN E2-I1 ACE-Step worker targets (C162.1). Neither is part of `make check`. They reuse the worker/contract loop names so the metrics
# schema and the loop allowlist stay untouched. contract-acestep installs ACE-Step (CPU torch, Python 3.11) and so belongs to CI; do not
# run it on a developer machine.
# worker-acestep: the whole worker unit suite (models.py/inputs.py are exercised by their own PW1 tests) with a 90 % coverage gate on the engine, models and inputs modules.
worker-acestep:
	$(LOOP) worker -- sh -c 'cd worker && uv run pytest tests --cov=mmworker.engines.acestep --cov=mmworker.models --cov=mmworker.inputs --cov-fail-under=90'

# Worker contract tests against the pinned ACE-Step commit (CPU torch), the ENGINE argument of scripts/worker-contract.sh.
contract-acestep:
	$(LOOP) contract -- scripts/worker-contract.sh acestep15
# END E2-I1

# PRINT-ONLY: the canary spends real money and is typed by the operator (M3-X3, after explicit approval).
# This target never runs it; it prints the documented command.
canary:
	$(LOOP) canary -- echo 'operator step (M3-X3): metamusic runpod canary --url <PUBLIC_URL> --case main --max-usd 0.25 -- read docs/runbook.md first; never run without approval'

hooks:
	git config core.hooksPath .githooks
	@echo "hooks installed (.githooks)"

tools:
	scripts/tools.sh

# Writes a fixture library (metadata + peaks files) the web lane can serve:
#   go run ./cmd/metamusic dev --data-dir ./data/fixture
fixture-db:
	$(LOOP) fixture-db -- sh -c 'rm -rf data/fixture && MM_FIXTURE_DB="$$PWD/data/fixture/metamusic.db" go test ./internal/library/librarytest -run TestWriteFixtureDB -count=1 && MM_FIXTURE_DB="$$PWD/data/fixture/metamusic.db" go test ./internal/servertest -run TestWriteFixtureDB_M2b -count=1 && MM_FIXTURE_DB="$$PWD/data/fixture/metamusic.db" go test ./internal/servertest -run TestWriteFixtureDB_M3 -count=1 && MM_FIXTURE_DB="$$PWD/data/fixture/metamusic.db" go test ./internal/servertest -run TestWriteFixtureDB_M4a -count=1'

# Sets MM_SOUNDFONTS=gm=<abs path> when `scripts/tools.sh soundfont` installed the soundfont (score renders; opt-in, never in CI).
dev:
	@if [ -f "$(CURDIR)/bin/soundfonts/FluidR3_GM.sf2" ]; then export MM_SOUNDFONTS="gm=$(CURDIR)/bin/soundfonts/FluidR3_GM.sf2"; fi; \
	go run ./cmd/metamusic dev --data-dir ./data/dev

docker:
	$(LOOP) docker -- docker build -t metamusic:dev --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) .

metrics:
	scripts/metrics-report.sh

clean:
	rm -f bin/metamusic bin/metamusic.exe bin/metamusic-e2e openapi.json.tmp
	rm -rf covdata coverage web/test-results web/playwright-report
	find web/dist -mindepth 1 ! -name .gitkeep -delete 2>/dev/null || true
