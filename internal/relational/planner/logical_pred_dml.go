// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"
	"slices"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// buildLogicalPlanForDeleteWithCatalog is the catalog-aware variant
// of buildLogicalPlanForDelete. If the WHERE walks cleanly through
// the expr resolver, the emitted LogicalFilter carries a
// QueryPredicate tree; otherwise the plan is identical to the
// text-only builder.
func buildLogicalPlanForDeleteWithCatalog(
	del antlrgen.IDeleteStatementContext,
	md *recordlayer.RecordMetaData,
	templateName string,
) (logical.LogicalOperator, error) {
	// DELETE … LIMIT is rejected — Java rejects it too (QueryVisitor.visitDeleteStatement:
	// Assert ctx.limitClause()==null, "limit is not supported"), so this is conformant
	// in REJECTING with the same message. The shared grammar accepts a limitClause on a
	// DELETE, but honoring it is unimplemented — and the builder otherwise IGNORES it,
	// which silently DELETES ALL rows matching the WHERE instead of the requested subset
	// (data loss: `DELETE … WHERE p LIMIT 1` deleted every matching row). Fail closed.
	//
	// SQLSTATE: Java's 2-arg Assert.thatUnchecked(bool,String) defaults to
	// INTERNAL_ERROR (XX000) — a leaky internal code. We deliberately use the cleaner
	// 0AF00 (UNSUPPORTED_QUERY) instead, consistent with this PR's other XX000→clean-code
	// fixes; only the code differs from Java, not the reject-with-this-message behavior.
	if del != nil && del.LimitClause() != nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "limit is not supported")
	}
	op := buildLogicalPlanForDelete(del)
	if op == nil || md == nil || del == nil {
		return op, nil
	}
	var tablePath []string
	if tn := del.TableName(); tn != nil && tn.FullId() != nil {
		tablePath = fullIDSegments(tn.FullId())
	}
	tableName := strings.Join(tablePath, ".")
	// Resolve the target's qualifier (if any) BEFORE classifying WHERE-column errors, as
	// Java's getTable runs before the WHERE is visited: a qualifier other than the schema
	// template's name is 42F00 "Unknown schema template", which takes precedence over a
	// WHERE-column 42703. A valid or absent qualifier strips to the bare name used below.
	// (A target table that does not exist is 42F01 in planDML after
	// resolveQualifiedTableNames.)
	if tableName != "" {
		resolved, qErr := functions.ResolveTargetTablePath(tablePath, templateName)
		if qErr != nil {
			return nil, qErr
		}
		tableName = resolved
	}
	w := del.WhereExpr()
	if w == nil || tableName == "" {
		return op, nil
	}
	// A DML statement runs inside a single schema's store, so the record
	// type is the bare name, which the resolution above left in tableName
	// (resolveQualifiedTableNames reduces the scan to the same name).
	bare := tableName
	// Prefer the subquery-aware path so DELETE … WHERE EXISTS(…) plans
	// through Cascades; fall back to the plain predicate builder. A carried
	// SQLSTATE from a WHERE-EXISTS subquery plan failure (RFC-142: AT-on-a-table
	// → WRONG_OBJECT_TYPE) is surfaced rather than masked by the text fallback.
	if ok, carried := upgradeDMLWhereWithCatalog(op, md, bare, tablePath, w, templateName); ok {
		return op, nil
	} else if carried != nil {
		return nil, carried
	}
	pred, ok, werr := buildWherePredicateForTableE(md, bare, bare, []string{bare}, w)
	if werr != nil {
		// e.g. 42804 from a bare non-boolean DELETE WHERE — surface it, don't
		// mask it as a generic DML translation error (RFC-146).
		return nil, werr
	}
	if !ok {
		return op, nil
	}
	if installErr := installFirstWherePredicate(op, pred); installErr != nil {
		return nil, installErr
	}
	return op, nil
}

// insertTargetTable is an INSERT's target record type name before
// resolveQualifiedTableNames runs: the last of its parse-time segments, so a
// quoted name holding a dot stays whole. An INSERT without segments has none
// to name (resolveQualifiedTableNames refuses it).
func insertTargetTable(op *logical.LogicalInsert) string {
	if len(op.TablePath) == 0 {
		return ""
	}
	return op.TablePath[len(op.TablePath)-1]
}

