package rowdiff

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sort"
	"strings"
	"sync"

	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/embedded"
	"fdb.dev/internal/relational/relapi"
)

// execQuerier is satisfied by both *sql.DB and a pinned *sql.Conn, so RunCase
// can execute either against the pooled DB (no scan limit) or against a single
// connection configured with a per-statement scanned-rows limit (paging mode).
type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// OutcomeKind is the RFC-182 §4 typed classification. A seed resolves to
// exactly one kind; INFRA never masquerades as a soundness finding.
type OutcomeKind int

const (
	OutcomeOK OutcomeKind = iota
	OutcomeMismatch
	OutcomeInfra
)

// Mismatch is one confirmed row divergence, carrying everything needed to
// reproduce and pin it: the failure output IS the ready-to-paste scenario.
type Mismatch struct {
	Seed       uint64
	DDL        string
	InsertSQL  string
	SQL        string
	EngineRows []Row
	OracleRows []Row
	Detail     string
}

func (m *Mismatch) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d MISMATCH: %s\n", m.Seed, m.Detail)
	fmt.Fprintf(&b, "  query:  %s\n", m.SQL)
	fmt.Fprintf(&b, "  schema: %s\n", m.DDL)
	fmt.Fprintf(&b, "  setup:  %s\n", m.InsertSQL)
	fmt.Fprintf(&b, "  engine: %v\n", m.EngineRows)
	fmt.Fprintf(&b, "  oracle: %v\n", m.OracleRows)
	return b.String()
}

// SeedResult is one seed's outcome plus its plan-family telemetry.
type SeedResult struct {
	Seed       uint64
	Kind       OutcomeKind
	Mismatches []*Mismatch
	InfraErr   error
	Histogram  map[string]int // plan family → query count
	PlanErrors []string       // first few embedded-planner failures (diagnostics for the plan-error bucket)
	Declines   []string       // documented known-gap declines (RFC-182 §4), never silent
	Executed   int            // query×projection executions compared
}

// maxPlanErrorSamples caps PlanErrors so a systematically-broken planner
// doesn't balloon results while still leaving a diagnosable trail.
const maxPlanErrorSamples = 3

// RunSeed generates the seed's case, materializes it through the given
// sqldriver DB (which must already point at a database; RunSeed creates a
// seed-unique schema inside it), executes every query under every
// projection variant, and diffs each result against Oracle M.
//
// setupDB executes DDL (CREATE SCHEMA TEMPLATE / CREATE SCHEMA); dbPath is
// the database path the caller created (e.g. "/FRL/testdb_rowdiff");
// clusterFile connects the per-schema query DB.
func RunSeed(ctx context.Context, setupDB *sql.DB, dbPath, clusterFile string, seed uint64) *SeedResult {
	return RunCase(ctx, setupDB, dbPath, clusterFile, Generate(seed), fmt.Sprintf("rd%d", seed), 0)
}

// RunSeedWithOpener is RunSeed using openDB(schema) instead of sql.Open("fdbsql", ...).
func RunSeedWithOpener(ctx context.Context, setupDB *sql.DB, dbPath string, openDB func(schema string) (*sql.DB, error), seed uint64) *SeedResult {
	return RunCaseWithOpener(ctx, setupDB, dbPath, openDB, Generate(seed), fmt.Sprintf("rd%d", seed), 0)
}

// RunSeedPaged is RunSeed with a per-statement scanned-rows limit, forcing the
// engine to internally page every query. This exercises CONTINUATION SOUNDNESS
// generatively — resume across a scanned-rows page boundary must return exactly
// the rows a single-pass run does — the class BUG C (paginated DISTINCT
// re-admission) belonged to, which the un-paged sweep cannot reach.
func RunSeedPaged(ctx context.Context, setupDB *sql.DB, dbPath, clusterFile string, seed uint64, scanLimit int) *SeedResult {
	// "rp" (not "rd") schema/template namespace so a paged sweep can run
	// concurrently with the un-paged RunSeed sweep over the SAME seed range
	// without colliding on template names (templates are not database-scoped
	// here — the un-paged and paged smoke tests share the cluster).
	return RunCase(ctx, setupDB, dbPath, clusterFile, Generate(seed), fmt.Sprintf("rp%d", seed), scanLimit)
}

