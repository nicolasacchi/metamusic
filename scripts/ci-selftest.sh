#!/usr/bin/env bash
# Self-test for the CI wiring added in M3-I1 (C85): no path filter on ci.yml, the worker jobs and
# workflows exist with the documented triggers, every `uses:` is SHA-pinned, the Go tiers include the
# M3 packages, and the helper scripts refuse what they must. No network, no docker.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail=0
chk() { if ! eval "$2"; then echo "FAIL: $1"; fail=1; else echo "ok:   $1"; fi; }
wf="$root/.github/workflows"

chk "ci.yml has no paths: key" '! grep -Eq "^[[:space:]]*paths(-ignore)?:" "$wf/ci.yml"'
chk "ci.yml has the worker-py job" 'grep -Eq "^  worker-py:" "$wf/ci.yml"'
chk "worker-py runs pytest with the 90 gate" 'grep -q -- "--cov-fail-under=90" "$wf/ci.yml"'
chk "go job timeout (30 min) is well above go test -timeout (12m): a hang prints Go's dump" 'awk "/^  go:/{f=1;next} /^  [a-z]/{f=0} f && /timeout-minutes:/{print \$2}" "$wf/ci.yml" | grep -qx 30 && grep -q -- "-timeout 12m" "$root/scripts/ci-go-test.sh"'
chk "worker-contract.yml triggers on PR and push with worker paths" \
  'grep -q "pull_request:" "$wf/worker-contract.yml" && grep -q "worker/\*\*" "$wf/worker-contract.yml" && grep -q "schedule:" "$wf/worker-contract.yml" && grep -q "workflow_dispatch:" "$wf/worker-contract.yml"'
chk "worker-contract.yml delegates to scripts/worker-contract.sh" 'grep -q "scripts/worker-contract.sh" "$wf/worker-contract.yml"'
chk "worker-image.yml runs on pull_request (dry run)" 'grep -q "pull_request:" "$wf/worker-image.yml"'
chk "worker-image.yml publish is skipped on pull_request" 'grep -q "github.event_name != .pull_request." "$wf/worker-image.yml"'
chk "worker-image.yml publish only on upstream main" 'grep -q "github.repository == .nicolasacchi/metamusic. && github.ref == .refs/heads/main. && github.event_name != .pull_request." "$wf/worker-image.yml"'
chk "worker-image.yml build-smoke has a repository guard" 'awk "/^  build-smoke:/{f=1;next} /^  [a-z]/{f=0} f" "$wf/worker-image.yml" | grep "github.repository ==" >/dev/null'
chk "worker-image.yml passes YUE2_COMMIT build-arg" '[ "$(grep -c "YUE2_COMMIT=" "$wf/worker-image.yml")" -ge 2 ]'
chk "worker/contract/YUE2_COMMIT is a 40-hex commit" 'grep -Eq "^[0-9a-f]{40}$" "$root/worker/contract/YUE2_COMMIT"'
chk "worker-contract.sh resolves the pin file" 'grep -q "worker/contract/YUE2_COMMIT" "$root/scripts/worker-contract.sh"'
chk "worker-image.yml build-smoke has read-only contents" 'awk "/^  build-smoke:/{f=1;next} /^  [a-z]/{f=0} f" "$wf/worker-image.yml" | grep "contents: read" >/dev/null && ! awk "/^  build-smoke:/{f=1;next} /^  [a-z]/{f=0} f" "$wf/worker-image.yml" | grep "write" >/dev/null'
chk "e2e-extra.yml has the nightly schedule and a manual trigger" 'grep -q "schedule:" "$wf/e2e-extra.yml" && grep -q "workflow_dispatch:" "$wf/e2e-extra.yml"'
chk "e2e-extra.yml runs the full matrix and the quarantine, the quarantine non-blocking" 'grep -q "MM_E2E_MATRIX: \${{ matrix.matrix }}" "$wf/e2e-extra.yml" && grep -q "MM_E2E_QUARANTINE: \${{ matrix.quarantine }}" "$wf/e2e-extra.yml" && grep -q "continue-on-error: \${{ matrix.soft }}" "$wf/e2e-extra.yml" && grep -q "\"soft\":true" "$wf/e2e-extra.yml"'
chk "the blocking ci.yml e2e job never sets the full matrix or the quarantine" '! grep -Eq "MM_E2E_(MATRIX|QUARANTINE)" "$wf/ci.yml"'
chk "every spec file has a matrix header (the bun test also checks the reasons)" '[ "$(grep -L "^// matrix: " "$root"/web/e2e/*.spec.ts | wc -l)" = 0 ]'
chk "weekly.yml exists with a schedule" 'grep -q "schedule:" "$wf/weekly.yml"'
chk "every uses: is pinned to a 40-hex SHA" '"$root/scripts/actions-pinned.sh"'