// upgradeDMLWhereWithCatalog upgrades the WHERE filter of a single-table
// DML plan (DELETE / UPDATE) to a real predicate with full EXISTS / scalar
// subquery support — the same machinery the SELECT path uses (an
// existsSubqueryPlanner installed on the resolver). This is what lets
// `DELETE … WHERE EXISTS(…)` plan through Cascades like SELECT; the plain
// buildWherePredicateForTable has no SubqueryPlanner and declines the
// EXISTS shape. Returns ok=false when the WHERE can't be resolved (caller
// falls back to the plain predicate builder).
//
// A WHERE-EXISTS subquery that fails to PLAN with a carried, specific SQLSTATE
// (e.g. RFC-142's AT-ordinality-on-a-table → WRONG_OBJECT_TYPE) must NOT be
// swallowed into a silent text fallback: the fallback can't plan the EXISTS
// either and the user sees a generic "DML Cascades translation failed" (0AF00)
// instead of the faithful diagnostic. Return that carried error so the DML
// builder surfaces it — the same precedence the SELECT path gives a
// translation error code. A non-specific resolver error (no api.Error in the
// chain) is the ordinary "WHERE not resolvable here" signal and still falls back.
func upgradeDMLWhereWithCatalog(
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	tableName string,
	targetPath []string,
	whereExpr antlrgen.IWhereExprContext,
	templateName string,
) (ok bool, carried error) {
	if op == nil || md == nil || whereExpr == nil || whereExpr.Expression() == nil {
		return false, nil
	}
	if templateName == "" {
		templateName = defaultEmbeddedTemplate
	}
	// tableName is the target already resolved to its bare record type name,
	// one segment even when it holds a dot; targetPath is the target as the
	// statement names it, which names the source in the WHERE when it is
	// qualified (dmlTargetNamePath).
	sq := &selectQuery{tableName: tableName, tableAlias: tableName, sourceSegments: []string{tableName}, tableNamePath: dmlTargetNamePath(targetPath), limit: -1}
	resolver := buildSelectScope(sq, md, templateName, nil)
	if resolver == nil {
		return false, nil
	}
	// templateName threads onto the EXISTS-subquery planner so a qualified comma
	// source inside a `DELETE/UPDATE … WHERE EXISTS (SELECT 1 FROM PA AS main,
	// main.PB AS B)` over a template named `main` classifies main.PB as a
	// qualified TABLE against that template, not the default. RFC-142.
	existsPlanner := &existsSubqueryPlanner{
		bindings:     sq.bindings,
		md:           md,
		templateName: templateName,
		// nil CTE registry: this DML entry point builds its selectQuery from a bare
		// table name, so there is no enclosing WITH clause whose legs could appear
		// in the FROM it describes.
		outerScopes: buildOuterScopeSources(sq, md, templateName, nil),
	}
	walked, err := walkSubqueryPredicate(resolver, existsPlanner, whereExpr.Expression())
	if err != nil || walked == nil {
		// Surface an AUTHORITATIVE semantic classification from this subquery-aware walk —
		// an undefined / ambiguous column or bad source. This walk (with a SubqueryPlanner),
		// unlike the plain text fallback, can see PAST an EXISTS atom to a LATER bad column,
		// so dropping its ColumnNotFoundError would leave `… WHERE EXISTS(…) AND nope = 1`
		// falling through to a generic 0AF00. The column genuinely doesn't exist for
		// the text fallback either, so surfacing it here never masks a fallback-resolvable
		// WHERE. mapPredicateWalkError maps these to the same 42703/42702 the SELECT path gives.
		var colNF *semantic.ColumnNotFoundError
		var ambig *semantic.AmbiguousColumnError
		var srcNF *semantic.SourceNotFoundError
		if errors.As(err, &colNF) || errors.As(err, &ambig) || errors.As(err, &srcNF) {
			return false, mapPredicateWalkError(err)
		}
		// A specific carried SQLSTATE from a subquery PLAN failure (an EXISTS inner
		// build, or a scalar build rejecting LIMIT > 1 / DISTINCT / a window)
		// takes precedence over the text fallback. Gate on the WHERE actually
		// containing either subquery atom: those are precisely the shapes the
		// plain text builder cannot plan, so the catalog path's error is
		// authoritative. For a plain comparison WHERE the text fallback may still
		// succeed, and swallowing a generic api error here preserves that.
		var apiErr *api.Error
		hasExists, guardErr := containsExistsAtom(whereExpr.Expression())
		if guardErr != nil {
			return false, guardErr
		}
		hasSubquery, guardErr := containsSubqueryAtom(whereExpr.Expression())
		if guardErr != nil {
			return false, guardErr
		}
		if errors.As(err, &apiErr) && (hasExists || hasSubquery) {
			return false, apiErr
		}
		return false, nil
	}
	// The SELECT lowering hides its materialized scalar slot with an outer-only
	// projection. DML consumes record identity directly, so that projection is
	// not yet proven transparent to UPDATE/DELETE record+primary-key plumbing.
	// Decline before attaching the carrier; never let DML fall into an unbound
	// alias or a reshaped-record write.
	if len(existsPlanner.correlatedScalarSubqueries) > 0 {
		return false, api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar subquery in a DML WHERE predicate is not supported")
	}
	if installErr := installFirstWherePredicate(op, walked); installErr != nil {
		return false, installErr
	}
	if len(existsPlanner.subqueries) > 0 {
		if !upgradeFirstFilterExistsSubqueries(op, existsPlanner.subqueries) {
			return false, api.NewError(api.ErrCodeUnsupportedQuery,
				"WHERE subqueries could not be installed on the logical plan")
		}
	}
	if len(existsPlanner.scalarSubqueries) > 0 {
		if !upgradeFirstFilterScalarSubqueries(op, existsPlanner.scalarSubqueries) {
			return false, api.NewError(api.ErrCodeUnsupportedQuery,
				"WHERE scalar subqueries could not be installed on the logical plan")
		}
	}
	return true, nil
}