// RunCase is RunSeed for a pre-built case (template seeds use this). id
// must be unique per case within the database (it names the schema). scanLimit
// > 0 pins a single connection with OptExecutionScannedRowsLimit so every query
// internally pages (see RunSeedPaged); 0 uses the pooled DB unpaged.
func RunCase(ctx context.Context, setupDB *sql.DB, dbPath, clusterFile string, c *Case, id string, scanLimit int) *SeedResult {
	return runCase(ctx, setupDB, dbPath, clusterFile, nil, c, id, scanLimit)
}

// RunCaseWithOpener is RunCase using openDB(schema) instead of sql.Open("fdbsql", ...).
func RunCaseWithOpener(ctx context.Context, setupDB *sql.DB, dbPath string, openDB func(schema string) (*sql.DB, error), c *Case, id string, scanLimit int) *SeedResult {
	return runCase(ctx, setupDB, dbPath, "", openDB, c, id, scanLimit)
}

func runCase(ctx context.Context, setupDB *sql.DB, dbPath, clusterFile string, openDB func(schema string) (*sql.DB, error), c *Case, id string, scanLimit int) *SeedResult {
	res := &SeedResult{Seed: c.Seed, Histogram: map[string]int{}}
	ddl := c.DDL()

	qdbs, closeDB, infraErr := setupCaseQueries(ctx, setupDB, dbPath, clusterFile, openDB, ddl, id, scanLimit)
	if infraErr != nil {
		res.Kind = OutcomeInfra
		res.InfraErr = infraErr
		return res
	}
	defer closeDB()

	insertSQL := c.InsertSQL()
	if err := loadFixture(ctx, qdbs[0], insertSQL); err != nil {
		res.Kind = OutcomeInfra
		res.InfraErr = fmt.Errorf("insert: %w", err)
		return res
	}

	// The typed-plan checks below plan each statement a second time, purely
	// in memory and independently of the engine run. They are planned up
	// front on a worker pool and consumed in statement order, so the seed's
	// histogram, mismatches and their order are exactly the serial ones; the
	// engine queries stay serial on their (possibly pinned) connection.
	typed := planTypedConcurrently(c, ddl)
	execCtx, cancelExec := context.WithCancel(ctx)
	engine, wait := executeConcurrently(execCtx, c, qdbs)
	// Registered after the connection closes above, so these run BEFORE them:
	// an early (INFRA) return abandons the statements not yet consumed and
	// must not close a connection one of them is still using.
	defer wait()
	defer cancelExec()

	n := -1
	for _, q := range c.Queries {
		for _, projection := range c.ProjectionsFor(q) {
			sqlText := c.SQL(q, projection)
			n++

			recordTypedPlanChecks(res, typed[n], c.Seed, ddl, insertSQL, sqlText, q)

			if infraErr := checkEngineOutcome(res, c, q, projection, ddl, insertSQL, sqlText, scanLimit, engine[n]); infraErr != nil {
				res.InfraErr = infraErr
				return finalizeResult(res)
			}
		}
	}

	return finalizeResult(res)
}

