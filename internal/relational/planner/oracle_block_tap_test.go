package planner

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/logical"
)

// oracleBlockKey identifies a code-point span in the full parsed stream.
// Tap fixtures must plan without SQL rewrites that change that stream.
type oracleBlockKey struct {
	sql  string
	span cpSpan
}

func oracleKeyOfBlock(block *antlrgen.SimpleTableContext) (oracleBlockKey, bool) {
	if block == nil {
		return oracleBlockKey{}, false
	}
	span, ok := spanOfCtx(block)
	if !ok {
		return oracleBlockKey{}, false
	}
	sql, ok := exprshadow.TextOf(block)
	return oracleBlockKey{sql, span}, ok
}

func onlyOracleBlock(t *testing.T, root antlrgen.IRootContext) *antlrgen.SimpleTableContext {
	t.Helper()
	blocks := simpleTablesOf(root)
	if len(blocks) != 1 {
		t.Fatalf("want one oracle block, got %d", len(blocks))
	}
	return blocks[0]
}

func oracleFixtureKey(t *testing.T, sql string) oracleBlockKey {
	t.Helper()
	root := parseStatementForTest(t, sql)
	return requireOracleBlockKey(t, sql, onlyOracleBlock(t, root))
}

func requireOracleBlockKey(t *testing.T, sql string, block *antlrgen.SimpleTableContext) oracleBlockKey {
	t.Helper()
	key, ok := oracleKeyOfBlock(block)
	if !ok || key.sql != sql {
		t.Fatalf("%q: the fixture has no exact source block", sql)
	}
	return key
}

type oracleBlockTap[T any] struct {
	sample T
	hits   int
}

// oracleBlockTaps are accessed under the owning oracle's mutex.
type oracleBlockTaps[T any] map[oracleBlockKey]*oracleBlockTap[T]

func (taps *oracleBlockTaps[T]) register(key oracleBlockKey) error {
	if _, exists := (*taps)[key]; exists {
		return fmt.Errorf("a tap for %q at %v is already registered", key.sql, key.span)
	}
	if *taps == nil {
		*taps = make(oracleBlockTaps[T])
	}
	(*taps)[key] = &oracleBlockTap[T]{}
	return nil
}

// observe counts every hit, but only the first may write the capture slot.
func (taps oracleBlockTaps[T]) observe(block *antlrgen.SimpleTableContext) *T {
	if len(taps) != 0 {
		if key, ok := oracleKeyOfBlock(block); ok {
			if tap := taps[key]; tap != nil {
				tap.hits++
				if tap.hits == 1 {
					return &tap.sample
				}
			}
		}
	}
	return nil
}

func captureOracleBlock[T any](mu *sync.Mutex, taps *oracleBlockTaps[T], key oracleBlockKey, run func() error, check func(*T, error) error) (*T, error) {
	mu.Lock()
	err := taps.register(key)
	registered := (*taps)[key]
	mu.Unlock()
	if err != nil {
		return nil, err
	}
	// End the capture before checking the sample, even if run exits the goroutine.
	var tap oracleBlockTap[T]
	planErr := func() error {
		defer func() {
			mu.Lock()
			tap = *registered
			delete(*taps, key)
			mu.Unlock()
		}()
		return run()
	}()
	if tap.hits != 1 {
		return nil, errors.Join(fmt.Errorf("%q: oracle tap saw %d observations, want exactly 1", key.sql, tap.hits), planErr)
	}
	if err := check(&tap.sample, planErr); err != nil {
		return nil, fmt.Errorf("%q: %w", key.sql, err)
	}
	return &tap.sample, nil
}

func planOracleSQL(sql string) error {
	_, err := PlanPhysicalForTestWithArgs(sql, rewriteDDL, nil, nil, nil, nil)
	return err
}