// buildLogicalPlanForUpdateWithCatalog is the catalog-aware variant
// of buildLogicalPlanForUpdate. Same shape as the Delete variant —
// walker failure falls back to text form on LogicalFilter.
func buildLogicalPlanForUpdateWithCatalog(
	upd antlrgen.IUpdateStatementContext,
	md *recordlayer.RecordMetaData,
	templateName string,
) (logical.LogicalOperator, error) {
	op := buildLogicalPlanForUpdate(upd)
	if op == nil || md == nil || upd == nil {
		return op, nil
	}
	updOp, ok := op.(*logical.LogicalUpdate)
	if !ok {
		return op, nil
	}
	var tablePath []string
	if tn := upd.TableName(); tn != nil && tn.FullId() != nil {
		tablePath = fullIDSegments(tn.FullId())
	}
	tableName := strings.Join(tablePath, ".")
	if tableName == "" {
		return op, nil
	}
	// Resolve the target's qualifier (if any) BEFORE the WHERE and the SET list, as Java's
	// getTable does: a qualifier other than the schema template's name is 42F00 "Unknown
	// schema template", which takes precedence over a 42703/42F01. A valid or absent
	// qualifier strips to the bare name.
	resolved, qErr := functions.ResolveTargetTablePath(tablePath, templateName)
	if qErr != nil {
		return nil, qErr
	}
	tableName = resolved
	bare := tableName

	// Resolve the target type STRICTLY, the same way planDML's 42F01 guard does.
	// (Missing target tables are rejected with 42F01 in planDML after
	// resolveQualifiedTableNames; rt stays nil here for a missing target and the
	// SET column resolution below is then skipped.)
	//
	// It folded case once, and the ORDER of the two checks made that visible as a
	// wrong error rather than a lax one: this runs during logical construction,
	// planDML's guard runs afterwards on the built op, so `UPDATE customer SET
	// nosuchcol = 'z'` against a table declared `"Customer"` reported
	// `42703 column "NOSUCHCOL" not found in table "CUSTOMER"` -- diagnosing a
	// column of a table that does not exist -- instead of 42F01. Strict here means
	// rt is nil for that target and the SET column resolution declines, leaving
	// the 42F01 to be the answer.
	rt := md.GetRecordType(bare)

	if err := upgradeUpdateWhere(op, upd, md, bare, tablePath, templateName); err != nil {
		return nil, err
	}
	if err := resolveUpdateSetElements(updOp, upd, rt, md, bare, tablePath, templateName); err != nil {
		return nil, err
	}

	// One field assigned twice: Java collects the SET elements into an
	// ImmutableMap keyed by the resolved FieldPath (QueryVisitor), whose
	// build() refuses a repeated key (IllegalArgumentException, XXXXX). The
	// FieldPath's equality is its ordinals'.
	if err := rejectDuplicateUpdateSets(updOp); err != nil {
		return nil, err
	}

	return op, nil
}