func setupCaseQueries(ctx context.Context, setupDB *sql.DB, dbPath, clusterFile string, openDB func(schema string) (*sql.DB, error), ddl, id string, scanLimit int) ([]execQuerier, func(), error) {
	schemaName := id
	tmplName := id + "t"

	for _, stmt := range []string{
		fmt.Sprintf("CREATE SCHEMA TEMPLATE %s %s", tmplName, ddl),
		fmt.Sprintf("CREATE SCHEMA %s/%s WITH TEMPLATE %s", dbPath, schemaName, tmplName),
	} {
		if _, err := setupDB.ExecContext(ctx, stmt); err != nil {
			return nil, nil, fmt.Errorf("setup %q: %w", stmt, err)
		}
	}

	var db *sql.DB
	var err error
	if openDB != nil {
		db, err = openDB(strings.ToUpper(schemaName))
	} else {
		db, err = sql.Open("fdbsql", fmt.Sprintf("fdbsql://%s?cluster_file=%s&schema=%s&max_total_task_count=150000", strings.ToUpper(dbPath), clusterFile, strings.ToUpper(schemaName)))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open: %w", err)
	}

	var conns []*sql.Conn
	closeAll := func() {
		for i := len(conns) - 1; i >= 0; i-- {
			conns[i].Close()
		}
		db.Close()
	}

	// Paging mode: pin connections and give each a scanned-rows limit, so
	// every query below internally pages (a NEW Execute per page). The pooled
	// DB would hand out fresh unconfigured connections. Statements run on
	// up to execWorkers connections at once (see executeConcurrently).
	qdbs := make([]execQuerier, execWorkers)
	for i := range qdbs {
		qdbs[i] = db
	}
	if scanLimit > 0 {
		for i := range qdbs {
			conn, cerr := db.Conn(ctx)
			if cerr != nil {
				closeAll()
				return nil, nil, fmt.Errorf("pin conn: %w", cerr)
			}
			conns = append(conns, conn)
			if rerr := conn.Raw(func(dc any) error {
				ec, ok := dc.(*embedded.EmbeddedConnection)
				if !ok {
					return fmt.Errorf("driver conn is %T, want *embedded.EmbeddedConnection", dc)
				}
				return ec.SetOption(api.OptExecutionScannedRowsLimit, scanLimit)
			}); rerr != nil {
				closeAll()
				return nil, nil, fmt.Errorf("set scan limit: %w", rerr)
			}
			qdbs[i] = conn
		}
	}
	return qdbs, closeAll, nil
}

func recordTypedPlanChecks(res *SeedResult, tp *typedPlan, seed uint64, ddl, insertSQL, sqlText string, q Query) {
	// Plan-family telemetry from the TYPED plan tree (never EXPLAIN
	// text), via the embedded planner over the same DDL. Classified
	// per projection VARIANT: projection changes the winner even for
	// an identical WHERE (a star variant can fetch where the narrow
	// variant is covering), so star-only classification under-reports
	// executed families.
	if plan, planErr := tp.await(); planErr == nil {
		for _, fam := range classifyPlan(plan) {
			res.Histogram[fam]++
		}
		// Cost/ordering axis (RFC-182 / RFC-184 W1): the same typed plan
		// that feeds the family histogram is checked against invariants a
		// correct plan can never violate. A violation is a finding — the
		// row diff is blind to a plan that returns the right rows the
		// wrong way, which is exactly where the ordinal-binding bugs
		// lived. checkPlanCost is the spurious-sort (COST) invariant;
		// checkPlanOrdering is the redundant-sort (ORDERING) invariant —
		// a sort over an input a scan already orders.
		for _, v := range checkPlanCost(plan, q) {
			res.Mismatches = append(res.Mismatches, &Mismatch{
				Seed: seed, DDL: ddl, InsertSQL: insertSQL, SQL: sqlText,
				Detail: "cost/ordering: " + v,
			})
		}
		for _, v := range checkPlanOrdering(plan, q) {
			res.Mismatches = append(res.Mismatches, &Mismatch{
				Seed: seed, DDL: ddl, InsertSQL: insertSQL, SQL: sqlText,
				Detail: "ordering: " + v,
			})
		}
	} else {
		res.Histogram["plan-error"]++
		if len(res.PlanErrors) < maxPlanErrorSamples {
			res.PlanErrors = append(res.PlanErrors, fmt.Sprintf("%s: %v", sqlText, planErr))
		}
	}
}