// These live capture tests are serial because other oracle tests also use the fixture SQL.
func TestListOracleTapIgnoresPlannedDecoys(t *testing.T) {
	const positions = "SELECT f AS oracle_p, g FROM w GROUP BY 1, 2"
	const computed = "SELECT f AS oracle_s1, g + 1 FROM w"
	for _, tc := range []struct {
		name, sql, decoy, shape string
		inner, sameSpan         bool
	}{
		{"same alias", positions, "SELECT f + 1 AS oracle_p, g FROM w ORDER BY 2", "a group by position", false, false},
		{"alias prefix", computed, "SELECT f AS oracle_s10 FROM w ORDER BY f + 1", "a computed item", false, false},
		{"SQL suffix", computed, computed + " ORDER BY f", "a computed item", false, false},
		{"identical embedded block", computed, "SELECT * FROM (" + computed + ") AS d", "a computed item", true, false},
		{"same span different SQL", positions, positions + " -- é", "a group by position", false, true},
	} {
		checkOracleDecoyRegistration(t, tc.name, func(t *testing.T, tapDecoy bool) {
			key := oracleFixtureKey(t, tc.sql)
			decoyKey := oracleDecoyKey(t, tc.decoy, tc.inner)
			requireOracleDecoySeparation(t, key, decoyKey, tc.sameSpan)
			b, err := listJudge.capture(key, func() error {
				// A late planning error does not disqualify an agreeing classification.
				if !tapDecoy {
					if err := planOracleSQL(tc.decoy); err != nil {
						t.Fatalf("unregistered decoy did not plan: %v", err)
					}
					return planOracleSQL(tc.sql)
				}
				planErr := planOracleSQL(tc.sql)
				decoy, err := listJudge.capture(decoyKey, func() error { return planOracleSQL(tc.decoy) })
				if err != nil {
					t.Fatalf("decoy was not classified: %v", err)
				}
				requireObservedBlock(t, decoy.simpleTable, decoyKey)
				return planErr
			})
			if err != nil {
				t.Fatal(err)
			}
			requireObservedBlock(t, b.simpleTable, key)
			if !listShapes(b.got, b.gotErr)[tc.shape] || !listShapes(b.want, b.wantErr)[tc.shape] {
				t.Errorf("the captured target lacks shape %q", tc.shape)
			}
		})
	}
}

