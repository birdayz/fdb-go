// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/unicode15"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func validateTablesAndColumns(op logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	logical.BindCTESources(op, logical.CTERegistry{})
	return validateTablesAndColumnsInner(op, md, make(map[*logical.CTEProducer]bool))
}

func validateTablesAndColumnsInner(op logical.LogicalOperator, md *recordlayer.RecordMetaData, cteNames map[*logical.CTEProducer]bool) error {
	if op == nil {
		return nil
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		if scan.Source.Producer() == nil {
			rt := md.GetRecordType(scan.Table)
			if rt == nil {
				// A qualified name that names no table ends in Java's
				// correlated-field reading, which refuses the path; only an
				// unqualified one is "Unknown table" (resolveCorrelatedIdentifier
				// requires a qualifier).
				if len(scan.TablePath) > 1 {
					return functions.UnknownSourceReferenceError(scan.TablePath)
				}
				return api.NewErrorf(api.ErrCodeUndefinedTable, "table %q does not exist", scan.Table)
			}
		}
	}
	if scan, ok := op.(*logical.LogicalScan); ok && scan.Source.Producer() != nil {
		producer := scan.Source.Producer()
		if !cteNames[producer] {
			cteNames[producer] = true
			if err := validateTablesAndColumnsInner(producer.Body(), md, cteNames); err != nil {
				return err
			}
		}
	}
	if proj, ok := op.(*logical.LogicalProject); ok && !hasJoin(op) && !hasAggregate(op) &&
		!projectionInputRedefinesColumns(proj.Input) {
		scan := findLogicalScan(op)
		if scan != nil && scan.Source.Producer() == nil {
			rt := md.GetRecordType(scan.Table)
			if rt != nil && rt.Descriptor != nil {
				for i, col := range proj.Projections {
					if i < len(proj.IsComputed) && proj.IsComputed[i] {
						continue
					}
					if i < len(proj.ProjectedValues) && proj.ProjectedValues[i] != nil {
						continue
					}
					upper := unicode15.ToUpperString(col)
					ref := parseColRef(upper)
					// This projection carries ProjectionRefs, so the split has a
					// counterparty and the census can say whether it is
					// redundant. It matters more here than anywhere else in the
					// family: a disagreement does not merely resolve the wrong
					// row, it RAISES ErrCodeUndefinedColumn on a column the
					// parser saw perfectly well.
					recordProjQualVsScan(proj, i, upper, ref)
					if ref.isQualified() {
						qual := ref.table
						scanName := unicode15.ToUpperString(scan.Table)
						if scan.Alias != "" {
							scanName = unicode15.ToUpperString(scan.Alias)
						}
						if qual != scanName {
							return api.NewErrorf(api.ErrCodeUndefinedColumn,
								"Attempting to query non existing column %s", col)
						}
						upper = ref.bare()
					}
					// The __ROW_VERSION pseudo-column resolves whenever the
					// metadata stores row versions (Java appends it to every
					// planner-facing type — RecordMetaData.getPlannerType,
					// RecordMetaData.java:732-739); when the descriptor
					// declares a REAL field of that name the descriptor check
					// below accepts it anyway (real-column-wins). With
					// store_row_versions=false the pseudo-column does not
					// exist and the ordinary 42703 below fires — Java:
					// "Attempting to query non existing column __ROW_VERSION"
					// (IndexTest.java:952-960).
					if upper == values.PseudoFieldRowVersion && md.IsStoreRecordVersions() {
						continue
					}
					// Try the VERBATIM name before the folded one: a quoted
					// lowercase column ("x") declares a lower-case proto
					// field, and folding it here mis-rejected a legal
					// projection with 42703 (WS-N quoting-blindness; the
					// resolution path itself handles the quoted name fine).
					if rt.Descriptor.Fields().ByName(protoreflect.Name(upper)) == nil &&
						rt.Descriptor.Fields().ByName(protoreflect.Name(parseColRef(col).bare())) == nil {
						return api.NewErrorf(api.ErrCodeUndefinedColumn, "Attempting to query non existing column %s", col)
					}
				}
			}
		}
	}
	for _, child := range op.Children() {
		if err := validateTablesAndColumnsInner(child, md, cteNames); err != nil {
			return err
		}
	}
	return nil
}