func checkEngineOutcome(res *SeedResult, c *Case, q Query, projection []string, ddl, insertSQL, sqlText string, scanLimit int, er *engineResult) error {
	engineRows, cols, err := er.await()
	if err != nil {
		// RFC-182 §4: INFRA must never masquerade as a soundness
		// finding. A context/transport failure aborts the seed as
		// INFRA; every OTHER engine error stays a finding — P1
		// generates only supported shapes (§3), and widening the
		// INFRA class would open a suppression hole.
		if isInfraError(err) {
			return fmt.Errorf("query %q: %w", sqlText, err)
		}
		// An int64 SUM overflow: 22003 is the CORRECT engine outcome
		// for this data, so verify the oracle agrees it overflows
		// rather than counting the error as a divergence. If the
		// oracle does NOT overflow, the 22003 stays a finding.
		if strings.Contains(err.Error(), "22003") {
			if oracle, oErr := OracleRows(c, q, projection); oErr == nil && AggResultOverflows(oracle) {
				return nil
			}
		}
		// Under a deliberately tiny paging limit (scanLimit>0), a
		// scanned-records-limit error (54F01) is a RESOURCE limit, not a
		// soundness divergence: a high-scan query — e.g. a self-join
		// whose single inner probe scans more rows than the per-page
		// limit — legitimately cannot complete and cannot checkpoint
		// mid-probe. Verified sound at a larger limit (seed 700032's
		// self-joins match the Oracle at scanLimit=200). Record it (never
		// silent) and skip — the query is INCONCLUSIVE for soundness
		// under this limit, not wrong. In un-paged mode (scanLimit==0) a
		// 54F01 stays a finding.
		if scanLimit > 0 && strings.Contains(err.Error(), "54F01") {
			res.Declines = append(res.Declines,
				fmt.Sprintf("scan-limited @%d (resource limit, not a divergence): %s", scanLimit, sqlText))
			return nil
		}
		if gap := matchKnownGap(sqlText, err); gap != nil {
			// DECLINE, not a finding: a documented limitation with a
			// live pin. Recorded (never silent) so the rate stays
			// visible and a growing bucket is noticed.
			res.Declines = append(res.Declines,
				fmt.Sprintf("%s [pin: %s]: %s", gap.name, gap.pin, sqlText))
			return nil
		}
		res.Mismatches = append(res.Mismatches, &Mismatch{
			Seed: c.Seed, DDL: ddl, InsertSQL: insertSQL, SQL: sqlText,
			Detail: fmt.Sprintf("engine error: %v", err),
		})
		return nil
	}
	oracle, err := OracleRows(c, q, projection)
	if err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	res.Executed++
	if detail := diffRows(engineRows, cols, oracle, q); detail != "" {
		res.Mismatches = append(res.Mismatches, &Mismatch{
			Seed: c.Seed, DDL: ddl, InsertSQL: insertSQL, SQL: sqlText,
			EngineRows: engineRows, OracleRows: oracle, Detail: detail,
		})
	}
	return nil
}

// typedPlan is one statement's in-memory physical plan, filled by a worker.
type typedPlan struct {
	done chan struct{}
	plan plans.RecordQueryPlan
	err  error
}

func (p *typedPlan) await() (plans.RecordQueryPlan, error) {
	<-p.done
	return p.plan, p.err
}

// planTypedConcurrently starts PlanPhysicalForTest for every (query,
// projection) statement of c, in RunCase's iteration order, on up to four
// goroutines (sweeps already run several seeds at once). Callers that return early leave the remaining
// workers to finish on their own; they touch nothing but their own slot.
func planTypedConcurrently(c *Case, ddl string) []*typedPlan {
	var out []*typedPlan
	var sqls []string
	for _, q := range c.Queries {
		for _, projection := range c.ProjectionsFor(q) {
			sqls = append(sqls, c.SQL(q, projection))
			out = append(out, &typedPlan{done: make(chan struct{})})
		}
	}
	sem := make(chan struct{}, Concurrency())
	go func() {
		for i, sqlText := range sqls {
			sem <- struct{}{}
			go func(p *typedPlan, sqlText string) {
				defer func() { <-sem }()
				defer close(p.done)
				p.plan, p.err = embedded.PlanPhysicalForTest(sqlText, ddl, nil)
			}(out[i], sqlText)
		}
	}()
	return out
}