# actions-pinned.sh itself refuses tags and branches, accepts SHAs
mkdir -p "$tmp/good" "$tmp/bad"
printf 'jobs:\n  a:\n    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n' >"$tmp/good/a.yml"
printf 'jobs:\n  a:\n    steps:\n      - uses: actions/checkout@v4\n' >"$tmp/bad/a.yml"
printf 'jobs:\n  a:\n    steps:\n      - uses: actions/checkout@main # 3d3c42e5aac5ba805825da76410c181273ba90b1\n' >"$tmp/bad/b.yml"
chk "actions-pinned accepts a SHA" '"$root/scripts/actions-pinned.sh" "$tmp/good" >/dev/null 2>&1'
chk "actions-pinned refuses tags and branches" '! "$root/scripts/actions-pinned.sh" "$tmp/bad" >/dev/null 2>&1'

# Go sharding (debts): the matrix shard list, the shard count passed to ci-go-test.sh and the e2e --shard
# count agree, and the shards' union is every package exactly once, split packages' tests exactly once.
n=$(grep -oE "ci-go-test.sh run .* [0-9]+ covdata" "$wf/ci.yml" | awk '{print $(NF-1)}' | sort -u)
gn=$(grep -c . <<<"$n" || true)
chk "ci.yml runs ci-go-test.sh with one shard count" '[ "$gn" = 1 ]'
mx=$(awk "/^  go:/{f=1;next} /^  [a-z]/{f=0} f && /shard: \[/{print}" "$wf/ci.yml" | grep -oE "[0-9]+" | sort -n | tr "\n" " ")
chk "go matrix is shards 1..$n" '[ "$mx" = "$(seq 1 "$n" | tr "\n" " ")" ]'
chk "ci.yml go tier does not use -short" '! grep -q -- "-short" "$wf/ci.yml"'
en=$(grep -oE -- "--shard=\\$\{\{ matrix.shard \}\}/[0-9]+" "$wf/ci.yml" | grep -oE "[0-9]+$" | sort -u)
chk "e2e runs Playwright --shard=i/N with one N" '[ "$(grep -c . <<<"$en")" = 1 ]'
ex=$(awk "/^  e2e:/{f=1;next} /^  [a-z]/{f=0} f && /shard: \\[/{print}" "$wf/ci.yml" | grep -oE "[0-9]+" | sort -n | tr "\n" " ")
chk "e2e matrix is shards 1..$en" '[ "$ex" = "$(seq 1 "$en" | tr "\n" " ")" ]'
chk "e2e has no hand-made project sets or phase dependencies" '! grep -q "MM_E2E_SET" "$wf/ci.yml" && ! grep -q "dependencies:" "$root/web/playwright.config.ts"'
chk "the coverage job merges every shard" 'grep -q "pattern: covdata-e2e-\*" "$wf/ci.yml" && grep -q "pattern: covdata-unit-\*" "$wf/ci.yml"'
chk "each e2e shard writes its served ops and the coverage job checks the union over all shards" 'grep -q "MM_E2E_SERVED_OUT" "$wf/ci.yml" && grep -q "served-check.ts $en " "$wf/ci.yml" && grep -q "pattern: e2e-served-\*" "$wf/ci.yml"'
chk "ci-go-test.sh runs the suites on tmpfs scratch (fsync-heavy)" 'grep -q "export TMPDIR=/dev/shm" "$root/scripts/ci-go-test.sh"'
gcf() { grep -m1 -E -- "$2" "$1" | grep -oE -- "-gcflags=[^ )]+" | paste -sd" "; } # <file> <line regex>: the -gcflags of that line, in order
chk "the -race=false gcflags are spelled the same in the Makefile (CHECK_GCFLAGS), ci-go-test.sh and verify.sh" \
  'g=$(gcf "$root/Makefile" "^CHECK_GCFLAGS = "); [ -n "$g" ] && [ "$g" = "$(gcf "$root/scripts/ci-go-test.sh" "flags\+=\(-gcflags=")" ] && [ "$g" = "$(gcf "$root/scripts/verify.sh" "go test -race -gcflags=")" ]'
