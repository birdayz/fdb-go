// sql-diff-stress is the RFC-182 generative row-soundness differential
// stress binary: seeded random (schema, data, query) cases executed through
// the full production SQL path against a real FDB testcontainer, rows
// diffed against the in-memory brute-force oracle (Oracle M).
//
// Reproduce a failing seed:
//
//	bazelisk run //cmd/sql-diff-stress -- -seeds 1 -seed-start NNN
//
// Exit codes (RFC-182 §4/§6 typed outcomes): 0 = all seeds OK,
// 1 = at least one MISMATCH (soundness finding), 2 = INFRA failure.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"fdb.dev/internal/relational/conformance/rowdiff"
	"fdb.dev/internal/relational/relapi"
	foundationdbtc "fdb.dev/pkg/testcontainers/foundationdb"

	"fdb.dev/pkg/relational/sqldriver"
)

func main() {
	seeds := flag.Uint64("seeds", 100, "number of seeds to run")
	seedStart := flag.Uint64("seed-start", 1, "first seed number")
	templates := flag.Bool("templates", true, "also run the directed template seeds (per-family hard gate)")
	flag.Parse()

	os.Exit(run(*seeds, *seedStart, *templates))
}

func run(seeds, seedStart uint64, templates bool) (code int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	container, err := foundationdbtc.Run(ctx, "")
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: FDB container: %v\n", err)
		return 2
	}
	defer func() {
		if err := foundationdbtc.Terminate(context.Background(), container); err != nil {
			fmt.Fprintf(os.Stderr, "INFRA: %v\n", err)
			if code == 0 {
				code = 2
			}
		}
	}()

	ctx = context.Background()
	clusterContent, err := container.ClusterFile(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: cluster file: %v\n", err)
		return 2
	}
	tmp, err := os.CreateTemp("", "sql-diff-stress-*.cluster")
	if err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: temp file: %v\n", err)
		return 2
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(clusterContent); err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: write cluster file: %v\n", err)
		return 2
	}
	tmp.Close()
	clusterFile := tmp.Name()

	const dbPath = "/FRL/sqldiffstress"
	engine, err := sqldriver.NewEngine(sqldriver.EngineConfig{
		ClusterFile: clusterFile,
		Domains:     []string{"FRL"},
		Limits:      sqldriver.UnboundedJavaCompatLimits(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: engine: %v\n", err)
		return 2
	}
	defer engine.Close()
	setup, err := engine.OpenDB(strings.ToUpper(dbPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: open: %v\n", err)
		return 2
	}
	defer setup.Close()
	openSchemaDB := func(schema string) (*sql.DB, error) {
		return engine.OpenDB(strings.ToUpper(dbPath),
			sqldriver.WithSchema(strings.ToUpper(schema)),
			sqldriver.WithOptions(api.NoOptions().With(api.OptMaxTotalTaskCount, int(150000))))
	}
	if _, err := setup.ExecContext(ctx, "CREATE DATABASE "+dbPath); err != nil {
		fmt.Fprintf(os.Stderr, "INFRA: create database: %v\n", err)
		return 2
	}

	start := time.Now()
	tally := &stressTally{histogram: map[string]int{}}

	if templates {
		tally.runTemplates(ctx, setup, dbPath, openSchemaDB)
	}
	tally.runSeeds(ctx, setup, dbPath, openSchemaDB, seeds, seedStart)

	return tally.summarize(start, seeds, seedStart)
}

type stressTally struct {
	histogram                             map[string]int
	executed, mismatches, infra, declines int
}

func (t *stressTally) report(label string, res *rowdiff.SeedResult) {
	t.executed += res.Executed
	for fam, n := range res.Histogram {
		t.histogram[fam] += n
	}
	for _, pe := range res.PlanErrors {
		fmt.Fprintf(os.Stderr, "%s plan-error: %s\n", label, pe)
	}
	t.declines += len(res.Declines)
	for _, d := range res.Declines {
		fmt.Fprintf(os.Stderr, "%s DECLINE: %s\n", label, d)
	}
	// Report each dimension independently of Kind: a seed can hold
	// confirmed mismatches AND a later infra failure (mismatch takes
	// Kind precedence; the infra evidence must still surface and count).
	if res.InfraErr != nil {
		t.infra++
		fmt.Fprintf(os.Stderr, "%s INFRA: %v\n", label, res.InfraErr)
	}
	t.mismatches += len(res.Mismatches)
	for _, m := range res.Mismatches {
		fmt.Fprintf(os.Stderr, "%s", m.String())
	}
}

func (t *stressTally) runTemplates(ctx context.Context, setup *sql.DB, dbPath string, openSchemaDB func(string) (*sql.DB, error)) {
	for _, tpl := range rowdiff.Templates() {
		if err := rowdiff.CheckTemplateFamily(tpl); err != nil {
			t.mismatches++
			fmt.Fprintf(os.Stderr, "template family gate: %v\n", err)
			continue
		}
		t.report("template "+tpl.Name,
			rowdiff.RunCaseWithOpener(ctx, setup, dbPath, openSchemaDB, tpl.Case, "tpl"+tpl.Name, 0))
	}
}

func (t *stressTally) runSeeds(ctx context.Context, setup *sql.DB, dbPath string, openSchemaDB func(string) (*sql.DB, error), seeds, seedStart uint64) {
	for seed := seedStart; seed < seedStart+seeds; seed++ {
		t.report(fmt.Sprintf("seed %d", seed),
			rowdiff.RunSeedWithOpener(ctx, setup, dbPath, openSchemaDB, seed))
		if (seed-seedStart+1)%100 == 0 {
			fmt.Printf("... %d/%d seeds, %d comparisons, %d mismatches\n",
				seed-seedStart+1, seeds, t.executed, t.mismatches)
		}
	}
}

func (t *stressTally) summarize(start time.Time, seeds, seedStart uint64) int {
	elapsed := time.Since(start)
	fmt.Printf("sql-diff-stress: %d seeds (start %d), %d comparisons in %s (%.1f seeds/s)\n",
		seeds, seedStart, t.executed, elapsed.Round(time.Millisecond),
		float64(seeds)/elapsed.Seconds())
	fmt.Printf("plan-family histogram: %v\n", t.histogram)
	fmt.Printf("outcomes: %d mismatches, %d infra, %d known-gap declines\n", t.mismatches, t.infra, t.declines)

	switch {
	case t.mismatches > 0:
		return 1
	case t.infra > 0:
		return 2
	}
	return 0
}