func TestSortOracleTapIgnoresPlannedDecoys(t *testing.T) {
	const sql = "SELECT f + 1 AS tap_target_z, g FROM w ORDER BY 2"
	for _, tc := range []struct {
		name, decoy     string
		inner, sameSpan bool
		dir             logical.SortDir
	}{
		{"SQL suffix", sql + " DESC", false, false, logical.SortDesc},
		{"identical embedded block", "SELECT * FROM (" + sql + ") AS d", true, false, logical.SortAsc},
		{"same span different SQL", sql + " -- é", false, true, logical.SortAsc},
	} {
		checkOracleDecoyRegistration(t, tc.name, func(t *testing.T, tapDecoy bool) {
			key := oracleFixtureKey(t, sql)
			decoyKey := oracleDecoyKey(t, tc.decoy, tc.inner)
			requireOracleDecoySeparation(t, key, decoyKey, tc.sameSpan)
			b, err := sortJudge.capture(key, func() error {
				if !tapDecoy {
					if err := planOracleSQL(tc.decoy); err != nil {
						t.Fatalf("unregistered decoy did not plan: %v", err)
					}
					return planOracleSQL(sql)
				}
				if err := planOracleSQL(sql); err != nil {
					t.Fatalf("target did not plan: %v", err)
				}
				decoy, err := sortJudge.capture(decoyKey, func() error { return planOracleSQL(tc.decoy) })
				if err != nil {
					t.Fatalf("decoy sort was not bound: %v", err)
				}
				requireObservedBlock(t, decoy.sq.block.ctx, decoyKey)
				if len(decoy.after) != 1 || decoy.after[0].Dir != tc.dir {
					t.Fatalf("decoy keys: %v, want one %v key", decoy.after, tc.dir)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			requireObservedBlock(t, b.sq.block.ctx, key)
			if len(b.after) != 1 || b.after[0].Dir != logical.SortAsc {
				t.Errorf("target keys: %v, want one ASC key", b.after)
			}
		})
	}
}

// Test whether an exact-key miss can steal the empty target tap, separately from
// the control with both taps live.
func checkOracleDecoyRegistration(t *testing.T, name string, check func(*testing.T, bool)) {
	t.Run(name, func(t *testing.T) {
		t.Run("unregistered decoy", func(t *testing.T) { check(t, false) })
		t.Run("registered decoy", func(t *testing.T) { check(t, true) })
	})
}

func oracleDecoyKey(t *testing.T, sql string, inner bool) oracleBlockKey {
	t.Helper()
	if !inner {
		return oracleFixtureKey(t, sql)
	}
	blocks := simpleTablesOf(parseStatementForTest(t, sql))
	if len(blocks) != 2 {
		t.Fatalf("%q: want outer and inner blocks, got %d", sql, len(blocks))
	}
	return requireOracleBlockKey(t, sql, blocks[1])
}

func requireOracleDecoySeparation(t *testing.T, target, decoy oracleBlockKey, sameSpan bool) {
	t.Helper()
	if target.sql == decoy.sql || (target.span == decoy.span) != sameSpan {
		t.Fatalf("target %v and decoy %v must differ in source (same span: %t)", target, decoy, sameSpan)
	}
}

func requireObservedBlock(t *testing.T, block *antlrgen.SimpleTableContext, want oracleBlockKey) {
	t.Helper()
	if got, ok := oracleKeyOfBlock(block); !ok || got != want {
		t.Fatalf("captured %v, want %v", got, want)
	}
}

func TestOracleBlockTapUsesCodePointSpans(t *testing.T) {
	const sql = "/*é*/ SELECT f FROM w UNION ALL SELECT f FROM w"
	blocks := simpleTablesOf(parseStatementForTest(t, sql))
	if len(blocks) != 2 || canonicalTextOf(blocks[0]) != canonicalTextOf(blocks[1]) {
		t.Fatalf("want two blocks with identical text, got %d blocks", len(blocks))
	}
	left, right := oracleBlockKey{sql, cpSpan{6, 21}}, oracleBlockKey{sql, cpSpan{32, 47}}
	requireObservedBlock(t, blocks[0], left)
	requireObservedBlock(t, blocks[1], right)
	b, err := listJudge.capture(left, func() error {
		r, err := listJudge.capture(right, func() error { return planOracleSQL(sql) })
		if err != nil {
			t.Fatal(err)
		}
		requireObservedBlock(t, r.simpleTable, right)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requireObservedBlock(t, b.simpleTable, left)
}

func TestOracleBlockTapRequiresExactlyOnePlannedObservation(t *testing.T) {
	const sql = "SELECT f, g FROM w ORDER BY f"
	t.Run("list", func(t *testing.T) {
		checkTapMultiplicity(t, sql, &listJudge.mu, &listJudge.taps, listJudge.capture)
	})
	t.Run("sort", func(t *testing.T) {
		checkTapMultiplicity(t, sql, &sortJudge.mu, &sortJudge.taps, sortJudge.capture)
	})
}

func checkTapMultiplicity[T any](t *testing.T, sql string, mu *sync.Mutex, taps *oracleBlockTaps[T], capture func(oracleBlockKey, func() error) (*T, error)) {
	t.Helper()
	key := oracleFixtureKey(t, sql)
	plan := func() error {
		if err := planOracleSQL(sql); err != nil {
			t.Fatalf("target did not plan: %v", err)
		}
		return nil
	}
	b, err := capture(key, func() error {
		plan()
		mu.Lock()
		first := (*taps)[key]
		firstHits := 0
		if first != nil {
			firstHits = first.hits
		}
		mu.Unlock()
		if firstHits != 1 {
			t.Fatalf("the first real plan gave %d hits, want 1", firstHits)
		}
		dup, err := capture(key, func() error { t.Fatal("a duplicate registration ran the plan"); return nil })
		if dup != nil || err == nil || !strings.Contains(err.Error(), "already registered") {
			t.Fatalf("duplicate registration returned %v, %v", dup, err)
		}
		mu.Lock()
		preserved := (*taps)[key] == first
		mu.Unlock()
		if !preserved {
			t.Fatal("duplicate registration replaced the first capture")
		}
		return nil
	})
	if b == nil || err != nil {
		t.Fatalf("duplicate registration did not preserve the first hit: %v, %v", b, err)
	}

	b, err = capture(key, func() error { plan(); return plan() })
	if b != nil || err == nil || !strings.Contains(err.Error(), "saw 2 observations") {
		t.Errorf("two real plans returned %v, %v; want no sample and two hits", b, err)
	}
}

func TestOracleBlockTapReleasesKeyAfterPlanError(t *testing.T) {
	const sql = "SELECT f, g FROM w ORDER BY f"
	t.Run("list", func(t *testing.T) {
		checkTapRetryAfterPlanError(t, sql, listJudge.capture)
	})
	t.Run("sort", func(t *testing.T) {
		checkTapRetryAfterPlanError(t, sql, sortJudge.capture)
	})
}

func checkTapRetryAfterPlanError[T any](t *testing.T, sql string, capture func(oracleBlockKey, func() error) (*T, error)) {
	t.Helper()
	key := oracleFixtureKey(t, sql)
	var planErr error
	b, err := capture(key, func() error {
		_, planErr = PlanPhysicalForTestWithArgs(sql, "not a schema", nil, nil, nil, nil)
		return planErr
	})
	if b != nil || planErr == nil || !errors.Is(err, planErr) || !strings.Contains(err.Error(), "saw 0 observations") {
		t.Fatalf("failed plan returned %v, %v (plan error %v); want no sample and zero hits", b, err, planErr)
	}
	if b, err := capture(key, func() error { return planOracleSQL(sql) }); b == nil || err != nil {
		t.Fatalf("could not reuse key after plan failure: %v, %v", b, err)
	}
}

func TestOracleBlockTapReleasesKeyAfterCallbackAbort(t *testing.T) {
	const sql = "SELECT f, g FROM w ORDER BY f"
	key := oracleFixtureKey(t, sql)
	for _, tc := range []struct {
		name string
		hits int
	}{
		{"before observation", 0},
		{"after observation", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use a real planning observation without sharing the abandoned tap with the suite.
			o := &sortOracle{shapes: map[string]int{}}
			observe := o.observe
			previous := sortObserver.Swap(&observe)
			t.Cleanup(func() { sortObserver.Store(previous) })
			plan := func() error { return planOracleSQL(sql) }

			var abandoned *antlrgen.SimpleTableContext
			returned := make(chan error, 1)
			go func() {
				defer close(returned)
				_, err := o.capture(key, func() error {
					if tc.hits == 1 {
						if err := plan(); err != nil {
							return err
						}
					}
					o.mu.Lock()
					tap := *o.taps[key]
					o.mu.Unlock()
					if tap.hits != tc.hits {
						return fmt.Errorf("saw %d observations before abort, want %d", tap.hits, tc.hits)
					}
					if tap.hits == 1 {
						abandoned = tap.sample.sq.block.ctx
					}
					// Like t.Fatal, Goexit runs cleanup without returning from the callback.
					runtime.Goexit()
					return nil
				})
				returned <- err
			}()
			if err, ok := <-returned; ok {
				t.Fatalf("capture returned instead of aborting its goroutine: %v", err)
			}

			b, err := o.capture(key, func() error { return nil })
			if b != nil || err == nil || !strings.Contains(err.Error(), "saw 0 observations") {
				t.Fatalf("empty capture after abort returned %v, %v; want no sample and zero hits", b, err)
			}
			b, err = o.capture(key, plan)
			if b == nil || err != nil {
				t.Fatalf("could not capture the same key after callback abort: %v, %v", b, err)
			}
			requireObservedBlock(t, b.sq.block.ctx, key)
			if b.sq.block.ctx == abandoned {
				t.Fatal("retry captured the abandoned sample instead of the new plan")
			}
		})
	}
}

func TestOracleTapsHandleAPlanErrorAfterObservation(t *testing.T) {
	// Named duplicates are checked after bindSortKeys reports the binding.
	const sql = "SELECT f, g FROM w ORDER BY f, f"
	key := oracleFixtureKey(t, sql)
	var planErr error
	run := func() error {
		planErr = planOracleSQL(sql)
		if code, msg := outcomeOf(planErr); code != "42701" || msg != `duplicate column "F" in ORDER BY` {
			t.Fatalf("want the late duplicate ORDER BY error, got %v", planErr)
		}
		return planErr
	}
	if b, err := listJudge.capture(key, run); b == nil || err != nil {
		t.Fatalf("late plan error discarded a successful classification: %v, %v", b, err)
	}
	for i := 0; i < 2; i++ {
		b, err := sortJudge.capture(key, run)
		if b != nil || errors.Unwrap(err) != planErr {
			t.Fatalf("attempt %d: late plan failure returned %v, %v; want a directly wrapped planner error and no sort sample", i+1, b, err)
		}
	}
}

func TestListOracleTapRejectsARealClassificationError(t *testing.T) {
	const sql = "SELECT f FROM w GROUP BY 2"
	key := oracleFixtureKey(t, sql)
	for i := 0; i < 2; i++ {
		b, err := listJudge.capture(key, func() error { return planOracleSQL(sql) })
		code, msg := outcomeOf(err)
		if b != nil || code != "22023" || msg != "GROUP BY position 2 is out of range: SELECT list has 1 entries" ||
			!strings.Contains(err.Error(), "actual list classification failed") {
			t.Fatalf("attempt %d: rejected SELECT returned %v, %v; want the classification error and no sample", i+1, b, err)
		}
	}
}

func TestSortOracleTapRejectsARealBindingError(t *testing.T) {
	// Only this serial test redirects the observer; the deliberate fault must not
	// become a mismatch in the suite-wide oracle.
	o := &sortOracle{shapes: map[string]int{}}
	observe := o.observe
	previous := sortObserver.Swap(&observe)
	t.Cleanup(func() { sortObserver.Store(previous) })

	const sql = "SELECT f + 1 AS x FROM w ORDER BY g"
	root := parseStatementForTest(t, sql)
	doc := &astDoc{kind: astStatement, text: sql}
	parser.Attach(root.GetStart().GetInputStream(), &astState{top: root, doc: doc})
	block := onlyOracleBlock(t, root)
	key := requireOracleBlockKey(t, sql, block)
	cls, err := classifyBlock(block, nil)
	if err != nil || len(cls.projItems) != 1 || cls.projItems[0].expr == nil {
		t.Fatalf("expected a computed projection, got %v, %v", cls, err)
	}
	site := cls.projItems[0].expr
	span, ok := spanOfCtx(site)
	if !ok || doc.exprs[span] == nil {
		t.Fatal("computed projection was not paired before injection")
	}
	delete(doc.exprs, span)
	exprshadow.ExpectUnlocated(site)
	sq := selectQueryFromClassification(cls, nil)
	sort := logical.NewSort(logical.NewScan("W", ""), []logical.SortKey{{Expr: "G"}})
	proj := logical.NewProject(sort, []string{"F + 1"}, []string{"X"})
	var bindErr error
	b, err := o.capture(key, func() error {
		bindErr = bindSortKeys(proj, sq, nil, "", nil)
		return bindErr
	})
	requireNoAST(t, "sort binding without the paired projection", bindErr)
	if b != nil || !errors.Is(err, bindErr) || err == nil || !strings.Contains(err.Error(), "sort binding failed") {
		t.Fatalf("failed binding returned %v, %v; want the observed binding error and no sample", b, err)
	}
	if exprshadow.Enabled() {
		if seen := exprshadow.UnlocatedSeen(site); seen != 1 {
			t.Fatalf("projection pairing fault was reported %d times, want 1", seen)
		}
	}
	if b, err := o.capture(key, func() error { return planOracleSQL(sql) }); b == nil || err != nil {
		t.Fatalf("could not reuse key after binding failure: %v, %v", b, err)
	}
}