func hasAggregate(op logical.LogicalOperator) bool {
	if op == nil {
		return false
	}
	if _, ok := op.(*logical.LogicalAggregate); ok {
		return true
	}
	for _, ch := range op.Children() {
		if hasAggregate(ch) {
			return true
		}
	}
	return false
}

func hasJoin(op logical.LogicalOperator) bool {
	if op == nil {
		return false
	}
	if _, ok := op.(*logical.LogicalJoin); ok {
		return true
	}
	for _, ch := range op.Children() {
		if hasJoin(ch) {
			return true
		}
	}
	return false
}

// projectionInputRedefinesColumns reports whether a projection's input chain
// introduces a NEW column namespace (a nested derived-table projection) before
// reaching a base scan. When it does, the projection's column names are the
// derived (possibly renamed) OUTPUT names — validating them against the base
// scan's record type would spuriously reject a legitimately renamed column
// (e.g. `SELECT v AS y FROM (SELECT id AS v FROM a) i`, where `v` is `i`'s
// output column, not a field of `a`). Pass-through ops (Filter/Sort/Limit/
// Distinct) don't rename columns, so we descend through them. An unknown op is
// treated conservatively as redefining (skip the base-scan check; the resolver
// and runtime still catch genuinely undefined columns).
func projectionInputRedefinesColumns(input logical.LogicalOperator) bool {
	for cur := input; cur != nil; {
		switch o := cur.(type) {
		case *logical.LogicalScan:
			return false
		case *logical.LogicalFilter:
			cur = o.Input
		case *logical.LogicalSort:
			cur = o.Input
		case *logical.LogicalLimit:
			cur = o.Input
		case *logical.LogicalDistinct:
			cur = o.Input
		default:
			// LogicalProject (derived-table rename), or any op that changes
			// the column namespace.
			return true
		}
	}
	return false
}

func findLogicalScan(op logical.LogicalOperator) *logical.LogicalScan {
	if op == nil {
		return nil
	}
	if s, ok := op.(*logical.LogicalScan); ok {
		return s
	}
	for _, ch := range op.Children() {
		if s := findLogicalScan(ch); s != nil {
			return s
		}
	}
	return nil
}

// referencesInformationSchema walks the ANTLR parse tree and returns
// true if any table name references the INFORMATION_SCHEMA. Walks
// typed FullId → Uid nodes — no GetText on the table name.
func referencesInformationSchema(ctx antlr.Tree) bool {
	if ctx == nil {
		return false
	}
	if atom, ok := ctx.(*antlrgen.AtomTableItemContext); ok {
		if tn := atom.TableName(); tn != nil {
			if fid := tn.FullId(); fid != nil {
				for _, uid := range fid.AllUid() {
					if unicode15.EqualFold(functions.NormalizeIdentifier(uid.GetText()), "INFORMATION_SCHEMA") {
						return true
					}
				}
			}
		}
	}
	for i := 0; i < ctx.GetChildCount(); i++ {
		if referencesInformationSchema(ctx.GetChild(i)) {
			return true
		}
	}
	return false
}

// findUnsupportedFunctionInParseTree walks an ANTLR expression tree
// and returns the name of the first scalar function call that isn't
// in the Cascades-safe set. Uses typed parse tree nodes — no text
// matching.
func findUnsupportedFunctionInParseTree(ctx antlr.Tree) string {
	if ctx == nil {
		return ""
	}
	switch n := ctx.(type) {
	case *antlrgen.FunctionCallExpressionAtomContext:
		// A bare-name call may be a schema macro; the resolver decides.
		if _, udf := n.FunctionCall().(*antlrgen.UserDefinedScalarFunctionCallContext); udf {
			break
		}
		if fc := n.FunctionCall(); fc != nil {
			// The name as the query spells it: Java's resolveFunction reports
			// "Unsupported operator <name>" with the caller's spelling
			// (SemanticAnalyzer.java:1105-1107), so `bitmap_bucket_number(x)`
			// is refused in lower case. The allow-list reads it upper-cased.
			if name := extractFunctionNameFromCall(fc); name != "" {
				if !isAllowedFunction(unicode15.ToUpperString(name)) {
					return name
				}
			}
		}
	case *antlrgen.BitExpressionAtomContext:
		if bo := n.BitOperator(); bo != nil {
			boc, _ := bo.(*antlrgen.BitOperatorContext)
			if boc != nil && len(boc.AllLESS_SYMBOL()) >= 2 {
				return "<<"
			}
			if boc != nil && len(boc.AllGREATER_SYMBOL()) >= 2 {
				return ">>"
			}
		}
	}
	for i := 0; i < ctx.GetChildCount(); i++ {
		if fn := findUnsupportedFunctionInParseTree(ctx.GetChild(i)); fn != "" {
			return fn
		}
	}
	return ""
}