// Concurrency is how many things a sweep does at once at each level: cases
// (seeds), one case's statements (on that many connections) and its typed
// plans. The levels nest, so each gets the square root of GOMAXPROCS (rounded
// up) and together they fill the cores: 2 per level on 4 vCPUs, 5 on 24.
//
// This used to be capped (a sixth of the cores, at most 4, serial on 4 vCPUs)
// because concurrent seeds' fixture INSERTs outran FDB's 5 s transaction limit
// and came back INFRA. loadFixture now retries exactly that outcome, so the cap
// no longer guards anything.
func Concurrency() int {
	n := 1
	for n*n < runtime.GOMAXPROCS(0) {
		n++
	}
	return n
}

// fixtureLoadAttempts bounds loadFixture's replays of a lost window.
const fixtureLoadAttempts = 5

// loadFixture runs a seed's fixture INSERT in an explicit transaction and
// replays it when, and only when, the transaction outlived FDB's MVCC window
// (api.IsTransactionTimeLimit): such a transaction committed nothing, so the
// replay cannot duplicate a row. Any other error, including an unknown commit
// result, is returned as is. This is the rule javacorpus's private fixtures
// already use for the same load-under-contention failure.
func loadFixture(ctx context.Context, db execQuerier, insertSQL string) error {
	var err error
	for attempt := 1; attempt <= fixtureLoadAttempts; attempt++ {
		var tx *sql.Tx
		if tx, err = db.BeginTx(ctx, nil); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, insertSQL); err == nil {
			err = tx.Commit()
		} else {
			err = errors.Join(err, tx.Rollback())
		}
		if err == nil || !api.IsTransactionTimeLimit(err) {
			return err
		}
	}
	return fmt.Errorf("fixture lost its transaction window %d times: %w", fixtureLoadAttempts, err)
}

// execWorkers is how many of a seed's statements run on the engine at once.
var execWorkers = Concurrency()

// engineResult is one statement's engine rows, filled by a worker.
type engineResult struct {
	done chan struct{}
	rows []Row
	cols []string
	err  error
}

func (r *engineResult) await() ([]Row, []string, error) {
	<-r.done
	return r.rows, r.cols, r.err
}

// executeConcurrently runs every (query, projection) statement of c through
// the engine, in RunCase's iteration order, one worker per querier in qdbs.
// The statements are read-only over the already-committed fixture, so their
// answers do not depend on which connection or in which order they run; the
// caller consumes them in statement order. Cancelling ctx stops handing out
// statements and resolves the rest with ctx's error; wait blocks until every
// worker is done with its connection.
func executeConcurrently(ctx context.Context, c *Case, qdbs []execQuerier) (out []*engineResult, wait func()) {
	var sqls []string
	for _, q := range c.Queries {
		for _, projection := range c.ProjectionsFor(q) {
			sqls = append(sqls, c.SQL(q, projection))
			out = append(out, &engineResult{done: make(chan struct{})})
		}
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for _, qdb := range qdbs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				r := out[i]
				r.rows, r.cols, r.err = queryRows(ctx, qdb, sqls[i])
				close(r.done)
			}
		}()
	}
	go func() {
		defer close(next)
		for i := range sqls {
			select {
			case next <- i:
			case <-ctx.Done():
				// The caller awaits every statement in order, so the ones
				// never handed out are resolved with the context's error
				// rather than left open (a hang).
				for _, r := range out[i:] {
					r.err = ctx.Err()
					close(r.done)
				}
				return
			}
		}
	}()
	return out, wg.Wait
}

// finalizeResult resolves the seed's single Kind with MISMATCH precedence:
// a confirmed soundness finding must never be masked by a later infra
// failure on the same seed (both reporters print InfraErr independently of
// Kind, so the infra evidence still surfaces).
func finalizeResult(res *SeedResult) *SeedResult {
	switch {
	case len(res.Mismatches) > 0:
		res.Kind = OutcomeMismatch
	case res.InfraErr != nil:
		res.Kind = OutcomeInfra
	default:
		res.Kind = OutcomeOK
	}
	return res
}