// upgradeUpdateWhere upgrades the UPDATE's WHERE filter with catalog support.
func upgradeUpdateWhere(op logical.LogicalOperator, upd antlrgen.IUpdateStatementContext, md *recordlayer.RecordMetaData, bare string, tablePath []string, templateName string) error {
	// The WHERE first: Java's QueryVisitor visits an UPDATE's WHERE before its
	// SET list (visitUpdateStatement), so a fault either WHERE builder below
	// reports is the statement's answer over a SET one (measured: `SET f = 1,
	// f = 2 WHERE nosuch = 1` is 42703, not the duplicate's XXXXX). A WHERE
	// both builders decline without an error stays text and is resolved when
	// the plan is translated, after the SET list.
	//
	// Upgrade the WHERE filter with EXISTS/scalar subquery support; fall
	// back to the plain predicate builder. No WHERE → UPDATE all rows. A carried
	// SQLSTATE from a WHERE-EXISTS subquery plan failure (RFC-142: AT-on-a-table
	// → WRONG_OBJECT_TYPE) is surfaced rather than masked by the text fallback.
	if w := upd.WhereExpr(); w != nil {
		if ok, carried := upgradeDMLWhereWithCatalog(op, md, bare, tablePath, w, templateName); !ok {
			if carried != nil {
				return carried
			}
			pred, ok, werr := buildWherePredicateForTableE(md, bare, bare, []string{bare}, w)
			if werr != nil {
				// e.g. 42804 from a bare non-boolean UPDATE WHERE — surface it.
				return werr
			}
			if ok {
				if installErr := installFirstWherePredicate(op, pred); installErr != nil {
					return installErr
				}
			}
		}
	}
	return nil
}

// resolveUpdateSetElements resolves each SET element's target field and value
// in statement order.
func resolveUpdateSetElements(updOp *logical.LogicalUpdate, upd antlrgen.IUpdateStatementContext, rt *recordlayer.RecordType, md *recordlayer.RecordMetaData, bare string, tablePath []string, templateName string) error {
	// Each SET element in order, its column and then its value, as Java's
	// QueryVisitor visits them (visitUpdatedElement per element), so the first
	// element's fault is the statement's answer.
	//
	// The column is resolved once to the target field it names
	// (resolveUpdateColumn): the ordinals are what the SET value's type
	// push-down, the plan's promotion check and the executor address the
	// field by, as Java's transformation trie is keyed by the resolved
	// ordinals; nothing looks the name up again. rt is nil only for a target
	// that does not exist, which planDML answers 42F01.
	//
	// The value is resolved to a real Value against the target table (e.g.
	// `price / 2` → Divide(FieldValue(PRICE), 2)) so the executor evaluates it
	// per row. A resolution failure that mapPredicateWalkError maps is the
	// statement's answer (measured against Java for a column that does not
	// exist, 42703); one it does not map (a shape the resolver declines)
	// leaves the value unresolved, which the translator refuses. Neither is
	// resolved for a target that does not exist (rt nil): Java's getTable
	// refuses the table before any element is visited, and the value's scope
	// finds a table by its folded name, so resolving it would answer a column
	// of a table the statement cannot name; planDML's 42F01 is the answer. (The
	// WHERE, resolved above through the same folding scope, still answers its
	// own 42703 for such a target, as a SELECT's does: the agreement
	// unquoted_dml_against_a_quoted_table.yaml pins and RFC-238 section 7e
	// books.) The iteration mirrors buildLogicalPlanForUpdate's append order and
	// skip.
	resolver := buildSelectScope(&selectQuery{tableName: bare, tableAlias: bare, sourceSegments: []string{bare}, tableNamePath: dmlTargetNamePath(tablePath), limit: -1}, md, templateName, nil)
	idx := 0
	for _, el := range upd.AllUpdatedElement() {
		if el == nil || el.FullColumnName() == nil || el.Expression() == nil {
			continue
		}
		if idx >= len(updOp.Sets) {
			break
		}
		set := &updOp.Sets[idx]
		idx++
		if err := resolveUpdateSetElement(set, el, rt, resolver, bare, tablePath); err != nil {
			return err
		}
	}
	return nil
}