func extractFunctionNameFromCall(fc antlrgen.IFunctionCallContext) string {
	switch f := fc.(type) {
	case *antlrgen.ScalarFunctionCallContext:
		if f.ScalarFunctionName() != nil {
			return f.ScalarFunctionName().GetText()
		}
	case *antlrgen.UserDefinedScalarFunctionCallContext:
		if f.UserDefinedScalarFunctionName() != nil {
			return f.UserDefinedScalarFunctionName().GetText()
		}
	case *antlrgen.NonAggregateFunctionCallContext:
		if wf := f.NonAggregateWindowedFunction(); wf != nil {
			if wfc, ok := wf.(*antlrgen.NonAggregateWindowedFunctionContext); ok {
				switch {
				case wfc.ROW_NUMBER() != nil:
					return "ROW_NUMBER"
				case wfc.RANK() != nil:
					return "RANK"
				case wfc.DENSE_RANK() != nil:
					return "DENSE_RANK"
				case wfc.PERCENT_RANK() != nil:
					return "PERCENT_RANK"
				default:
					return "WINDOW_FUNCTION"
				}
			}
		}
	case *antlrgen.SpecificFunctionCallContext:
		if f.SpecificFunction() != nil {
			switch sf := f.SpecificFunction().(type) {
			case *antlrgen.SimpleFunctionCallContext:
				if sf.CURRENT_DATE() != nil {
					return "CURRENT_DATE"
				}
				if sf.CURRENT_TIME() != nil {
					return "CURRENT_TIME"
				}
				if sf.CURRENT_TIMESTAMP() != nil {
					return "CURRENT_TIMESTAMP"
				}
				if sf.LOCALTIME() != nil {
					return "LOCALTIME"
				}
				if sf.CURRENT_USER() != nil {
					return "CURRENT_USER"
				}
			}
		}
	}
	return ""
}

func isAllowedFunction(name string) bool {
	switch name {
	case "COUNT", "SUM", "MIN", "MAX", "AVG", "ARRAY_AGG",
		"CASE", "CAST", "IF",
		"CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "LOCALTIME",
		"CURRENT_USER",
		// CARDINALITY is a dedicated by-name built-in (expr.cardinalityValue
		// → CardinalityValue), not a generic ScalarFunctionValue, so it lives
		// here rather than in IsCascadesSafeScalarFunction — the Cascades walk
		// builds its own Value with nullable-INT typing and array validation.
		"CARDINALITY",
		// The bitmap functions are ArithmeticValues (expr.walkBitmapBucketFunction
		// → ResolveArithmetic), as Java's are, not catalogue entries.
		"BITMAP_BUCKET_OFFSET", "BITMAP_BIT_POSITION",
		// Vector distances are DistanceValues (expr.distanceOperatorForFunc).
		"EUCLIDEAN_DISTANCE", "EUCLIDEAN_SQUARE_DISTANCE", "COSINE_DISTANCE", "DOT_PRODUCT_DISTANCE",
		// Text predicates are text ComparisonPredicates (expr.walkTextFunction).
		"TEXT_CONTAINS_ALL", "TEXT_CONTAINS_ALL_WITHIN", "TEXT_CONTAINS_ANY", "TEXT_CONTAINS_PHRASE",
		"TEXT_CONTAINS_PREFIX", "TEXT_CONTAINS_ALL_PREFIXES", "TEXT_CONTAINS_ANY_PREFIX",
		`"` + expr.SQLFunctionArgument + `"`:
		return true
	}
	return values.IsCascadesSafeScalarFunction(name)
}