// queryRows executes and decodes to []Row keyed by UPPER-CASE column name.
func queryRows(ctx context.Context, db execQuerier, sqlText string) ([]Row, []string, error) {
	rows, err := db.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	upper := make([]string, len(cols))
	for i, c := range cols {
		upper[i] = strings.ToUpper(c)
	}
	var out []Row
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		r := make(Row, len(cols))
		for i, name := range upper {
			r[name] = normalizeDriverValue(vals[i])
		}
		out = append(out, r)
	}
	return out, upper, rows.Err()
}

// knownGap is one documented engine limitation the harness is allowed to
// classify as DECLINE instead of MISMATCH (RFC-182 §4). Membership is
// deliberately expensive to obtain: every entry needs a LIVE PIN that fails
// the day the limitation lifts, and a TODO.md entry — otherwise this list
// becomes the suppression hole §4 warns about.
type knownGap struct {
	name    string
	pin     string // the live test that goes red when the gap closes
	matches func(sqlText string, err error) bool
}

// knownGaps is the whole ledger. Keep it SHORT and each entry NARROW: an
// over-broad matcher silently converts real findings into declines.
//
// An empty ledger is the GOAL STATE, and the ledger is now EMPTY: every
// generative divergence the harness has surfaced has been root-caused and
// fixed. Two entries were retired once their root causes landed:
//
//   - LEFT-OUTER-PK-join multi-leg source-relative ordinal: an InJoin/InUnion
//     (the lowering of `… IN (…)`) is now a row-layout-preserving passthrough in
//     unwrapToJoinPlan, so an in-memory sort's source-relative key resolves
//     through the join's leg windows. Regression:
//     TestFDB_LeftJoinPkOrdinal_InJoinSortRegression.
//   - 3-way shared-column ordinal: ValueIndexScanMatchCandidate's fetch
//     TranslateValueFunction now PRESERVES the baked ordinal when pushing a
//     predicate below the index Fetch (it was dropping it → a lazy reference
//     that died loud when evaluated as a residual). Regression:
//     TestFDB_ThreeWaySharedColOrdinal_Regression.
//
// Re-adding an entry is deliberately expensive: it needs a LIVE PIN that fails
// the day the limitation lifts, and a TODO.md entry — otherwise this list
// becomes the suppression hole §4 warns about.
var knownGaps = []knownGap{}

// matchKnownGap returns the ledger entry covering this failure, or nil.
func matchKnownGap(sqlText string, err error) *knownGap {
	return matchGapIn(knownGaps, sqlText, err)
}

// matchGapIn is matchKnownGap over an explicit ledger. Split out so the
// narrowness test can inject entries: with the production ledger empty,
// asserting against it would pass vacuously and stop guarding the
// suppression hole the moment someone adds a real entry.
func matchGapIn(ledger []knownGap, sqlText string, err error) *knownGap {
	for i := range ledger {
		if ledger[i].matches(sqlText, err) {
			return &ledger[i]
		}
	}
	return nil
}

// isInfraError classifies the KNOWN transport/context failure signatures as
// infrastructure. The set is deliberately narrow: an unrecognized error is a
// finding, so a genuine engine defect can never hide behind the INFRA class.
func isInfraError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, driver.ErrBadConn) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func normalizeDriverValue(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	default:
		return v
	}
}

