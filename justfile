BUF_VERSION := "1.67.0"

# Per-config Bazel output bases (cache isolation). -race and coverage build with a
# DIFFERENT build config than a normal `bazelisk test`; on a SHARED output_base, toggling
# the config makes Bazel DISCARD the analysis cache and re-execute every action — so
# `just test` followed by `just race`/`just coverage` cold-recompiles both ways every
# time. Dedicated bases keep each config's cache warm and isolated; the default base stays
# pure-normal-config and never thrashes.
#   race_base — SHARED with CI: ci.yml's race job uses this exact path, so local
#     `just race` and CI warm the same race cache.
#   cov_base  — isolates local `just coverage` from the local `just test` cache.
race_base := env_var('HOME') / ".cache/bazel/_race_output_base"
cov_base := env_var('HOME') / ".cache/bazel/_coverage_output_base"

default:
    @just --list

# Ensure buf is installed at pinned version
[private]
ensure-buf:
    #!/usr/bin/env bash
    set -euo pipefail
    BUF=.tools/buf
    if [ -x "$BUF" ] && "$BUF" --version 2>/dev/null | grep -q "{{BUF_VERSION}}"; then
        exit 0
    fi
    mkdir -p .tools
    # Built from the checksum-verified module proxy, not a GitHub release; staged so a failed build keeps $BUF.
    tmp=$(mktemp -d .tools/buf.XXXXXX)
    trap 'rm -rf "$tmp"' EXIT
    GOBIN="$PWD/$tmp" go install "github.com/bufbuild/buf/cmd/buf@v{{BUF_VERSION}}"
    mv -f "$tmp/buf" "$BUF"