// findUnsupportedFunctionInSelectQuery walks the ANTLR expression
// contexts in a selectQuery's projections and returns the first
// unsupported function name, or "".
func findUnsupportedFunctionInSelectQuery(sq *selectQuery) string {
	if sq == nil {
		return ""
	}
	for _, item := range sq.projItems {
		if fn := findUnsupportedFunctionInParseTree(item.expr); fn != "" {
			return fn
		}
	}
	return ""
}

// validateScanTables is validateTablesAndColumns' TABLE half, for the DML path,
// and it walks the same tree the original does -- Children() only.
//
// The SELECT path runs the full validation in runFromResolutionPostPasses; the
// DML path never did, so a table that does not exist escaped every check when
// it appeared as a SOURCE rather than as a target. `INSERT INTO "Customer"
// SELECT id, name FROM customer` against a table declared `"Customer"` reported
// SUCCESS with zero rows -- the same silent shape as the target-side defect and
// one word away from it -- while the identical bare SELECT answered 42F01. A
// subquery source was loud but wrong: `DELETE ... WHERE id IN (SELECT id FROM
// customer)` gave 0AF00 "DML Cascades translation failed".
//
// TABLES ONLY, deliberately. The column half of that validation would also
// change which SQLSTATE a DML statement reports for a bad COLUMN, and the
// ordering of column-vs-table diagnostics on the DML path is a separate open
// question with its own measurements (RFC-238 section 7e). Widening the fix to
// carry that decision along is how one change becomes two.
//
// AND IT WALKS SUBQUERY PLANS AS WELL AS Children(), which the function it
// halves does not. Three claims were made about that walk in three different
// places and all three were wrong; these are the measurements.
//
// IT IS NOT LOAD-BEARING FOR ANY SQL-VISIBLE SHAPE TESTED. Removing it leaves
// every arm of unquoted_dml_against_a_quoted_table.yaml green, including
// `DELETE FROM t WHERE id = (SELECT MAX(id) FROM nosuchtable)` and the EXISTS
// form. Production rejects both -- translateScan raises ErrCodeUndefinedTable
// for a scan with no catalog row type, and the EXISTS shape fails its own
// check. What the walk guards is
// the HARNESS path: planPhysicalDMLWithMetadata is a hand-maintained copy of
// planDML that explain-differ plans the whole corpus through, and there the
// scalar-subquery source does reach it -- plan_shape.golden records the
// resulting PLAN-ERROR in this function's own wording.
//
// THAT MAKES IT THE ODD ONE OUT AND THE NOTE IS DELIBERATE. Every other
// harness-vs-production divergence here was closed by making the HARNESS mirror
// production -- the target guard and this sweep. This
// walk is the reverse: production carries it for a path only the harness
// exercises. Someone will eventually read that as dead weight and simplify it
// away, so the reason is written down rather than inferred.
//
// Source ownership is sealed before this walk. Retained producers are checked
// by identity, while captured physical sources always require a catalog table.
//
// A DML EXISTS SUBQUERY IS NOT WHY THIS EXISTS. `DELETE ... WHERE EXISTS
// (SELECT 1 FROM nosuchtable)` answers 0AF00 from the unsupported-shape check
// with the walk or without it, and upgradeDMLWhereWithCatalog does INSTALL
// EXISTS subqueries on its success path -- what it cannot install is one whose
// inner build already failed.
func validateScanTables(op logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	if op == nil || md == nil {
		return nil
	}
	logical.BindCTESources(op, logical.CTERegistry{})
	return validateScanTablesInner(op, md, make(map[*logical.CTEProducer]bool))
}

func validateScanTablesInner(op logical.LogicalOperator, md *recordlayer.RecordMetaData, producers map[*logical.CTEProducer]bool) error {
	if op == nil {
		return nil
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		if scan.Source.Producer() == nil && md.GetRecordType(scan.Table) == nil {
			return api.NewErrorf(api.ErrCodeUndefinedTable, "table %q does not exist", scan.Table)
		}
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		if producer := scan.Source.Producer(); producer != nil && !producers[producer] {
			producers[producer] = true
			if err := validateScanTablesInner(producer.Body(), md, producers); err != nil {
				return err
			}
		}
	}
	for _, child := range op.Children() {
		if err := validateScanTablesInner(child, md, producers); err != nil {
			return err
		}
	}
	for _, sub := range subqueryPlans(op) {
		if err := validateScanTablesInner(sub, md, producers); err != nil {
			return err
		}
	}
	return nil
}
