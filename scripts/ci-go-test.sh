#!/usr/bin/env bash
# Usage: scripts/ci-go-test.sh run <shard 1..N> <N> <covdata-dir>
#        scripts/ci-go-test.sh plan <shard 1..N> <N>      print the shard's units ("<pkg>" or "<pkg> <i>/<K>")
#        scripts/ci-go-test.sh units                       print "<weight> <unit>" for every unit
#        scripts/ci-go-test.sh tests <pkg> <i> <K>        print the top-level tests of <pkg> in test-shard i of K
#        scripts/ci-go-test.sh parts <pkg> <K>            print "<i> <test>" for every top-level test of <pkg> split K ways
#        MM_FULL_RACE=1 (the nightly) makes every command use the full-race weights, splits and pins (below)
# CI runs the Go tests as N parallel shards (M3 debts): every package of `go list ./...` lands in exactly one
# shard, except the few giants listed with "split K" in scripts/ci-shard-weights.txt, whose top-level tests are
# partitioned K ways by a stable hash of the test name. Units are balanced greedily (longest first) by the
# weights in that file; an unlisted package weighs 3, so a new package is covered with no edit here.
# scripts/ci-selftest.sh asserts that the union of all shards is the whole module, once. Every shard runs
# -race -shuffle=on with coverage data written to <covdata-dir> (the coverage job merges them).
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
# (the two paths can be overridden, as in scripts/ci-weights-refresh.sh: scripts/ci-selftest.sh plans from copies)
weights=${MM_WEIGHTS_FILE:-$root/scripts/ci-shard-weights.txt}
heavy=${MM_HEAVY_FILE:-$root/scripts/ci-heavy-tests.txt}