// diffRows compares engine output against the oracle's FULL result multiset
// (the oracle never applies LIMIT):
//   - no LIMIT: multiset equality; with ORDER BY additionally the exact
//     sequence (generated sort keys are ID-suffixed total orders).
//   - LIMIT k (RFC-182 §3): the correct answer is a SET of valid results —
//     the engine must return exactly min(k, |oracle|) rows; with ORDER BY
//     they must equal the oracle's prefix of that length (total order makes
//     the tie-straddle rule degenerate to an exact prefix); without ORDER BY
//     any sub-multiset of the oracle of that size is valid.
//
// Returns "" when valid, else a human-readable divergence description.
func diffRows(engine []Row, cols []string, oracle []Row, q Query) string {
	keyOf := func(r Row) string {
		parts := make([]string, 0, len(cols))
		for _, c := range cols {
			parts = append(parts, fmt.Sprintf("%s=%v(%T)", c, r[c], r[c]))
		}
		return strings.Join(parts, "|")
	}

	// OFFSET is generated only alongside a total ORDER BY, so the skipped
	// prefix is well-defined: drop it from the oracle before comparing.
	if q.Offset > 0 {
		if q.Offset >= len(oracle) {
			oracle = nil
		} else {
			oracle = oracle[q.Offset:]
		}
	}

	want := len(oracle)
	if q.Limit > 0 && q.Limit < want {
		want = q.Limit
	}
	if len(engine) != want {
		return fmt.Sprintf("row count: engine %d, oracle expects %d (|M|=%d, limit=%d)",
			len(engine), want, len(oracle), q.Limit)
	}

	if len(q.OrderBy) > 0 {
		// Ordered: exact prefix of the oracle's total order.
		for i := range engine {
			if keyOf(engine[i]) != keyOf(oracle[i]) {
				return fmt.Sprintf("ordered row %d differs: engine %s, oracle %s", i, keyOf(engine[i]), keyOf(oracle[i]))
			}
		}
		return ""
	}

	e := make([]string, 0, len(engine))
	o := make([]string, 0, len(oracle))
	for i := range engine {
		e = append(e, keyOf(engine[i]))
	}
	for i := range oracle {
		o = append(o, keyOf(oracle[i]))
	}
	sort.Strings(e)
	sort.Strings(o)

	if q.Limit > 0 && len(oracle) > want {
		// Sub-multiset membership: every engine row must be consumable from
		// the oracle multiset.
		oi := 0
		for _, ek := range e {
			for oi < len(o) && o[oi] < ek {
				oi++
			}
			if oi >= len(o) || o[oi] != ek {
				return fmt.Sprintf("LIMIT sub-multiset violation: engine row %s not in oracle result", ek)
			}
			oi++
		}
		return ""
	}

	for i := range e {
		if e[i] != o[i] {
			return fmt.Sprintf("multiset differs at sorted position %d: engine %s, oracle %s", i, e[i], o[i])
		}
	}
	return ""
}

// classifyPlan buckets a typed plan tree into RFC-182 §5 plan families.
func classifyPlan(p plans.RecordQueryPlan) []string {
	fams := map[string]bool{}
	var sawIndex, sawFilter bool
	var walk func(plans.RecordQueryPlan)
	walk = func(p plans.RecordQueryPlan) {
		if p == nil {
			return
		}
		switch p.(type) {
		case *plans.RecordQueryScanPlan:
			fams["FullScan"] = true
		case *plans.RecordQueryIndexPlan:
			sawIndex = true
			fams["IndexScan"] = true
		case *plans.RecordQueryCoveringIndexPlan:
			// A leaf: its inner index plan is a FIELD, so the walk below never
			// reaches it and this arm is the only place the family is recorded.
			sawIndex = true
			fams["Covering"] = true
		case *plans.RecordQueryIntersectionPlan:
			fams["Intersection"] = true
		case *plans.RecordQueryMultiIntersectionOnValuesPlan:
			fams["Intersection"] = true
		case *plans.RecordQueryUnionPlan, *plans.RecordQueryUnorderedUnionPlan,
			*plans.RecordQueryMergeSortUnionPlan, *plans.RecordQueryInUnionPlan:
			fams["Union"] = true
		case *plans.RecordQueryPredicatesFilterPlan:
			sawFilter = true
		case *plans.RecordQueryInJoinPlan:
			fams["InJoin"] = true
		case *plans.RecordQueryFlatMapPlan:
			// The join family. Without this arm a join reported only as
			// IndexScan+residual, so the histogram — the RFC's coverage
			// evidence — could not tell a real index-nested-loop from a
			// degenerate scan, and a regression to the latter was invisible.
			fams["Join"] = true
		case *plans.RecordQueryNestedLoopJoinPlan:
			fams["Join"] = true
		case *plans.RecordQueryInMemorySortPlan:
			fams["Sort"] = true
		}
		for _, child := range p.GetChildren() {
			walk(child)
		}
	}
	walk(p)
	if sawIndex && sawFilter {
		fams["IndexScan+residual"] = true
	}
	out := make([]string, 0, len(fams))
	for f := range fams {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}