// resolveUpdateSetElement resolves one SET element's column ordinals and value.
func resolveUpdateSetElement(set *logical.Assignment, el antlrgen.IUpdatedElementContext, rt *recordlayer.RecordType, resolver *expr.Resolver, bare string, tablePath []string) error {
	if rt != nil && rt.Descriptor != nil {
		name := dmlTargetNamePath(tablePath)
		if name == nil {
			name = []string{bare}
		}
		ordinals, names, hits := resolveUpdateColumn(rt.Descriptor, name, set.Segments)
		switch {
		case hits == 0:
			return api.NewErrorf(api.ErrCodeUndefinedColumn,
				"Attempting to query non existing column %s", set.Column)
		case hits > 1:
			return api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"Ambiguous reference %s", set.Column)
		}
		set.FieldOrdinals, set.FieldNames = ordinals, names
	}
	if resolver == nil || rt == nil {
		return nil
	}
	// A STRUCT target takes the same target-type push-down the INSERT
	// path uses, so `SET s = (100, 100)` acquires the column's field names
	// and types instead of dying as an untyped multi-element record
	// constructor. Java reaches the same typed result from the other side —
	// it builds an ANONYMOUS record here (visitUpdatedElement,
	// ExpressionVisitor.java:1085-1090, with no target type in state) and
	// coerces it into the target descriptor when the transform is applied
	// (MessageHelpers.deepCopyMessageIfNeeded, keyed by field number =
	// position). Pushing the type down is the same information applied
	// earlier, and it is what lets a mistyped literal fail at plan time
	// rather than at write.
	var v values.Value
	var err error
	if fd := structSetTargetField(rt, set.FieldOrdinals); fd != nil {
		v, err = parseUpdateSetValue(fd, el.Expression(), resolver)
		if err != nil {
			return err
		}
	} else {
		v, err = walkExpression(resolver, el.Expression())
	}
	if err != nil {
		if mapped := mapPredicateWalkError(err); mapped != nil {
			return mapped
		}
		return nil
	}
	if v != nil {
		set.Value = v
	}
	return nil
}

// rejectDuplicateUpdateSets refuses a field assigned twice.
func rejectDuplicateUpdateSets(updOp *logical.LogicalUpdate) error {
	for i := range updOp.Sets {
		for j := 0; j < i; j++ {
			if updOp.Sets[i].FieldOrdinals != nil && slices.Equal(updOp.Sets[i].FieldOrdinals, updOp.Sets[j].FieldOrdinals) {
				return api.NewErrorf(api.ErrCodeUnknown,
					"Multiple entries with same key: %s", strings.Join(updOp.Sets[i].FieldNames, "."))
			}
		}
	}
	return nil
}

// insertBodyError is the error an INSERT … SELECT's own SELECT body ends in. The
// INSERT comes back beside it: Java resolves the target table, then the column
// list, and only then visits the body, so the caller reports it in that order.
type insertBodyError struct{ err error }

func (e *insertBodyError) Error() string { return e.err.Error() }
func (e *insertBodyError) Unwrap() error { return e.err }