# unit lines: "<weight> <pkg> <i>/<K>" for split packages, "<weight> <pkg>" otherwise (pkg is ./-relative).
# A split package's parts are not equal: the tests pinned to part i in scripts/ci-heavy-tests.txt weigh what they weigh
# (a single 180 s test makes its part >= 180), the rest of the package is spread evenly over the K parts.
# The weights are wall seconds of the PR run, where internal/dsp and internal/score run without -race (noracere below). Under the
# nightly's MM_FULL_RACE=1 they run instrumented, which costs 8-15x on their numeric loops (measured: internal/dsp/safety 9 s plain,
# 75 s with -race; internal/dsp/ops 40 s plain, 615 s with -race), so their weight is scaled by RACE_FACTOR when the plan is for the full-race run; otherwise the nightly's shards
# were balanced as if those packages were cheap and the shards that drew them starved (every package hit the 12 m timeout).
# RACE_FACTOR is the estimate for a dsp/score package nobody measured. A measured package has "race" lines, read only under
# MM_FULL_RACE=1 (the PR plan never sees them): "race <pkg> <weight> [split K]" in the weights file replaces its weight and
# split with its wall seconds in a nightly run and the K that keeps every part well inside the timeout, and a package with
# "race <pkg> <test> <seconds> <part> [timeout]" lines in the heavy-tests file takes those pins instead of its PR pins.
# Why: with every package instrumented internal/jobs took 22 minutes in its 2 PR parts and internal/acceptance 36 in its 4,
# so a part ran 10 to 11 of its 12 minutes on a good night and into the timeout on a slow runner (9 of 12 nights in 2026-12).
RACE_FACTOR=12
noracere='^[.]/internal/(dsp|score)(/|$)'
units() {
  go list ./... | sed "s|^$(go list -m)|.|" | awk -v wf="$weights" -v hf="$heavy" -v fr="${MM_FULL_RACE:-0}" -v nr="$noracere" -v rf="$RACE_FACTOR" '
    BEGIN { while ((getline l < wf) > 0) { if (l ~ /^#/ || l ~ /^[[:space:]]*$/) continue; split(l, f, " ")
              if (f[1] == "race") { if (fr == 1) { rw[f[2]] = f[3]; rk[f[2]] = (f[4] ? f[4] : 1) } continue }
              w[f[1]] = f[2]; k[f[1]] = (f[3] ? f[3] : 1) }
            for (p in rw) { w[p] = rw[p]; k[p] = rk[p] }
            if (fr == 1) { while ((getline l < hf) > 0) { split(l, f, " "); if (f[1] == "race") rp[f[2]] = 1 } close(hf) }
            while ((getline l < hf) > 0) { if (l ~ /^#/ || l ~ /^[[:space:]]*$/) continue; nf = split(l, f, " ")
              # under full race a package with race pins takes those and no other
              if (f[1] == "race") { if (fr != 1) continue; for (i = 1; i < nf; i++) f[i] = f[i + 1] } else if (f[1] in rp) continue
              if (f[1] in k && k[f[1]] > 1) { q = f[4] % k[f[1]]; pin[f[1], q] += f[3]; pt[f[1]] += f[3] } } }
    { p = $0; wt = (p in w) ? w[p] : 3; n = (p in k) ? k[p] : 1
      if (fr == 1 && p ~ nr && !(p in rw)) wt *= rf
      if (n > 1) {
        sc = (pt[p] > 0.9 * wt) ? 0.9 * wt / pt[p] : 1; rest = wt - pt[p] * sc
        for (i = 0; i < n; i++) printf "%.3f %s %d/%d\n", rest / n + pin[p, i] * sc, p, i, n
      } else printf "%.3f %s\n", wt, p }'
}

plan_all() { # prints "<shard> <unit>" for shard 1..n
  local n=$1
  units | sort -k1,1nr -k2,2 -k3,3 | awk -v n="$n" '
    { best = 1; for (s = 2; s <= n; s++) if (load[s] < load[best]) best = s
      load[best] += $1; $1 = ""; sub(/^ /, ""); print best, $0 }'
}

tests_of() { # all top-level tests of a package
  go test -list '.*' "$1" | grep -E '^(Test|Example|Fuzz)[^[:space:]]*$' || true
}

pins_of() { # <pkg>: "<test> <part> [timeout]" per pin of the package: its race pins when MM_FULL_RACE=1 and it has any, else its PR pins
  awk -v pkg="$1" -v fr="${MM_FULL_RACE:-0}" '
    $1 == "race" { if (fr == 1 && $2 == pkg) race[++n] = $3 " " $5 " " $6; next }
    $1 == pkg { pr[++m] = $2 " " $4 }
    END { if (n) { for (i = 1; i <= n; i++) print race[i] } else { for (i = 1; i <= m; i++) print pr[i] } }' "$heavy"
}

parts_of() { # <pkg> <K>: "<part> <test>" for every top-level test of the package
  local pkg=$1 k=$2 t p
  local -A pin=()
  while read -r t p _; do [ -n "${pin[$t]+x}" ] || pin[$t]=$p; done < <(pins_of "$pkg")
  while read -r t; do
    # a listed heavy test goes to its pinned part (mod K), any other test by name hash
    if [ -n "${pin[$t]+x}" ]; then p=${pin[$t]}; else p=$(printf '%s' "$t" | cksum | cut -d' ' -f1); fi
    echo "$((p % k)) $t"
  done < <(tests_of "$pkg")
}

tests_in_shard() { # <pkg> <i> <K>
  parts_of "$1" "$3" | awk -v i="$2" '$1 == i { print $2 }'
}

part_timeout() { # <pkg> <i> <K>: the -timeout a race pin gives this part, empty for the default
  pins_of "$1" | awk -v i="$2" -v k="$3" '$3 != "" && $2 % k == i { print $3; exit }'
}

# The suites fsync heavily (SQLite, the storage-fault chaos tests): on the runner's disk TestChaos_StorageFaults alone
# took about 5 minutes; on tmpfs it takes seconds (as in `make test`, see TEST_TMPDIR in the Makefile).
if [ -d /dev/shm ] && [ -w /dev/shm ]; then export TMPDIR=/dev/shm; fi

cmd=${1:?run|plan|units|tests|parts}
case "$cmd" in
  units)
    units | sort -k1,1nr -k2,2 -k3,3
    ;;
  plan)
    s=${2:?shard}; n=${3:?count}
    plan_all "$n" | awk -v s="$s" '$1 == s { $1 = ""; sub(/^ /, ""); print }'
    ;;
  tests)
    tests_in_shard "${2:?pkg}" "${3:?i}" "${4:?K}"
    ;;
  parts)
    parts_of "${2:?pkg}" "${3:?K}"
    ;;
  run)
    s=${2:?shard}; n=${3:?count}; cov=${4:?covdata dir}
    mkdir -p "$cov"; cov=$(cd "$cov" && pwd)
    mapfile -t plan < <("$0" plan "$s" "$n")
    [ "${#plan[@]}" -gt 0 ] || { echo "ci-go-test: shard $s/$n is empty" >&2; exit 2; }
    whole=(); pids=(); fail=0
    # TestPerf_* budget tests run in the perf job (no race, no cover), not under -race -cover here (scripts/go-suite.sh).
    # The transpiled SQLite stack (modernc.org libc, memory, mathutil, sqlite/lib; no project logic) is compiled without race
    # instrumentation, as in `make check`; everything else, the hand-written sqlite driver and ours included, stays under -race.
    # The nightly sets MM_FULL_RACE=1 for full instrumentation.
    flags=(-timeout 12m -race -shuffle=on -cover -skip '^TestPerf_')
    [ "${MM_FULL_RACE:-0}" = 1 ] || flags+=(-gcflags=modernc.org/libc/...=-race=false -gcflags=modernc.org/memory=-race=false -gcflags=modernc.org/mathutil=-race=false -gcflags=modernc.org/sqlite/lib=-race=false) # the C side only, never the driver: see CHECK_GCFLAGS in the Makefile
    # With MM_GO_TIMINGS=<dir> every go test run also writes its `-json` event stream to <dir>/<name>.jsonl (the weights
    # source: scripts/ci-weights-refresh.sh); the log shows the usual text.
    tdir=${MM_GO_TIMINGS:-}
    [ -z "$tdir" ] || { mkdir -p "$tdir"; tdir=$(cd "$tdir" && pwd); flags+=(-json); }
    emit() { # emit <name>: pass a go test stream through; with -json keep it in <name>.jsonl and print the plain text
      if [ -z "$tdir" ]; then cat; return; fi
      tee "$tdir/$1.jsonl" | jq -rRj '(try fromjson catch {Action:"output",Output:(.+"\n")}) | select(.Action=="output" or .Action=="build-output") | .Output'
    }
    # BEGIN T1-I1 dsp/score without -race: internal/dsp/... and internal/score/... are single-goroutine pure packages (D-T1-3e):
    # the race detector finds nothing there and only slows the bit-exact goldens. They run in plain mode (coverage and shuffle
    # stay on, so the coverage job still sees them); the nightly (MM_FULL_RACE=1) keeps them under -race. Mirrors NORACE_RE in the Makefile.
    # (noracere is defined above, next to RACE_FACTOR)
    # the covdata of -race runs is counter mode atomic and covdata refuses to merge another mode, so the plain runs say it too
    flags_nr=(-covermode=atomic)
    for f in "${flags[@]}"; do case "$f" in -race | -gcflags=modernc.org/*=-race=false) ;; -covermode=*) ;; *) flags_nr+=("$f") ;; esac; done
    wholenr=()
    # END T1-I1 dsp/score without -race
    for u in "${plan[@]}"; do
      read -r pkg part <<<"$u"
      if [ -z "$part" ]; then
        if [ "${MM_FULL_RACE:-0}" != 1 ] && [[ "$pkg" =~ $noracere ]]; then wholenr+=("$pkg"); else whole+=("$pkg"); fi
        continue
      fi
      names=$(tests_in_shard "$pkg" "${part%/*}" "${part#*/}" | paste -sd'|')
      [ -n "$names" ] || { echo "ci-go-test: $u has no tests" >&2; continue; }
      echo "== $pkg tests $part"
      tag=$(printf '%s' "${pkg#./}-${part/\//of}" | tr -c 'A-Za-z0-9_.-' '_')
      # a split dsp/score package keeps its plain (no -race) mode in the PR shards, like the whole ones above
      if [ "${MM_FULL_RACE:-0}" != 1 ] && [[ "$pkg" =~ $noracere ]]; then pf=("${flags_nr[@]}"); else pf=("${flags[@]}"); fi
      # one test that top-level sharding cannot split may need more than 12 m under full race (its pin says how long and why)
      to=$(part_timeout "$pkg" "${part%/*}" "${part#*/}")
      if [ -n "$to" ]; then for j in "${!pf[@]}"; do [ "${pf[j]}" != -timeout ] || pf[j + 1]=$to; done; fi
      { go test "${pf[@]}" -run "^($names)\$" "$pkg" -args -test.gocoverdir="$cov" 2>&1 | emit "s$s-$tag" | sed "s|^|[$pkg $part] |"; } &
      pids+=($!)
    done
    if [ "${#whole[@]}" -gt 0 ]; then
      echo "== ${#whole[@]} whole packages"
      go test "${flags[@]}" "${whole[@]}" -args -test.gocoverdir="$cov" 2>&1 | emit "s$s-whole" || fail=1
    fi
    if [ "${#wholenr[@]}" -gt 0 ]; then
      echo "== ${#wholenr[@]} dsp/score packages (no -race)"
      go test "${flags_nr[@]}" "${wholenr[@]}" -args -test.gocoverdir="$cov" 2>&1 | emit "s$s-norace" || fail=1
    fi
    for p in "${pids[@]}"; do wait "$p" || fail=1; done
    exit $fail
    ;;
  *) echo "ci-go-test: unknown command $cmd" >&2; exit 2 ;;
esac