chk "shard weights file exists" 'test -f "$root/scripts/ci-shard-weights.txt"'
go list ./... | sed "s|^$(go list -m)|.|" | sort >"$tmp/allpkgs"
pfile() { echo "$tmp/parts.$1.${2//[^A-Za-z0-9]/_}"; } # <MM_FULL_RACE> <pkg>: where plan_checks keeps the package's "<part> <test>" lines
lfile() { echo "$tmp/list.${1//[^A-Za-z0-9]/_}"; } # <pkg>: where plan_checks keeps the package's `go test -list` output (the same for both plans)
plan_checks() { # <label> <shards> <MM_FULL_RACE>: the plan's union is the whole module once, a split package's parts its every test once
  local label=$1 pn=$2 fr=$3 s pk k i
  : >"$tmp/shards.$fr" # "<shard> <unit>"
  for s in $(seq 1 "$pn"); do MM_FULL_RACE=$fr "$root/scripts/ci-go-test.sh" plan "$s" "$pn" | sed "s/^/$s /" >>"$tmp/shards.$fr"; done
  cut -d" " -f2- "$tmp/shards.$fr" >"$tmp/planned"
  awk '{print $1}' "$tmp/planned" | sort -u >"$tmp/plannedpkgs"
  chk "$label: sharding covers every package" 'diff "$tmp/allpkgs" "$tmp/plannedpkgs"'
  chk "$label: no whole package or split part is planned twice" '[ -z "$(sort "$tmp/planned" | uniq -d)" ]'
  chk "$label: a package is either whole or fully split, never both" 'awk "NF==1{w[\$1]=1} NF==2{s[\$1]=1} END{for(p in w) if(p in s) exit 1}" "$tmp/planned"'
  chk "$label: every split package has all its parts planned" 'awk "NF==2{split(\$2,a,\"/\"); c[\$1]++; k[\$1]=a[2]} END{for(p in c) if(c[p]!=k[p]) exit 1}" "$tmp/planned"'
  for pk in $(awk 'NF==2{print $1}' "$tmp/planned" | sort -u); do
    k=$(awk -v p="$pk" '$1==p{split($2,a,"/");print a[2];exit}' "$tmp/planned")
    [ -s "$(lfile "$pk")" ] || go test -list ".*" "$pk" >"$(lfile "$pk")"
    grep -E "^(Test|Example|Fuzz)[^[:space:]]*$" "$(lfile "$pk")" | sort >"$tmp/alltests"
    MM_FULL_RACE=$fr "$root/scripts/ci-go-test.sh" parts "$pk" "$k" | tee "$(pfile "$fr" "$pk")" >"$tmp/parts"
    : >"$tmp/partsorted"
    for i in $(seq 0 $((k-1))); do awk -v i="$i" '$1 == i {print $2}' "$tmp/parts" >>"$tmp/partsorted"; done
    sort -o "$tmp/partsorted" "$tmp/partsorted"
    chk "$label: split $pk: its $k test parts are every test exactly once" 'test -s "$tmp/alltests" && diff "$tmp/alltests" "$tmp/partsorted"'
  done
  chk "$label: tests <pkg> <i> <K> is part i of parts <pkg> <K>" '[ -n "$pk" ] && diff <(MM_FULL_RACE=$fr "$root/scripts/ci-go-test.sh" tests "$pk" 0 "$k") <(awk "\$1 == 0 {print \$2}" "$tmp/parts")'
}
plan_checks "PR plan" "$n" 0