// buildLogicalPlanForInsertWithCatalog is the catalog-aware variant
// of buildLogicalPlanForInsert. INSERT VALUES has no nested query so
// it short-circuits to the text builder; INSERT … SELECT routes the
// inner SELECT through the catalog-aware Select path so its WHERE
// becomes a predicate tree when md is non-nil.
func buildLogicalPlanForInsertWithCatalog(
	ins antlrgen.IInsertStatementContext,
	md *recordlayer.RecordMetaData,
	templateName string,
) (logical.LogicalOperator, error) {
	if ins == nil {
		return nil, nil
	}
	if md == nil {
		return buildLogicalPlanForInsert(ins), nil
	}
	if templateName == "" {
		templateName = defaultEmbeddedTemplate
	}
	op := buildLogicalPlanForInsert(ins)
	if op == nil {
		return op, nil
	}
	insertOp, ok := op.(*logical.LogicalInsert)
	if !ok {
		return op, nil
	}
	// Re-run the inner SELECT through the catalog-aware path. We
	// can't directly mutate the existing Source's filter without
	// re-walking the SELECT, so just rebuild Source.
	simpleTable := insertSelectSimpleTable(ins)
	if simpleTable == nil {
		// VALUES form, or a body that is not one SELECT block — nothing to upgrade.
		return op, nil
	}
	// The body classifies as the top-level SELECT and a UNION's right leg do, so a
	// star under GROUP BY has the columns it expands to. The text builder above
	// is star-blind: it leaves Source nil for such a body, and the error it ends
	// in is not the body's.
	visitor := NewPlanVisitorWithTemplate(md, templateName)
	sq, err := visitor.classifySelectBlock(simpleTable)
	if err != nil {
		// The op comes back with the body's own error so the caller can check the
		// target first.
		return op, &insertBodyError{err: err}
	}
	if insertOp.Source == nil && simpleTable.GroupByClause() != nil && selectListHasStar(simpleTable) {
		// The SELECT builder below cannot lower the columns a star expands to under
		// GROUP BY (an invalid output ordinal, or a false unknown column under
		// ORDER BY), where the same columns written out lower. The body is built as
		// a top-level SELECT builds it, for its own faults; one that builds leaves
		// the INSERT declining, as it did before the star classified at all.
		if _, err := visitor.visitSimpleTableBody(simpleTable); err != nil {
			return op, &insertBodyError{err: err}
		}
		return op, nil
	}
	// Defensive: only swap Source when the catalog-aware build
	// produced a non-nil tree. Today buildLogicalPlanForSelectWithCatalog
	// can't return nil while buildLogicalPlanForSelect returned non-nil
	// (same ANTLR node, same extractFromSimpleTable contract), but
	// pinning the invariant in code instead of in the comment guards
	// against future divergence between the text and catalog paths.
	//
	// templateName is the session schema's template name, threaded so a
	// qualified comma source in the INSERT … SELECT body (`INSERT INTO dst SELECT
	// … FROM PA AS main, main.PB AS B` over a template named `main`) classifies
	// main.PB as the qualified TABLE against that template — the same
	// classification the top-level SELECT path performs. Hardcoding the default
	// would check it against `s`, leaving a LogicalUnnest the DML path's
	// resolveQualifiedTableNames cannot repair. RFC-142.
	//
	// A carried SQLSTATE from the SELECT-body build (RFC-142: an AT-on-a-table
	// comma source in the INSERT … SELECT FROM list → WRONG_OBJECT_TYPE) is
	// surfaced — not swallowed into the original (mis-classified unnest) source
	// the text path produced, which would later fail translation with a generic
	// "DML Cascades translation failed" instead of the faithful 42809.
	upgraded, selErr := buildLogicalPlanForSelectWithCatalog(sq, md, templateName)
	if selErr != nil {
		if insertOp.Source == nil {
			// The text builder found no source (a derived body that does not
			// build); the catalog build says why.
			return op, &insertBodyError{err: selErr}
		}
		return nil, selErr
	}
	if upgraded != nil {
		insertOp.Source = upgraded
	}
	if insertOp.Source == nil {
		return op, nil
	}
	alignInsertSelectColumns(insertOp, md)
	return insertOp, nil
}

// alignInsertSelectColumns sets the SELECT projection's output aliases to
// the INSERT target columns positionally. INSERT … SELECT is positional —
// the SELECT's i-th output feeds the target's i-th column regardless of
// the SELECT output's own name (e.g. `INSERT INTO t(id,total) SELECT id,
// price*qty`) — so the projected row datum ends up keyed by the target
// column names and executeInsert can build the target record by name.
func alignInsertSelectColumns(insertOp *logical.LogicalInsert, md *recordlayer.RecordMetaData) {
	proj := findProjection(insertOp.Source)
	if proj == nil || len(proj.Projections) == 0 {
		return
	}
	targetCols := insertOp.Columns
	if len(targetCols) == 0 {
		rt := md.GetRecordType(insertTargetTable(insertOp))
		if rt == nil {
			return
		}
		fields := rt.Descriptor.Fields()
		targetCols = make([]string, fields.Len())
		for i := 0; i < fields.Len(); i++ {
			targetCols[i] = string(fields.Get(i).Name())
		}
	}
	if proj.Aliases == nil {
		proj.Aliases = make([]string, len(proj.Projections))
	}
	var desc protoreflect.MessageDescriptor
	if md != nil {
		if rt := md.GetRecordType(insertTargetTable(insertOp)); rt != nil {
			desc = rt.Descriptor
		}
	}
	for i := 0; i < len(proj.Projections) && i < len(targetCols); i++ {
		if desc != nil && i < len(proj.ProjectedValues) {
			if fd := desc.Fields().ByName(protoreflect.Name(targetCols[i])); fd != nil {
				proj.ProjectedValues[i] = promoteStructToField(proj.ProjectedValues[i], fd)
			}
		}
		proj.Aliases[i] = targetCols[i]
		// The target column list is the USER's, so the slot's provenance is
		// reset with its name. Overwriting the name while leaving a mint marker
		// standing would leave the marker describing an alias that no longer
		// exists — the desync a per-slot marker is most exposed to.
		if i < len(proj.AliasMinted) {
			proj.AliasMinted[i] = false
		}
		if i < len(proj.AliasSources) {
			proj.AliasSources[i] = values.ProjectionAliasSource{}
		}
	}
}