# Regenerate protobuf code + ANTLR parser. Both are committed to git
# (clean + regenerate, same pattern). CI re-runs `just generate` and
# fails on any diff, so CI is the source of truth.
generate: ensure-buf generate-parser generate-fdb generate-cli-example generate-unicode15
    rm -rf internal/pb/
    rm -f pkg/recordlayer/metadatapb/*.pb.go
    .tools/buf generate
    bazelisk run //:gazelle
    # genotelv1 builds against internal/pb/ and metadatapb, so it runs once
    # gazelle has given them their BUILD files.
    just generate-otelv1
    bazelisk run //:gazelle

# Regenerate protobuf code for the `fdb` CLI (its own buf.yaml under cmd/fdb/).
# Output goes to cmd/fdb/gen/, consumed by the CLI only — never by the library
# packages.
generate-fdb: ensure-buf
    rm -rf cmd/fdb/gen/
    cd cmd/fdb && ../../.tools/buf generate

# Regenerate the compiled OTEL_V1 record types (layers/otel/otelsql/otelv1pb)
# from otelsql.TemplateBody, formatted as `just fmt` formats it; the drift test
# fails until this runs after a template change.
generate-otelv1:
    #!/usr/bin/env bash
    set -euo pipefail
    GOFUMPT=$(bazelisk run --run_under="echo" @cc_mvdan_gofumpt//:gofumpt 2>/dev/null)
    bazelisk run //layers/otel/otelsql/cmd/genotelv1 -- "$PWD/layers/otel/otelsql/otelv1pb"
    "$GOFUMPT" -w layers/otel/otelsql/otelv1pb/*.go

# Sync the website's standalone annotated-proto example and source archive.
generate-cli-example:
    python3 scripts/sync-website-cli-example.py

# Regenerate FEATURE_MATRIX.md from the yamsql conformance corpus. The
# TestFeatureMatrixUpToDate guard fails the build if this is not run after
# adding/removing/renaming scenarios.
feature-matrix:
    go run ./cmd/gen-feature-matrix

# Regenerate the RFC-165 SQL conformance ledgers (SQL_COVERAGE.md, and later
# SQL_ANSI_CONFORMANCE.md) from the yamsql corpus. The TestSQLCoverageUpToDate /
# TestAnsiLedger* guards fail the build if this is not run after corpus changes.
sql-coverage:
    go run ./cmd/gen-sql-coverage

# RFC-183 §6: dump the planned PHYSICAL plan shape of every yamsql corpus query
# to a diffable baseline. No FDB needed. Take one baseline BEFORE a planner
# change and one after, then `just explain-diff` them — a plan that flips to a
# different-but-still-correct shape passes every row-level test, so this is the
# only check that can see it.
#   just explain-baseline /tmp/before.txt
explain-baseline OUT:
    go run ./cmd/explain-differ dump -out {{OUT}}

# Diff two baselines produced by `just explain-baseline`. Exits non-zero when
# any plan shape moved.
#   just explain-diff /tmp/before.txt /tmp/after.txt
explain-diff OLD NEW:
    go run ./cmd/explain-differ diff {{OLD}} {{NEW}}

# Parse every statement of the vendored Java yamsql corpus
# (third_party/apple/fdb-record-layer/yaml-tests). Part of `just test` too.
smoke-yamsql:
    bazelisk test //internal/relational/parser:parser_test --test_filter=TestYamsqlCorpus \
        --test_output=streamed --nocache_test_results

# Regenerate the Relational SQL parser from grammar/*.g4 via Bazel. The
# ANTLR4 complete jar is fetched + cached as a Bazel external repo
# (@antlr4_tool_jar in MODULE.bazel). Version is pinned there — match the
# antlr4-go runtime declared in go.mod. Requires `java` on PATH at run time.
# Runs gazelle after, since generated .go files may have been added/renamed.
generate-parser:
    bazelisk run //internal/relational/parser/grammar:generate_parser
    bazelisk run //:gazelle

# Build all targets (includes nogo lint)
build:
    bazelisk build //...

# Targets whose wall time sets test-full's critical path, started first.
# Bazel schedules tests in command-line order and has no priority knob, so a
# 5-10 minute target listed by label order starts minutes late and becomes the
# tail. Ordering only; a stale entry is harmless.
test_full_first := "//conformance:rfc257_oracle_test //tests/relational/factorycorpus/full:full_test //conformance:rfc257_guardiann_java_test //conformance:conformance_probes_test //conformance:conformance_test //internal/fdbgo/client:client_test //internal/relational/conformance/factory:factory_test //conformance:conformance_corpora_test //pkg/recordlayer:million_record_test //internal/recordlayer/chaos:chaos_test"

# Standard edit/commit loop: unit tests and bounded integration tests, with nogo.
# Heavy suites are tagged test-full (or conformance_java/stress/manual).
test *args:
    bazelisk test //... --build_tests_only --test_tag_filters=-test-full,-conformance_java,-stress {{args}}

# The fast-lane target set (`just test`) under -race, on {{race_base}} so the default
# output base keeps its cache. Not the CI race job's target set, and not `race-all`.
test-race *args:
    bazelisk --output_base={{race_base}} test //... --build_tests_only --test_tag_filters=-test-full,-conformance_java,-stress --@rules_go//go/config:race {{args}}

# The end-to-end SQL suite: the driver's own tests plus every sqltest package
# (cached; an edited test reruns only its own package).
sqltest *args:
    bazelisk test //pkg/relational/sqldriver:all //tests/sql/... {{args}}

# Thorough lane: all Bazel test targets, including manual stress/oracle targets,
# except those tagged realcluster (they need a real FDB cluster; see stress-10m).
# Query explicitly: //... alone silently omits manual targets. Cache stays enabled.
test-full *args:
    #!/usr/bin/env bash
    set -euo pipefail
    all=$(bazelisk query 'kind(".*_test", //...) except attr(tags, "realcluster", //...)' --output=label)
    test -n "$all" || { echo 'No test targets found' >&2; exit 1; }
    targets=$( { for t in {{test_full_first}}; do grep -Fx -- "$t" <<<"$all" || true; done; grep -Fvx -f <(tr ' ' '\n' <<<"{{test_full_first}}") <<<"$all"; } )
    test "$(wc -l <<<"$targets")" -eq "$(wc -l <<<"$all")" || { echo 'test-full reordering lost targets' >&2; exit 1; }
    bazelisk test $targets {{args}}

# Convenience: run ONLY the full committed RFC-201 factory corpus, uncached.
# It is part of `just test-full` too; this recipe exists for a forced standalone
# re-run.
factory-corpus:
    bazelisk test //tests/relational/factorycorpus/full:full_test \
        --test_output=streamed --nocache_test_results

# Generate and commit a factory batch (RFC-201 §5). Writes scenarios into the
# corpus, a manifest for the PR description, and any oracle disagreements into
# the findings dir. -date is required: generation must never read the clock.
factory-run date seeds="1200" quota="1000":
    go run ./cmd/factory-run -seeds {{seeds}} -quota {{quota}} -date {{date}}

# Run the 10M-row stress scales against a real FoundationDB cluster; a testcontainer
# cannot sustain them, so the target refuses to start one.
#   just stress-10m /etc/foundationdb/fdb.cluster
stress-10m cluster_file:
    bazelisk test //bench/relational/stress:stress_10m_test \
        --test_env=FDB_STRESS_CLUSTER_FILE="$(realpath {{cluster_file}})" \
        --test_filter='TestFDB_(Stress|Ingest)_10M' --test_timeout=10800 \
        --test_output=streamed --nocache_test_results

# Run the full real-FDB stress family: raw/record-layer ingest and read scaling,
# 10K/100K/1M SQL assertions, and the large vector rebalance proofs. The tests
# share one Bazel target, so the timeout covers the aggregate suite rather than
# any individual scale point.
stress:
    bazelisk test //bench/relational/stress:stress_test --test_timeout=1800 --test_output=streamed

# Run conformance server. NOTE: stdin is load-bearing — the server halts on
# stdin EOF (parent-death watchdog), so run it with a live stdin (a terminal
# is fine); `< /dev/null` or a non-TTY wrapper with closed stdin exits at once.
run-conformance-server:
    bazelisk run //conformance:conformance_server

# Run SQL conformance scenarios against the Go fdbsql driver.
# Each .yaml file under internal/relational/conformance/yamsql/testdata/ pins a
# Java-authoritative correctness property (NULL semantics, CAST rules,
# integer arithmetic, etc.). Drift between Go and Java surfaces here first.
conformance-sql:
    bazelisk test //internal/relational/conformance/yamsql:yamsql_test --test_output=streamed --test_arg=-test.v

# Check SQL engine behavior against the committed golden baselines (plan + result rows
# over SimFDB). Fails on any drift; part of `just test` too. See internal/simfdb/hunt/golden.
golden:
    bazelisk test //internal/simfdb/hunt/golden:golden_test --test_output=errors --nocache_test_results

# Regenerate the SQL golden baselines after an INTENTIONAL engine change, then REVIEW the diff:
#   just golden-update && git diff internal/simfdb/hunt/golden/testdata/
# A result-row change is almost always a bug; a plan change is a query-engine change (the
# architectural review gate covers it). Capture is deterministic over SimFDB, so a rerun with
# no engine change is a no-op.
golden-update:
    GOLDEN_UPDATE=1 bazelisk run //internal/simfdb/hunt/golden:golden_test -- -test.run '^TestGolden$'
    @echo "review the baseline diff:  git diff internal/simfdb/hunt/golden/testdata/"

# Rewrite the package manifest (internal/pkgmanifest/packages.txt): new directories are
# added with a suggested class (review each added line), vanished ones dropped.
manifest-update:
    bazelisk run //internal/pkgmanifest:pkgmanifest_test -- -update -test.run '^TestManifestCompleteness$'
    @echo "review:  git diff internal/pkgmanifest/packages.txt"

# Rewrite the exported-API snapshots (internal/apisnapshot/testdata) after an INTENTIONAL
# public API change, then REVIEW the diff: every changed line is an API change.
api-update:
    bazelisk run //internal/apisnapshot:apisnapshot_test -- -update -test.run '^TestPublicAPISnapshot$'
    @echo "review:  git diff internal/apisnapshot/testdata/"

# Prune internal/linters/publicdoc/baseline.txt after documenting baselined symbols
# (the diff must be deletions only), then lower the ceilings in sync_test.go.
publicdoc-prune:
    bazelisk run //internal/linters/publicdoc:publicdoc_test -- -update -test.run '^TestBaselineMatchesTree$'
    @echo "review (deletions only):  git diff internal/linters/publicdoc/baseline.txt"

# Re-resolve the Java oracle's Maven dependencies into maven_install.json after changing
# maven.install in MODULE.bazel; commit both. A stale lock file fails the build.
maven-repin:
    REPIN=1 bazelisk run @maven//:pin

# Regenerate the frozen compatibility data, never host/compiler Unicode tables.
generate-unicode15:
    #!/usr/bin/env bash
    set -euo pipefail
    GOFUMPT=$(bazelisk run --run_under="echo" @cc_mvdan_gofumpt//:gofumpt 2>/dev/null)
    python3 tools/unicode15gen/properties.py \
      --data internal/unicode15/ucd --formatter "$GOFUMPT" \
      --output internal/unicode15/tables.go
    bazelisk run //tools/unicode15gen/norm -- \
      -data "$PWD/internal/unicode15/ucd" \
      -output "$PWD/internal/unicode15/text/unicode/norm/tables15.0.0.go"

# Regenerate BUILD files after adding/removing Go files or deps
gazelle:
    bazelisk run //:gazelle

# Clean bazel outputs
clean:
    bazelisk clean

# Go mod tidy
tidy:
    go mod tidy

# Grafana datasource backend: a nested Go module outside Bazel (.bazelignore).
# The plugin SDK's mage targets build dist/gpx_foundationdb_{linux_amd64,linux_arm64,
# darwin_arm64}; the executable name comes from src/plugin.json.
grafana-build:
    cd layers/otel/grafana && go run github.com/magefile/mage -v

# Vet and test the Grafana backend's nested module only, never the root module.
grafana-test *args:
    cd layers/otel/grafana && go vet ./pkg/... ./cmd/... && go test ./pkg/... ./cmd/... {{args}}

# Format Go source files using Bazel-managed gofumpt (same version as nogo linter)
fmt:
    #!/usr/bin/env bash
    set -euo pipefail
    GOFUMPT=$(bazelisk run --run_under="echo" @cc_mvdan_gofumpt//:gofumpt 2>/dev/null)
    find . -name '*.go' -not -path './fdb-record-layer/*' -not -path './bazel-*' -not -path './internal/pb/*' -not -name '*.pb.go' -not -path './cmd/fdb/gen/*' -not -path './internal/relational/parser/gen/*' -not -path './.claude/*' -exec "$GOFUMPT" -w {} +

# Check Go formatting (fails if any file needs formatting)
# Uses Bazel-managed gofumpt — same version as nogo linter, no drift.
lint:
    #!/usr/bin/env bash
    set -euo pipefail
    GOFUMPT=$(bazelisk run --run_under="echo" @cc_mvdan_gofumpt//:gofumpt 2>/dev/null)
    unformatted=$("$GOFUMPT" -l $(find . -name '*.go' -not -path './fdb-record-layer/*' -not -path './bazel-*' -not -path './internal/pb/*' -not -name '*.pb.go' -not -path './cmd/fdb/gen/*' -not -path './internal/relational/parser/gen/*' -not -path './.claude/*'))
    if [ -n "$unformatted" ]; then
        echo "Unformatted files:"
        echo "$unformatted"
        echo "Run 'just fmt' to fix."
        exit 1
    fi

# Run all benchmarks (skips Ginkgo specs, runs only Go benchmarks).
# Run all record layer benchmarks (benchtime=3s)
bench:
    #!/usr/bin/env bash
    set -euo pipefail
    bazelisk build //pkg/recordlayer:recordlayer_test
    BAZEL_BIN=$(bazelisk info bazel-bin)
    timeout 300 "$BAZEL_BIN/pkg/recordlayer/recordlayer_test_/recordlayer_test" \
        -test.run='^$' -test.bench=. -test.benchtime=3s -test.benchmem --ginkgo.skip='.*'

# Run a specific benchmark by name regex
bench-one NAME:
    #!/usr/bin/env bash
    set -euo pipefail
    bazelisk build //pkg/recordlayer:recordlayer_test
    BAZEL_BIN=$(bazelisk info bazel-bin)
    timeout 300 "$BAZEL_BIN/pkg/recordlayer/recordlayer_test_/recordlayer_test" \
        -test.run='^$' -test.bench='{{NAME}}' -test.benchtime=3s -test.benchmem --ginkgo.skip='.*'

# Run benchmarks for CI — record layer + wire types, benchtime=1s, results to bench-results.txt.
#
# Individual BenchmarkXxx failures in the FDB-BACKED binaries (context-deadline
# timeouts etc.) are surfaced via the GitHub step summary + bench-raw.txt, but
# don't turn CI red — they're frequently FDB-load-dependent flakes and blocking
# on them would make every run a dice roll. A bench BINARY crash (exit != 0 /
# timeout) IS reported in the run log via the `!!! ...` sentinel so it's still
# visible.
#
# The two PLANNER binaries (cascades, expressions) are the exception and DO gate:
# they spin no Docker container and touch no FDB, so a non-zero exit there is a
# deterministic benchmark failure, not load. Every benchmark in both was audited
# and now asserts the work it times actually happened — planning produced a
# physical plan, the rule fired, the matcher bound, SemanticEquals matched,
# dedup rejected the duplicate. The sole exception is the two
# HashCodeWithoutChildren benchmarks, which have no success/failure signal to
# assert and pin determinism instead; that is stated at their definition. An
# assertion nothing acts on is a fake checkbox, so these two binaries turn the
# run red. Their timeout was raised 60s -> 300s because a gating step must fail
# on a FAILURE, never on a busy runner's clock: measured at benchtime=1s on an
# idle 24-thread box, cascades takes 42s and expressions 11s, so the old 60s cap
# left cascades under a 1.5x margin.
bench-ci:
    #!/usr/bin/env bash
    # No -e: we WANT to keep running when a bench binary fails so all
    # benches produce output. Track exit codes manually.
    set -uo pipefail
    rm -f bench-raw.txt bench-results.txt
    bazelisk build //pkg/recordlayer:recordlayer_test //internal/fdbwire/types:types_test //internal/recordlayer/query/plan/cascades:cascades_test //internal/recordlayer/query/plan/cascades/expressions:expressions_test //pkg/fdbgo/fdb:fdb_test //pkg/recordlayer/keyspace:keyspace_test //internal/relational/relapi:relapi_test //internal/simfdb/hunt/sqlhunt:sqlhunt_test
    BAZEL_BIN=$(bazelisk info bazel-bin)
    fail_count=0
    {
        echo "=== Running benchmarks: //pkg/recordlayer:recordlayer_test ==="
        timeout 300 "$BAZEL_BIN/pkg/recordlayer/recordlayer_test_/recordlayer_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s \
            --ginkgo.skip='.*' 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! recordlayer_test bench binary exited with $rc (124 = timeout)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== Running benchmarks: //internal/fdbwire/types:types_test ==="
        timeout 60 "$BAZEL_BIN/internal/fdbwire/types/types_test_/types_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! wire/types bench binary exited with $rc (124 = timeout)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== Running benchmarks: //internal/recordlayer/query/plan/cascades:cascades_test ==="
        timeout 300 "$BAZEL_BIN/internal/recordlayer/query/plan/cascades/cascades_test_/cascades_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! cascades_test bench binary exited with $rc (124 = timeout) — GATING (no FDB, so this is deterministic)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== Running benchmarks: //internal/recordlayer/query/plan/cascades/expressions:expressions_test ==="
        timeout 300 "$BAZEL_BIN/internal/recordlayer/query/plan/cascades/expressions/expressions_test_/expressions_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! expressions_test bench binary exited with $rc (124 = timeout) — GATING (no FDB, so this is deterministic)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== Running benchmarks: //pkg/fdbgo/fdb:fdb_test ==="
        timeout 60 "$BAZEL_BIN/pkg/fdbgo/fdb/fdb_test_/fdb_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! fdb_test bench binary exited with $rc (124 = timeout)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== Running benchmarks: //pkg/recordlayer/keyspace:keyspace_test ==="
        timeout 60 "$BAZEL_BIN/pkg/recordlayer/keyspace/keyspace_test_/keyspace_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! keyspace_test bench binary exited with $rc (124 = timeout)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== Running benchmarks: //internal/relational/relapi:relapi_test ==="
        timeout 60 "$BAZEL_BIN/internal/relational/relapi/relapi_test_/relapi_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! relapi_test bench binary exited with $rc (124 = timeout)"
            fail_count=$((fail_count + 1))
        fi
        # sqlhunt is the END-TO-END SQL bench: plan + execute a query against
        # simfdb, no Docker, so it is deterministic and gating. It is where the
        # row-path and planner-overhead numbers come from, and until it was
        # listed here NOTHING ran it — `bazelisk test` never passes -test.bench,
        # so its nine benchmarks were reported by no harness at all.
        echo "=== Running benchmarks: //internal/simfdb/hunt/sqlhunt:sqlhunt_test ==="
        timeout 300 "$BAZEL_BIN/internal/simfdb/hunt/sqlhunt/sqlhunt_test_/sqlhunt_test" \
            -test.run='^$' \
            -test.bench=. \
            -test.benchmem \
            -test.benchtime=1s 2>&1
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "!!! sqlhunt_test bench binary exited with $rc (124 = timeout) — GATING (simfdb, no Docker, so this is deterministic)"
            fail_count=$((fail_count + 1))
        fi
        echo "=== bench-ci summary: $fail_count bench binary failure(s) ==="
    } | tee bench-raw.txt
    # Extract benchmark lines for bench-report.
    grep -E '^(Benchmark|goos:|goarch:|pkg:|cpu:)' bench-raw.txt > bench-results.txt || true
    # grep -c prints "0" AND exits 1 on no-match, so `... || echo 0`
    # appends a second "0" — hence the awkward `; true` pattern to
    # keep the count string clean.
    NRESULTS=$(grep -c '^Benchmark' bench-results.txt 2>/dev/null; true)
    # Surface individual BenchmarkXxx failures — the bench binary may
    # exit 0 even if one Benchmark inside it failed. Previously
    # invisible: `--- FAIL: BenchmarkXxx` lines got silenced by the
    # original `|| true`.
    FAILED_BENCHES=$(grep -cE '^--- FAIL: Benchmark' bench-raw.txt 2>/dev/null; true)
    echo "Benchmarks: $NRESULTS results → bench-results.txt"
    echo "Failing benchmarks: $FAILED_BENCHES (see bench-raw.txt for details)"
    if [ -n "${GITHUB_STEP_SUMMARY:-}" ] && [ "$FAILED_BENCHES" -gt 0 ]; then
        {
            echo "### Benchmark failures (${FAILED_BENCHES})"
            echo ""
            echo '```'
            grep -E '^--- FAIL: Benchmark' bench-raw.txt
            echo '```'
        } >> "$GITHUB_STEP_SUMMARY"
    fi
    # GATE on the two Docker-free planner binaries. The `{ ...; } | tee` above
    # runs in a subshell, so a variable set inside it would not survive — but no
    # side-channel is needed, because the failure sentinel is already IN
    # bench-raw.txt. Read it back rather than inventing a marker file. (The
    # alternative, `{ ...; } > bench-raw.txt`, avoids the subshell but also
    # avoids `tee`, so the whole ~10-minute step would emit nothing to the live
    # CI log until it finished.)
    PLANNER_FAIL=$(grep -cE '^!!! (cascades_test|expressions_test) bench binary exited' bench-raw.txt 2>/dev/null; true)
    if [ "$PLANNER_FAIL" -gt 0 ]; then
        echo "planner bench binaries failed (gating):" >&2
        grep -E '^!!! (cascades_test|expressions_test) bench binary exited' bench-raw.txt >&2
        exit 1
    fi

# Compare benchmark results: just bench-report old.txt new.txt
bench-report old new:
    bazelisk run //cmd/bench-report -- -old {{old}} -new {{new}}

# Run Go vs Java performance comparison benchmark.
# Run Go vs Java performance comparison benchmark
bench-compare:
    #!/usr/bin/env bash
    set -euo pipefail
    bazelisk build //conformance:conformance_test
    BAZEL_BIN=$(bazelisk info bazel-bin)
    # CONFORMANCE_RUN_BENCHMARK=1 un-skips the benchmark (it is Skip'd in the
    # normal merge gate — load-sensitive, doesn't belong there).
    CONFORMANCE_RUN_BENCHMARK=1 timeout 600 "$BAZEL_BIN/conformance/conformance_test_/conformance_test" \
        --ginkgo.focus='Performance Comparison' --ginkgo.v

# Regenerate Go wire types from FDB C++ headers (v5 composable-primitives generator).
# Two Bazel genrules: fdb_cmake_build (cached on FDB version) → generate_wire_types (cached on generator code).
generate-wire-types:
    #!/usr/bin/env bash
    set -euo pipefail
    bazelisk build //cmd/fdb-schema-extract:generate_wire_types
    BAZEL_BIN=$(bazelisk info bazel-bin)
    rm -f internal/fdbwire/types/*_generated.go
    tar xf "$BAZEL_BIN/cmd/fdb-schema-extract/wire_types.tar" -C internal/fdbwire/types/ --strip-components=1
    # The emitter writes compact Go; the committed files are gofmt'ed. Without
    # this step every regen shows pure-formatting churn.
    gofmt -w internal/fdbwire/types/*_generated.go
    just gazelle
    echo "Generated: $(ls internal/fdbwire/types/*_generated.go | wc -l) files"

# Run FDB binding tester (stack machine conformance via Bazel + testcontainers).
binding-test:
    bazelisk test //cmd/fdb-stacktester/bindingtester:bindingtester_test --test_output=streamed

# Binding tester stress: N seeds × M ops (report + logs → binding-stress-out/)
binding-stress runs="100" ops="1000":
    bazelisk run //cmd/fdb-binding-stress -- -seeds {{runs}} -ops {{ops}}

# Binding tester stress for a duration (e.g. 2h, 30m)
binding-stress-duration duration ops="1000":
    bazelisk run //cmd/fdb-binding-stress -- -duration {{duration}} -ops {{ops}}

# Directory layer binding stress: N seeds × M ops
binding-stress-directory runs="50" ops="500":
    bazelisk run //cmd/fdb-binding-stress -- -seeds {{runs}} -ops {{ops}} -test-name directory

# Generate HTML test report from the latest Bazel test run.
# Reads .bazel-bep.jsonl (produced automatically by every `just test` via .bazelrc).
# Builds the tool then runs it outside the sandbox (needs access to BEP + test.xml files).
report:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ ! -f .bazel-bep.jsonl ]; then
        echo "error: .bazel-bep.jsonl not found — run 'just test' first" >&2
        exit 1
    fi
    bazelisk build //cmd/test-report
    BAZEL_BIN=$(bazelisk info bazel-bin)
    "$BAZEL_BIN/cmd/test-report/test-report_/test-report" .bazel-bep.jsonl > test-report.html
    TOTAL=$(grep 'stat-total' test-report.html | grep -oP '>\K\d+(?=</span>)' || echo '?')
    echo "Report: test-report.html ($TOTAL tests)"

# Run tests with coverage and generate HTML report
coverage:
    #!/usr/bin/env bash
    set -euo pipefail
    # Coverage instruments a DIFFERENT build config; run it on a dedicated output_base so
    # it doesn't thrash the normal `just test` cache (and stays warm itself). The lcov is
    # read from that same base; the report TOOL builds normal-config on the default base.
    bazelisk --output_base={{cov_base}} coverage //... --combined_report=lcov
    LCOV=$(bazelisk --output_base={{cov_base}} info output_path)/_coverage/_coverage_report.dat
    bazelisk build //cmd/test-report
    BAZEL_BIN=$(bazelisk info bazel-bin)
    "$BAZEL_BIN/cmd/test-report/test-report_/test-report" -coverage "$LCOV" .bazel-bep.jsonl > test-report.html
    TOTAL=$(grep 'stat-total' test-report.html | grep -oP '>\K\d+(?=</span>)' || echo '?')
    COV=$(grep -oP 'Coverage</span></div>' test-report.html || true)
    COV_PCT=$(grep -oP 'style="color: #[0-9a-f]+">\K[0-9.]+%' test-report.html | head -1 || echo '?')
    echo "Report: test-report.html ($TOTAL tests, $COV_PCT coverage)"

# Run client tests with race detector. Uses a dedicated output_base ({{race_base}}) so it
# never thrashes (and is never thrashed by) the normal `just test` cache — the race cache
# stays warm, so re-runs are fast instead of a full instrumented recompile each time.
race:
    bazelisk --output_base={{race_base}} test //internal/fdbgo/client:client_test --@rules_go//go/config:race --test_timeout=300

# Run all tests with race detector. Dedicated output_base (see `race`). First run on a
# cold race cache recompiles instrumented (~3 min); subsequent runs are warm.
#
# TWO DIFFERENT RACE SETS EXIST. They are not meant to be equal, so do not
# "reconcile" them without reading why:
#
#   this recipe          client, fdb, recordlayer, chaos, conformance (+ corpora), cascades/...
#   ci.yml (PR gate)     relational/..., client, transport, fdb, cascades/...
#
# This recipe is the "everything heavy I can run locally" set — chaos and conformance are far
# too slow to gate a PR, while the PR gate instead carries relational/..., whose
# database/sql concurrency is the highest-yield race surface and which is too
# expensive to belong in a recipe developers run repeatedly.
#
# CONSEQUENCE, stated plainly: `just race-all` is NOT a pre-flight for the PR
# race gate. It does not race relational/..., so a green run here does not
# predict a green race job on the PR.
#
# Cascades was added to BOTH this recipe and the PR gate, as a WILDCARD so new
# planner subpackages are picked up instead of silently going unraced. It is
# CPU-only (no Docker, no FDB), so it is the cheap part of both. The
# run_sql / yamsql / fault-inject specs split out of conformance_test into
# conformance_corpora_test are raced wherever conformance_test is.
race-all:
    bazelisk --output_base={{race_base}} test //internal/fdbgo/client:client_test //pkg/recordlayer:recordlayer_test //pkg/fdbgo/fdb:fdb_test //internal/recordlayer/chaos:chaos_test //conformance:conformance_test //conformance:conformance_corpora_test //internal/recordlayer/query/plan/cascades/... --@rules_go//go/config:race --test_timeout=900

# Extended verification: full suite + race detector + bounded fuzz smoke.
# No CI lane runs active fuzzing; this recipe's smoke is the only routine one.
verify:
    #!/usr/bin/env bash
    set -euo pipefail
    echo "=== Build + lint + full test suite ==="
    just test-full
    # No target count in this label: race-all now ends in a wildcard, so any
    # hardcoded number is wrong the moment a planner subpackage is added. It was
    # already stale — "5" predated the cascades scope, which alone resolves to 7.
    echo "=== Race detector (see race-all: does NOT cover relational/..., unlike the PR gate) ==="
    just race-all
    echo "=== Fuzz smoke (6 targets, 10s each) ==="
    # Routed through //cmd/fuzzrun: Go's fuzz
    # coordinator intermittently reports a clean -fuzztime expiry as
    # "context deadline exceeded" (golang/go#72104). A shorter budget narrows that
    # window, it does not close it.
    bazelisk build //cmd/fuzzrun
    FUZZRUN=$(realpath "$(bazelisk cquery --output=files //cmd/fuzzrun 2>/dev/null | tail -1)")
    "$FUZZRUN" -label FuzzFastUnpack -- bazelisk run //pkg/recordlayer:recordlayer_test -- \
        -test.run='^$' -test.fuzz='^FuzzFastUnpack$' \
        -test.fuzzcachedir=/tmp/fuzz_verify -test.fuzztime=10s
    "$FUZZRUN" -label FuzzDeserializeBunch -- bazelisk run //pkg/recordlayer:recordlayer_test -- \
        -test.run='^$' -test.fuzz='^FuzzDeserializeBunch$' \
        -test.fuzzcachedir=/tmp/fuzz_verify -test.fuzztime=10s
    "$FUZZRUN" -label FuzzReadJavaObject -- bazelisk run //pkg/recordlayer:recordlayer_test -- \
        -test.run='^$' -test.fuzz='^FuzzReadJavaObject$' \
        -test.fuzzcachedir=/tmp/fuzz_verify -test.fuzztime=10s
    "$FUZZRUN" -label FuzzReadJCEKSEntries -- bazelisk run //pkg/recordlayer:recordlayer_test -- \
        -test.run='^$' -test.fuzz='^FuzzReadJCEKSEntries$' \
        -test.fuzzcachedir=/tmp/fuzz_verify -test.fuzztime=10s
    "$FUZZRUN" -label FuzzRYWCache -- bazelisk run //internal/fdbgo/client:client_test -- \
        -test.run='^$' -test.fuzz='^FuzzRYWCache$' \
        -test.fuzzcachedir=/tmp/fuzz_verify -test.fuzztime=10s
    # The ANTLR/AST expression walker differential: no FDB, seeded by the yamsql corpus.
    "$FUZZRUN" -label FuzzExprWalkers -- bazelisk run //internal/relational/query/expr/exprshadow:exprshadow_test -- \
        -test.run='^$' -test.fuzz='^FuzzExprWalkers$' \
        -test.fuzzcachedir=/tmp/fuzz_verify -test.fuzztime=10s
    echo "=== All verification passed ==="

# Refuse staged content that must never reach this repository, which is public:
# credentials, private keys, OpenTofu state, public host addresses, and the
# contents of this machine's secret files (cmd/secretscan). The pre-commit hook
# runs it first; CI runs it over every commit a change adds.
secret-scan:
    go run ./cmd/secretscan -staged

# Install pre-commit hook (secret scan + clean staged tree + fast Bazel/nogo lane)
install-hooks:
    #!/usr/bin/env bash
    set -euo pipefail
    # `.git` is a FILE in a linked worktree, not a directory, so a literal
    # `.git/hooks` path silently fails everywhere except the main checkout.
    # --git-common-dir resolves to the one hooks dir every worktree shares.
    hooks_dir="$(git rev-parse --git-common-dir)/hooks"
    mkdir -p "$hooks_dir"
    cat > "$hooks_dir/pre-commit" << 'HOOK'
    #!/usr/bin/env bash
    set -euo pipefail
    echo "Running pre-commit: just secret-scan && just test"

    # This repository is public: nothing that grants access may be committed (a
    # credential, a private key, OpenTofu state, a public host address, a secret
    # file's contents from this machine). First, so no later step runs before it.
    if ! just secret-scan; then
      echo "ERROR: the secret scan refused the staged content, or could not run (a tree"
      echo "  without the secret-scan recipe must merge master first). Nothing was committed."
      exit 1
    fi

    # This hook is per-clone state, and core.hooksPath is one absolute path SHARED
    # by every worktree — so any worktree, on any branch, overwrites it for all of
    # them by running `just install-hooks`. Nothing else keeps the installed text
    # and the recipe in agreement over time. Warn, never fail: a hook that refuses
    # to run because it disagrees with the tree is worse than one that says so.
    if [ -f justfile ]; then
      recipe_hook="$(sed -n "/<< 'HOOK'/,/^ *HOOK\$/p" justfile | sed '1d;$d;s/^    //')"
      if [ -n "$recipe_hook" ] && [ "$recipe_hook" != "$(cat "$0")" ]; then
        echo "WARNING: the installed pre-commit hook differs from this tree's install-hooks recipe."
        echo "  The hook is shared by every worktree, so another branch may have installed it."
        echo "  Run 'just install-hooks' from this tree to resync."
      fi
    fi

    # An untracked file still reaches the BUILD, but not the commit. Surfaced here
    # rather than left to `just build`, because a test file that is present on disk
    # and absent from its Bazel test target fails minutes later with a message
    # about the target, not about the file being uncommitted. BUILD.bazel is in
    # scope because gazelle creates one for a new package.
    untracked_go="$(git ls-files --others --exclude-standard -- '*.go' 'BUILD.bazel' '*.bzl' || true)"
    if [ -n "$untracked_go" ]; then
      echo "NOTE: untracked .go file(s) present — these are BUILT but will NOT be committed:"
      echo "$untracked_go" | sed 's/^/  /'
      echo "  If 'just test' fails below on a missing Bazel target, stage these and their"
      echo "  BUILD.bazel entries together — a test file in no test target fails the build."
    fi

    # Test the staged bytes, not uncommitted changes to tracked files.
    if ! git diff --quiet; then
      echo "ERROR: unstaged changes in tracked files. Stage the intended changes first."
      git diff --stat
      exit 1
    fi

    # Nogo runs during compilation. Codegen drift and the full suite are CI gates.
    just test
    HOOK
    chmod +x "$hooks_dir/pre-commit"
    echo "Pre-commit hook installed at $hooks_dir/pre-commit"

# Run a specific test with forced rebuild (no stale binary)
test-fresh target *args:
    bazelisk test {{target}} --cache_test_results=no {{args}}

# Regenerate the fdb.dev vanity-import module list (website/data/gomodules.yaml).
# Only NESTED Go modules need a stub page; the root module is covered by the go-import
# meta on / via Go's prefix walk. See scripts/gen-vanity-modules.sh.
vanity-modules:
    bash scripts/gen-vanity-modules.sh

# Run the fdb CLI from source.
# Example: `just fdb version` or `just fdb rl store info`.
fdb *args:
    bazelisk run //cmd/fdb -- {{args}}

# Measure consumer dependency counts and binary sizes across public entrypoints.
# Example: `just depbudget` or `just depbudget -mode=check -budget=cmd/depbudget/budget.json`.
depbudget *args:
    bazelisk run //cmd/depbudget -- {{args}}