# The nightly runs the same module with every package under -race (MM_FULL_RACE=1) and plans it from the "race" lines of the
# weights and heavy-tests files: more parts for the packages that are too slow there, the same structural guarantees, every
# part sized inside its timeout, and none of it visible to the PR plan.
nn=$(grep -oE "ci-go-test.sh run .* [0-9]+ covdata" "$wf/nightly.yml" | awk '{print $(NF-1)}' | sort -u)
chk "nightly.yml runs ci-go-test.sh with one shard count" '[ "$(grep -c . <<<"$nn")" = 1 ]'
nx=$(grep -E "shard: \[" "$wf/nightly.yml" | grep -oE "[0-9]+" | sort -n | tr "\n" " ")
chk "nightly matrix is shards 1..$nn" '[ "$nx" = "$(seq 1 "$nn" | tr "\n" " ")" ]'
plan_checks "full-race plan" "$nn" 1
wts="$root/scripts/ci-shard-weights.txt"; hvy="$root/scripts/ci-heavy-tests.txt"
"$root/scripts/ci-go-test.sh" units >"$tmp/units"
MM_FULL_RACE=1 "$root/scripts/ci-go-test.sh" units >"$tmp/runits"
chk "the weights and heavy-tests files carry their full-race blocks (ci-weights-refresh.sh write keeps them)" '( for f in "$wts" "$hvy"; do grep -q "^# BEGIN full-race lines" "$f" && grep -q "^# END full-race lines" "$f" && grep -q "^race " "$f" || exit 1; done )'
chk "every race line sets the package's weight and split in the full-race plan and leaves the PR plan alone" \
  'awk "\$1 == \"race\" {print \$2, \$3, (\$4 ? \$4 : 1)}" "$wts" | while read -r pk w k; do
     pr=$(awk -v p="$pk" "\$1 == p {print \$2, (\$3 ? \$3 : 1)}" "$wts"); pr=${pr:-3 1}
     [ "$(awk -v p="$pk" "\$2 == p {s += \$1; c++} END {printf \"%.0f %d\", s, c}" "$tmp/runits")" = "$w $k" ] && [ "$(awk -v p="$pk" "\$2 == p {s += \$1; c++} END {printf \"%.0f %d\", s, c}" "$tmp/units")" = "$pr" ] || { echo "  $pk"; exit 1; }
   done'
chk "the nightly gives the giants more parts than the PR plan (internal/jobs, internal/acceptance)" '( for pk in ./internal/jobs ./internal/acceptance; do [ "$(awk -v p="$pk" "\$2 == p" "$tmp/runits" | wc -l)" -gt "$(awk -v p="$pk" "\$2 == p" "$tmp/units" | wc -l)" ] || exit 1; done )'
# What units plans, parts and run must apply: they read the pins on their own (pins_of in scripts/ci-go-test.sh).
rk() { awk -v p="$1" '$2 == p' "$tmp/runits" | wc -l; } # <pkg>: its parts in the full-race plan
race_pins_applied() {
  local pk t part k bad=0
  while read -r pk t part; do
    k=$(rk "$pk")
    [ "$k" -gt 1 ] && grep -qx "$((part % k)) $t" "$(pfile 1 "$pk")" 2>/dev/null || { echo "  $pk $t is not in part $part % $k"; bad=1; }
  done < <(awk '$1 == "race" {print $2, $3, $5}' "$hvy")
  return $bad
}
chk "full-race plan: every race pin names a test of a split package, and parts puts it in part <part> % K" 'race_pins_applied'
grep -v "^race " "$wts" >"$tmp/wts.pr"; grep -v "^race " "$hvy" >"$tmp/hvy.pr"
pr_ignores_race() {
  local pk f bad=0
  MM_WEIGHTS_FILE="$tmp/wts.pr" MM_HEAVY_FILE="$tmp/hvy.pr" "$root/scripts/ci-go-test.sh" units | diff - "$tmp/units" || bad=1
  for pk in $(awk '$1 == "race" {print $2}' "$hvy" | sort -u); do
    f=$(pfile 0 "$pk"); [ -f "$f" ] || continue # not split in the PR plan: it has no parts there
    MM_WEIGHTS_FILE="$tmp/wts.pr" MM_HEAVY_FILE="$tmp/hvy.pr" "$root/scripts/ci-go-test.sh" parts "$pk" "$(awk -v p="$pk" '$2 == p' "$tmp/units" | wc -l)" | diff - "$f" >/dev/null || { echo "  $pk"; bad=1; }
  done
  return $bad
}
chk "PR plan: units and the parts of every package with race pins are what they are without the race lines" 'pr_ignores_race'
dt=$(grep -oE -- "-timeout [0-9]+m" "$root/scripts/ci-go-test.sh" | head -1 | grep -oE "[0-9]+")
chk "no full-race unit is planned above two thirds of its timeout (${dt}m, or the one its pin gives)" \
  'awk -v hf="$hvy" -v dt="$dt" "
     BEGIN { while ((getline l < hf) > 0) { n = split(l, f, \" \"); if (f[1] == \"race\" && n == 6) { c[f[2]]++; tp[f[2], c[f[2]]] = f[5]; tt[f[2], c[f[2]]] = f[6] + 0 } } }
     { lim = dt; if (NF == 3) { split(\$3, a, \"/\"); for (j = 1; j <= c[\$2]; j++) if (tp[\$2, j] % a[2] == a[1]) lim = tt[\$2, j] }
       if (3 * \$1 > 2 * lim * 60) { print \"  \" \$0; bad = 1 } }
     END { exit bad }" "$tmp/runits"'
jt=$(awk '/^  go-full-race:/{f=1;next} /^  [a-z]/{f=0} f && /timeout-minutes:/{print $2}' "$wf/nightly.yml")
chk "a pin raises a timeout only as <N>m, for a part with no other pinned test, and the nightly job allows twice that" \
  'awk "\$1 == \"race\" && NF >= 6 {print \$2, \$3, \$5, \$6}" "$hvy" | while read -r pk t part to; do
     [[ "$to" =~ ^[0-9]+m$ ]] && [ "$(awk -v p="$pk" -v q="$part" -v k="$(rk "$pk")" "\$1 == \"race\" && \$2 == p && \$5 % k == q % k" "$hvy" | wc -l)" = 1 ] && [ "$jt" -ge $((2 * ${to%m})) ] || { echo "  $pk $t"; exit 1; }
   done'
# The run itself, with a go that records its test commands instead of running them: one file per command in $DRY_CMDS, because
# a shard's parts run at the same time and long lines written to one file interleave. A listing plan_checks already made is
# answered from its file (linking a test binary is the slow part of this script); any other listing and go list are the real ones.
mkdir -p "$tmp/drybin"
cat >"$tmp/drybin/go" <<'EOF'
#!/usr/bin/env bash
if [ "$1" = test ]; then
  if [ "$#" = 4 ] && [ "$2 $3" = "-list .*" ] && [ -s "$DRY_LISTS.${4//[^A-Za-z0-9]/_}" ]; then exec cat "$DRY_LISTS.${4//[^A-Za-z0-9]/_}"; fi
  for a in "$@"; do [ "$a" != -list ] || exec "$DRY_GO" "$@"; done
  echo "go $*" >"$(mktemp "$DRY_CMDS/cmd.XXXXXX")"
  exit
fi
exec "$DRY_GO" "$@"
EOF
chmod +x "$tmp/drybin/go"
real_go=$(command -v go)
timeout_applied() {
  local pk k i s names want got cmds bad=0
  local -A ran=()
  cmds=$(mktemp -d "$tmp/cmds.XXXXXX")
  for pk in $(awk '$1 == "race" && NF >= 6 {print $2}' "$hvy" | sort -u); do
    k=$(rk "$pk")
    # every part of the package, in whatever shard the plan put it: a pin's part carries the pin's timeout, the others the default
    for i in $(seq 0 $((k - 1))); do
      s=$(awk -v u="$pk $i/$k" '{ s = $1; sub(/^[0-9]+ /, "") } $0 == u { print s }' "$tmp/shards.1")
      [ -n "$s" ] || { echo "  $pk $i/$k is in no shard"; bad=1; continue; }
      if [ -z "${ran[$s]+x}" ]; then
        ran[$s]=1
        PATH="$tmp/drybin:$PATH" DRY_GO=$real_go DRY_LISTS="$tmp/list" DRY_CMDS=$cmds MM_FULL_RACE=1 MM_GO_TIMINGS= \
          "$root/scripts/ci-go-test.sh" run "$s" "$nn" "$tmp/cov" >"$tmp/dry" 2>&1 || { echo "  dry run of shard $s failed"; bad=1; }
      fi
      want=$(awk -v p="$pk" -v i="$i" -v k="$k" '$1 == "race" && $2 == p && NF >= 6 && $5 % k == i {print $6}' "$hvy")
      names=$(awk -v i="$i" '$1 == i {print $2}' "$(pfile 1 "$pk")" | paste -sd'|')
      got=$(grep -rhF -- " -run ^($names)\$ $pk -args " "$cmds" | grep -oE -- " -timeout [^ ]+" || true)
      [ "$got" = " -timeout ${want:-${dt}m}" ] || { echo "  $pk $i/$k (shard $s): got '${got# }', want -timeout ${want:-${dt}m}"; bad=1; }
    done
  done
  # and no other command of those shards has a timeout of its own
  got=$(grep -rhvF -- " -timeout ${dt}m " "$cmds" | wc -l); want=$(awk '$1 == "race" && NF >= 6' "$hvy" | wc -l)
  [ "$got" = "$want" ] || { echo "  $got commands do not have -timeout ${dt}m, want $want (one per pin with a timeout)"; bad=1; }
  rm -rf "$cmds"
  return $bad
}
chk "a full-race run gives a pin's timeout to the one command that runs its test, and ${dt}m to every other, the package's other parts included" 'timeout_applied'
chk "root .dockerignore excludes worker/ and runpod*.env" 'grep -qx "worker/" "$root/.dockerignore" && grep -qx "\*\*/runpod\*.env" "$root/.dockerignore"'
chk "deploy/worker-image.digest exists" 'test -f "$root/deploy/worker-image.digest"'
chk "Makefile has worker, contract, canary targets" 'grep -Eq "^worker:" "$root/Makefile" && grep -Eq "^contract:" "$root/Makefile" && grep -Eq "^canary:" "$root/Makefile"'
chk "make check keeps go test cacheable (no -shuffle)" '! awk "/^_check:/{f=1;next} /^[a-z.]/{f=0} f" "$root/Makefile" | grep -q -- "-shuffle"'
chk "make race and cover keep -shuffle=on, and so do make test and test-long (scripts/go-suite.sh)" '[ "$(grep -c -E "go test .*-shuffle=on" "$root/Makefile")" -ge 2 ] && grep -q -- "-race -shuffle=on" "$root/scripts/go-suite.sh"'
chk "make gate is incremental and make gate-full is complete" 'grep -q "gate.sh incremental" "$root/Makefile" && grep -q "gate.sh full" "$root/Makefile"'
chk "gate-full runs every selftest, actions-pinned and the full-history scan" 'g=$(awk "/^  full\\)/{f=1} f" "$root/scripts/gate.sh"); grep -q "^ALL_SELFTESTS=.*public-gate-selftest.*loop-selftest.*coverage-gate-selftest.*ci-selftest.*deploy-preflight-selftest.*actions-pinned" "$root/scripts/gate.sh" && grep -q -- "--history" <<<"$g"'
chk "pre-push runs the complete gate (gate.sh prepush -> gate-full with the patterns required)" 'grep -q "gate.sh\" prepush" "$root/.githooks/pre-push" && grep -q "GATE_REQUIRE_PATTERNS=1 exec scripts/loop gate-full -- scripts/gate.sh full" "$root/scripts/gate.sh"'
chk "CI gate workflow runs gate.sh full (selftests plus full history)" 'grep -q "scripts/gate.sh full" "$wf/gate.yml" && grep -q "GATE_REQUIRE_PATTERNS" "$wf/gate.yml"'
chk "make canary only prints" 'r=$(awk "/^canary:/{f=1;next} /^[a-z.]/{f=0} f" "$root/Makefile"); grep -q "echo" <<<"$r" && ! grep -Eq "go run|bin/metamusic|docker" <<<"$r"'

# L1-I1 (C101.3): the heaviest L1 packages are weighted for the CI shards, the weekly long property run exists,
# the docs sections exist and every relative link in docs/*.md resolves.
chk "heaviest L1 packages carry shard weights (scripts/ci-shard-weights.txt)" '( for p in provenance songs sounds; do grep -q "^./internal/$p " "$root/scripts/ci-shard-weights.txt" || exit 1; done )'
chk "weekly.yml has provenance-property with MM_PROPERTY_SEQS=300" 'awk "/^  provenance-property:/{f=1;next} /^  [a-z]/{f=0} f" "$wf/weekly.yml" | grep -q "MM_PROPERTY_SEQS: \"300\"" && grep -q "TestProperty_.* ./internal/provenance" "$wf/weekly.yml"'
chk "architecture.md has Library model" 'grep -q "^## Library model" "$root/docs/architecture.md"'
for h in "Reconcile and verify" "Taxonomy edits" "After a restore"; do
  chk "runbook.md has $h" 'grep -q "^## $h" "$root/docs/runbook.md"'
done
chk "device-checklist has DC-L1-1 and DC-L1-2" 'grep -q "DC-L1-1" "$root/docs/device-checklist.md" && grep -q "DC-L1-2" "$root/docs/device-checklist.md"'
chk "docs relative links resolve" '"$root/scripts/docs-links.sh"'
mkdir -p "$tmp/docs-bad"
printf "[x](missing.md)\n" >"$tmp/docs-bad/a.md"
chk "docs-links refuses a dangling link" '! "$root/scripts/docs-links.sh" "$tmp/docs-bad" >/dev/null 2>&1'
exit $fail
