// Portions derived from FoundationDB Record Layer (PlanningCostModel.java,
// CardinalitiesProperty.java, UnmatchedFieldsCountProperty.java,
// ExpressionDepthProperty.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// scanProvableMaxCard returns a primary scan's PROVABLE max cardinality and
// whether it is known. Full primary-key equality normally proves one, while k
// known signed-zero float components prove 2^k physical keys. A dynamic float,
// range, partial bind, or full scan is unknown.
//
// Operates on the bare *plans.RecordQueryScanPlan, the physical scan expression
// the memo-descent cost walk sees (RFC-184 W2).
func scanProvableMaxCard(plan *plans.RecordQueryScanPlan) (float64, bool) {
	if plan == nil {
		return 0, false
	}
	fullBind, provable := pkFullyEqualityBound(plan, nil)
	if !fullBind || !provable {
		return 0, false
	}
	multiplicity := properties.ProvenFullEqualityMultiplicity(
		plan.GetScanComparisons(), plan.GetKeyComponentTypes(),
		len(plan.GetPrimaryKeyValues()), properties.TupleKeyUnique,
	)
	if multiplicity.IsUnknown() {
		return 0, false
	}
	return float64(multiplicity.Value()), true
}

// indexProvableMaxCard is the logical-memo walk's plan-local cardinality
// policy: a stamped unique index with every key column equality-bound gets the
// shared physical multiplicity when it is provable (normally one, but not for
// signed-zero Cartesian probes or nullable NULL binds). The concrete walk additionally resolves metadata from its
// PlanContext; keeping this plan-local form here preserves the established
// logical-fallback comparison when no concrete root exists.
func indexProvableMaxCard(p *plans.RecordQueryIndexPlan) (float64, bool) {
	if p == nil || !p.IsUnique() {
		return 0, false
	}
	multiplicity := properties.ProvenFullEqualityMultiplicity(
		p.GetScanComparisons(), p.GetKeyComponentTypes(), len(p.GetColumnNames()),
		properties.SecondaryUniqueNullsDistinct,
	)
	if !multiplicity.IsUnknown() {
		return float64(multiplicity.Value()), true
	}
	return 0, false
}

func countResidualPredicatesWithContext(e expressions.RelationalExpression, ctx PlanContext) int {
	if ph, ok := e.(physicalPlanExpression); ok {
		if plan := ph.GetRecordQueryPlan(); plan != nil {
			return concreteResidualPredicatesWithContext(plan, ctx)
		}
	}
	count := 0
	countResidualPredicatesRec(e, &count, ctx)
	return count
}

func countResidualPredicatesRec(e expressions.RelationalExpression, count *int, ctx PlanContext) {
	if e == nil {
		return
	}
	// Mirror concreteResidualPredicatesWithContext: PredicatesFilter, legacy Filter, and a
	// materialized NLJ's join predicate are all residual conjuncts (#3). This
	// fallback only runs when the compared expression is not itself a physical
	// plan (the physical path takes concreteResidualPredicatesWithContext), so the counters
	// must agree on what a residual is.
	if plan, ok := e.(plans.RecordQueryPlan); ok {
		classification, known := classifyConcretePlan(plan)
		if !known {
			warnUnclassifiedPlanType(
				ctx,
				costModelDiagnosticResidual,
				plan,
				"counted as having zero residual predicates in the logical memo walk; classify its predicate payload",
			)
		} else {
			*count += countClassifiedResidualPredicates(plan, classification, ctx)
		}
	}
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		if child := firstPhysicalChild(ref); child != nil {
			countResidualPredicatesRec(child, count, ctx)
		}
	}
}

func countClassifiedResidualPredicates(
	plan plans.RecordQueryPlan,
	classification concretePlanClassification,
	ctx PlanContext,
) int {
	switch classification.residual {
	case concreteResidualNeutral:
		return 0
	case concreteResidualPredicateCNF:
		carrier, ok := plan.(expressions.RelationalExpressionWithPredicates)
		if !ok {
			warnUnclassifiedPlanType(
				ctx,
				costModelDiagnosticResidual,
				plan,
				"classified as residual-bearing but does not expose RelationalExpressionWithPredicates",
			)
			return 0
		}
		total := 0
		for _, predicate := range carrier.GetPredicates() {
			total += int(normalFormSize(predicate, false, normalFormCNF))
		}
		return total
	default:
		warnUnclassifiedPlanType(
			ctx,
			costModelDiagnosticResidual,
			plan,
			"classified residual kind has no predicate-count policy",
		)
		return 0
	}
}

// predicatesFilterIsFullPKPointProbe reports whether a PredicatesFilter over a full
// Scan is a single-record point probe: every primary-key column of the scanned record
// type has an equality conjunct in the filter (the scan itself carries no SARG bounds).
// This is the residual-filter representation Go uses for an IN-join PK probe / a
// `pk = <value>` lookup; Java SARGs the same access into the scan, where
// CardinalitiesProperty bounds it at 1. Returns false when the PK is unresolvable (no
// ctx) or any PK column lacks an equality conjunct — i.e. it never OVER-bounds.
func predicatesFilterIsFullPKPointProbe(pl *plans.RecordQueryPredicatesFilterPlan, scan *plans.RecordQueryScanPlan, ctx PlanContext) bool {
	if ctx == nil {
		return false
	}
	// The underlying scan must be an unbounded full scan — if it already SARGs the
	// PK, scanPlanProvableMaxCard handles the bound and this path is irrelevant.
	for _, cr := range scan.GetScanComparisons() {
		if cr != nil && !cr.IsEmpty() {
			return false
		}
	}
	recTypes := scan.GetRecordTypes()
	if len(recTypes) != 1 {
		return false
	}
	pkCols := ctx.GetPrimaryKeyColumns(recTypes[0])
	if len(pkCols) == 0 {
		return false
	}
	// The scanned row's exact physical layout. Filter construction normalizes
	// its own-row predicate fields onto this carrier, so the cost proof must use
	// the same authority rather than comparing them to the filter's historical
	// logical binding alias. The carrier handle is load-bearing: a separately
	// minted same-shaped `_current` belongs to another evaluation phase.
	provided, err := scan.ProvidedOutputLayout()
	if err != nil || provided == nil || provided.Carrier() == nil {
		return false
	}
	carrier := provided.Carrier()
	layout := carrier.FlowedType()
	frontier := values.OrdinalDomainOfType(layout)
	if !frontier.IsKnown() {
		return false
	}
	// Collect the columns the filter constrains by equality, BY IDENTITY.
	//
	// Keying this set by leaf name conflated a correlated OUTER reference with
	// the scanned record's own primary key whenever the two tables happen to
	// share a column name — the overwhelmingly common case, since `ID` is the
	// PK of nearly every table. `EXISTS (SELECT 1 FROM orders o WHERE p.id =
	// o.product_id)` put `p.ID` (a reference to the PRODUCTS row) into the set,
	// ORDERS' primary key `ID` found it there, and a full ORDERS scan was
	// declared a one-record point probe. That is criterion #2 handed a
	// cardinality bound of 1 for an unbounded access, which is exactly the
	// mis-ranking this bound exists to prevent, pointed the other way.
	//
	// An operand qualifies only if it reads THIS scan's row: its ordinal must
	// index this layout (the domain check), and its root must be either the
	// filter's logical inner alias or this scan's exact physical carrier. A
	// CHILDLESS operand carries the zero correlation, which by the
	// ColumnIdentity contract means "the value's own source" — that is this
	// row, so it qualifies; a QOV rooted at any OTHER quantifier/current phase
	// is an outer reference and does not.
	innerAlias := pl.GetInnerAlias()
	eqColumns := make(map[values.ColumnIdentity][]predicates.Comparison)
	for _, pred := range pl.GetPredicates() {
		cp, ok := pred.(*predicates.ComparisonPredicate)
		if !ok || cp.Comparison.Type != predicates.ComparisonEquals {
			continue
		}
		// The opposite side must be invariant over this filter's input row.
		// `id = ?` and `id = outer.id` bind one PK value for the whole scan;
		// `id = other_column` does not. Correlation membership alone cannot
		// distinguish them because a childless FieldValue intentionally carries
		// the zero correlation while still reading the current row.
		if !residualComparandIsRowInvariant(cp.Comparison.Operand, innerAlias) {
			continue
		}
		fv, ok := values.AsFieldValue(cp.Operand)
		if !ok {
			continue
		}
		id, ok := values.CorrelatedFieldIdentityIn(fv, frontier)
		if !ok {
			continue
		}
		if !residualFieldReadsScanCarrier(fv, id, innerAlias, carrier) {
			continue
		}
		key := id.WithCorrelation(values.CorrelationIdentifier{})
		eqColumns[key] = append(eqColumns[key], cp.Comparison)
	}
	physicalTypes, typesAligned := residualPrimaryKeyPhysicalTypes(scan, len(pkCols))
	if !typesAligned {
		return false
	}
	for i, pk := range pkCols {
		// The metadata name dies here (Java's FieldValue.resolveFieldPath,
		// FieldValue.java:270-298); downstream only the ordinal is compared.
		want, ok := values.OrdinalOfNameIn(layout, pk)
		if !ok {
			return false
		}
		comparisons := eqColumns[want]
		if len(comparisons) == 0 {
			return false
		}
		physicalType := values.Type(values.UnknownType)
		if i < len(physicalTypes) && physicalTypes[i] != nil {
			physicalType = physicalTypes[i]
		}
		atMostOne := false
		for _, comparison := range comparisons {
			merged := predicates.EmptyComparisonRange().Merge(&comparison)
			if merged.Complete() && properties.LogicalEqualityAtMostOnePhysicalKey(
				merged.Range, physicalType,
			) {
				atMostOne = true
				break
			}
		}
		if !atMostOne {
			return false
		}
	}
	return true
}

// residualFieldReadsScanCarrier proves the correlation component of a
// residual PK field. Logical/legacy spellings use the filter's declared inner
// alias (or zero for the old source-local form). Exact physical spellings use
// reserved current and must share the scan's owner-minted carrier handle; row
// shape and the reserved spelling alone do not identify an evaluation phase.
func residualFieldReadsScanCarrier(
	field values.FieldValue,
	identity values.ColumnIdentity,
	innerAlias values.CorrelationIdentifier,
	carrier values.QuantifiedObjectValue,
) bool {
	switch {
	case identity.Correlation.IsZero(), identity.Correlation == innerAlias:
		return true
	case identity.Correlation == values.CurrentCorrelation():
		root, rooted := values.AsQuantifiedObjectValue(field.ChildValue())
		return rooted && root == carrier
	default:
		return false
	}
}

// residualComparandIsRowInvariant proves that v has one value for the whole
// residual filter execution, rather than being recomputed from each scanned
// row. Constants and parameters are invariant. A value rooted in an outer
// quantifier is invariant as long as its tree mentions neither the filter's
// logical inner alias nor the selected child's reserved-current carrier, and
// contains no childless FieldValue (the legacy childless shape implicitly
// reads the current frontier row).
//
// Unknown childless Value kinds fail closed. For composite Values the Value
// contract is functional over Children(), so recursively invariant children
// are sufficient; this mirrors IsConstantValue's conservative structural
// walk while admitting parameters and outer correlations as runtime constants.
func residualComparandIsRowInvariant(
	v values.Value,
	innerAlias values.CorrelationIdentifier,
) bool {
	if v == nil {
		return false
	}
	correlated := values.GetCorrelatedToOfValue(v)
	if _, dependsOnInner := correlated[innerAlias]; dependsOnInner {
		return false
	}
	// Exact filter construction moves the logical inner alias onto the
	// selected child's reserved-current carrier. A comparand rooted there is
	// still recomputed for every scanned row (`K = K`), not an outer constant.
	// Current's kind is owner-reserved, so a named alias whose text happens to
	// be "_current" does not enter this branch.
	if _, dependsOnCurrent := correlated[values.CurrentCorrelation()]; dependsOnCurrent {
		return false
	}
	if values.IsConstantExpression(v) {
		return true
	}
	if _, isQOV := values.AsQuantifiedObjectValue(v); isQOV {
		// The inner alias was rejected above, so this QOV is bound outside the
		// filter execution and is invariant for every row of this scan.
		return true
	}
	if _, isField := values.AsFieldValue(v); isField {
		// Any inner-correlated field was rejected above. A remaining field is
		// rooted in an outer binding and is invariant for this scan execution.
		return true
	}
	switch v.(type) {
	case *values.ParameterValue, *values.ParameterObjectValue:
		return true
	case *values.QuantifiedRecordValue,
		*values.ObjectValue, *values.ScalarSubqueryValue,
		*values.ConstantObjectValue, *values.UnmatchedAggregateValue:
		// These are correlation-bearing leaves. The inner alias was rejected
		// above, so they name a value bound outside this filter execution.
		return true
	}
	children := v.Children()
	if len(children) == 0 {
		return false
	}
	for _, child := range children {
		if !residualComparandIsRowInvariant(child, innerAlias) {
			return false
		}
	}
	return true
}

// residualPrimaryKeyPhysicalTypes resolves a scan's authoritative physical PK
// types into the PlanContext's visible PK-coordinate order. The scan's
// structural PK Values and the context's PK columns are translations of the
// same primary-key expression, so their ordered coordinates are the identity;
// Field is only a display spelling and is deliberately never consulted. A plan
// may carry a leading structural RecordTypeValue prefix while its type vector
// either includes or omits that constant coordinate; alignPKTypesByPosition
// recognizes only those two explicit topologies.
func residualPrimaryKeyPhysicalTypes(
	scan *plans.RecordQueryScanPlan,
	visiblePKColumnCount int,
) ([]values.Type, bool) {
	if scan == nil || visiblePKColumnCount <= 0 {
		return nil, false
	}
	physicalTypes := scan.GetKeyComponentTypes()
	pkValues := scan.GetPrimaryKeyValues()
	if len(pkValues) == 0 {
		if len(physicalTypes) != visiblePKColumnCount {
			return nil, false
		}
		return append([]values.Type(nil), physicalTypes...), true
	}
	aligned, ok := alignPKTypesByPosition(pkValues, physicalTypes)
	if !ok {
		return nil, false
	}
	result := make([]values.Type, 0, visiblePKColumnCount)
	for i, component := range pkValues {
		if _, isRecordType := component.(*values.RecordTypeValue); isRecordType {
			if i != 0 {
				return nil, false
			}
			continue
		}
		field, isField := values.AsFieldValue(component)
		if !isField || field.ChildValue() == nil || field.Path().Len() != 1 {
			return nil, false
		}
		result = append(result, aligned[i])
	}
	if len(result) != visiblePKColumnCount {
		return nil, false
	}
	return result, true
}

// indexMetadata resolves an index plan's key-column names and uniqueness from the
// PlanContext's match candidates (matched by index name). Returns (nil, false) when
// ctx is nil or the candidate is not found — the conservative default (non-unique).
func indexMetadata(pl *plans.RecordQueryIndexPlan, ctx PlanContext) ([]string, bool) {
	if ctx == nil {
		return nil, false
	}
	name := pl.GetIndexName()
	for _, cand := range ctx.GetMatchCandidates() {
		if cand.CandidateName() == name {
			return cand.GetColumnNames(), cand.IsUnique()
		}
	}
	return nil, false
}

// scanPlanProvableMaxCard returns a primary scan's PROVABLE max cardinality and
// whether it is known. Full equality normally proves one, but signed-zero
// components can prove a larger checked multiplicity; a range, partial bind,
// or dynamic float scan is unknown. When the PK column count is resolvable via ctx, require the bound
// columns to cover the FULL primary key (a partial equality prefix of a composite PK is
// still a range, hence unbounded).
func scanPlanProvableMaxCard(pl *plans.RecordQueryScanPlan, ctx PlanContext) (float64, bool) {
	fullBind, provable := pkFullyEqualityBound(pl, ctx)
	if !fullBind || !provable {
		return 0, false
	}
	shape := properties.PhysicalEqualityShapeForComparisons(
		pl.GetScanComparisons(), pl.GetKeyComponentTypes(), true,
	)
	if shape.UnsupportedKnownNaN || shape.ProvenRowMultiplicity.IsUnknown() {
		return 0, false
	}
	return float64(shape.ProvenRowMultiplicity.Value()), true
}

// pkFullyEqualityBound is RFC-186 §2B's ONE shared full-PK-equality
// predicate — two subtly different inline gates in one file is how the
// composite-PK point-probe bug was born. fullBind reports that equality
// comparisons cover the FULL primary key (a partial equality prefix of a
// composite PK is still a range). provable reports whether the PK arity is
// known, independently of whether the scan is fully bound. Plan-stamped
// metadata is authoritative; a single-record-type ctx is the fallback.
func pkFullyEqualityBound(pl *plans.RecordQueryScanPlan, ctx PlanContext) (fullBind, provable bool) {
	if pl == nil {
		return false, false
	}
	comps := pl.GetScanComparisons()

	// Resolve the PK arity first, from either source. This helper answers only
	// whether logical equalities cover the key. Physical multiplicity is a
	// separate question answered by PhysicalEqualityShape in every caller: a
	// full signed-zero bind still covers the key, but proves a maximum of two
	// physical rows rather than one.
	pkLen := len(pl.GetPrimaryKeyValues())
	if pkLen == 0 {
		recordTypes := pl.GetRecordTypes()
		if ctx == nil || len(recordTypes) != 1 {
			return false, false
		}
		pkLen = len(ctx.GetPrimaryKeyColumns(recordTypes[0]))
		if pkLen == 0 {
			return false, false
		}
	}

	return properties.EqualityBoundsCoverKey(comps, pkLen), true
}

// indexPlanProvableMaxCard returns an index scan's PROVABLE max cardinality (1) and
// whether it is known: 1 ONLY when the index is UNIQUE and every index key column is
// equality-bound; otherwise unknown.
func indexPlanProvableMaxCard(pl *plans.RecordQueryIndexPlan, cols []string, unique bool) (float64, bool) {
	if !unique || len(cols) == 0 {
		return 0, false
	}
	multiplicity := properties.ProvenFullEqualityMultiplicity(
		pl.GetScanComparisons(), pl.GetKeyComponentTypes(), len(cols),
		properties.SecondaryUniqueNullsDistinct,
	)
	if !multiplicity.IsUnknown() {
		return float64(multiplicity.Value()), true
	}
	return 0, false
}

// unmatchedFieldsForIndex computes the UnmatchedFieldsCount contribution of an index
// plan: columnSize - numComparisons, where columnSize is the index's KEY column count and
// numComparisons = equality-bound count + 1 for a trailing inequality.
//
// Rationale (do NOT misattribute to Java): Java's UnmatchedFieldsCountProperty uses
// matchCandidate.getSargableAliases().size(), which for a value index INCLUDES the trimmed
// primary-key suffix — Java's columnSize is index-key + PK. Counting key-columns-only is
// nonetheless correct in GO because Go's match candidate (plan_context_builder.go) never
// folds the PK into its sargable aliases — it stores pkColumnNames separately, so the Go
// candidate's sargable surface IS the key columns. Adding the PK suffix here would
// over-count and penalize a fully-bound index probe vs a full scan, mis-ranking criterion
// #12 toward a full-scan join driver (the RFC-069 multiway regression). The real divergence
// is that Go's candidate omits the PK suffix; we match Go's candidate model, not paper a PK
// term over it. The clamp keeps it non-negative if a scan binds a PK-suffix range beyond its
// key columns (Java's invariant columnSize >= numComparisons).
func unmatchedFieldsForIndex(pl *plans.RecordQueryIndexPlan, cols []string) int {
	equalitySize := 0
	hasInequality := false
	for _, cr := range pl.GetScanComparisons() {
		if cr.IsEmpty() {
			continue
		}
		if cr.IsEquality() {
			equalitySize++
		} else {
			hasInequality = true
		}
	}
	numComparisons := equalitySize
	if hasInequality {
		numComparisons++
	}
	// columnSize is the index's KEY column count ONLY (not + primary key). Adding the
	// trailing PK overcounts and penalizes a fully-bound index probe (it shows
	// "unmatched" PK columns it never needs), so criterion #12 then prefers a
	// full-scan join driver over a correlated index probe — the RFC-069 multiway
	// regression. Matches the prior wrapper behaviour (len(columnNames) - boundCols).
	// The clamp keeps it non-negative when an index scan binds a PK-suffix range
	// beyond its key columns (Java's invariant: columnSize >= numComparisons).
	columnSize := len(cols)
	if columnSize < numComparisons {
		columnSize = numComparisons
	}
	return columnSize - numComparisons
}

// unmatchedFieldsForScan computes the UnmatchedFieldsCount contribution of a
// PRIMARY scan: PK-column-count minus numComparisons. Ports Java's
// UnmatchedFieldsCountProperty, which counts a RecordQueryScanPlan via
// commonPrimaryKey.getColumnSize() exactly like it counts an index plan via
// the index's key-column count — Go's port had ONLY the index-plan branch
// (this function did not exist), so a bare full scan (e.g. one driving an
// explicit in-memory sort to satisfy an ORDER BY that no index provides for
// free) silently scored 0 "unmatched fields" regardless of how few of its PK
// columns were bound, while a covering index scan used PURELY for ordering
// (every comparison empty — the index is walked only for the free sort
// order it provides, not for any WHERE-clause SARG) scored columnSize > 0.
// That is an apples-to-oranges comparison (only one side of the pair ever
// accrues a nonzero count), and once criterion #12 stopped being gated
// behind the in-memory-sort check (RFC-190 190.2 Part A/B), it let this
// asymmetry spuriously prefer the full-scan-plus-sort candidate over a
// well-targeted covering index scan the index already sorts for free — a
// real regression the golden diff caught (bytes.yaml `ORDER BY b` and
// siblings), traced to this missing branch by reading
// UnmatchedFieldsCountProperty.java line-for-line.
//
// Returns 0 (conservative, matching indexMetadata's not-found convention)
// when ctx is nil, the scan carries no record type, or ctx has no PK
// metadata for the type — the same "unknown metadata ⇒ no contribution"
// fallback the rest of this file uses (pkFullyEqualityBound,
// scanPlanProvableMaxCard).
func unmatchedFieldsForScan(pl *plans.RecordQueryScanPlan, ctx PlanContext) int {
	if ctx == nil || len(pl.GetRecordTypes()) == 0 {
		return 0
	}
	pkCols := ctx.GetPrimaryKeyColumns(pl.GetRecordTypes()[0])
	if len(pkCols) == 0 {
		return 0
	}
	equalitySize := 0
	hasInequality := false
	for _, cr := range pl.GetScanComparisons() {
		if cr.IsEmpty() {
			continue
		}
		if cr.IsEquality() {
			equalitySize++
		} else {
			hasInequality = true
		}
	}
	numComparisons := equalitySize
	if hasInequality {
		numComparisons++
	}
	columnSize := len(pkCols)
	if columnSize < numComparisons {
		columnSize = numComparisons
	}
	return columnSize - numComparisons
}

// concreteResidualPredicatesWithContext is Java's
// NormalizedResidualPredicateProperty.countNormalizedConjuncts over a concrete
// plan (PlanningCostModel.java:147): the CNF full size of the plan's residual
// predicate, 0 when it is a tautology. The residual is built bottom-up as Java's
// visitor builds it (NormalizedResidualPredicateProperty.java:92-121): an
// ordered union on values (Go's MergeSortUnion) ORs its legs' residuals, every
// other node ANDs its children's residuals with its own predicates, and
// tautologies are dropped at every node. A plain sum of per-node sizes is the
// AND case only, so a union whose legs share a residual counted each leg's
// copy, and lost to a single scan carrying both conjuncts where Java keeps the
// union.
func concreteResidualPredicatesWithContext(p plans.RecordQueryPlan, ctx PlanContext) int {
	residual := normalizedResidualPredicate(p, ctx)
	if residual == nil || predicates.IsTautology(residual) {
		return 0
	}
	return int(normalFormSize(residual, false, normalFormCNF))
}

// normalizedResidualPredicate is Java's NormalizedResidualPredicateVisitor
// over a concrete plan; nil stands for TRUE.
func normalizedResidualPredicate(p plans.RecordQueryPlan, ctx PlanContext) predicates.QueryPredicate {
	if p == nil {
		return nil
	}
	var terms []predicates.QueryPredicate
	keep := func(pred predicates.QueryPredicate) {
		if pred != nil && !predicates.IsTautology(pred) {
			terms = append(terms, pred)
		}
	}
	for _, child := range p.GetChildren() {
		keep(normalizedResidualPredicate(child, ctx))
	}
	if _, onValues := p.(*plans.RecordQueryMergeSortUnionPlan); onValues {
		// OrPredicate.orOrTrue: no leg residual is TRUE, one is itself.
		switch len(terms) {
		case 0:
			return nil
		case 1:
			return terms[0]
		}
		return predicates.NewOr(terms...)
	}
	classification, known := classifyConcretePlan(p)
	if !known {
		warnUnclassifiedPlanType(
			ctx,
			costModelDiagnosticResidual,
			p,
			"counted as having zero residual predicates; classify its predicate payload",
		)
	} else if classification.residual == concreteResidualPredicateCNF {
		// A materialized NLJ evaluates its join predicate per (outer, inner)
		// pair. It is residual just like PredicatesFilter and legacy Filter;
		// the shared taxonomy keeps the logical and concrete walks aligned.
		if carrier, ok := p.(expressions.RelationalExpressionWithPredicates); ok {
			for _, pred := range carrier.GetPredicates() {
				keep(pred)
			}
		} else {
			countClassifiedResidualPredicates(p, classification, ctx) // reports the misclassification
		}
	} else if classification.residual != concreteResidualNeutral {
		countClassifiedResidualPredicates(p, classification, ctx) // reports the missing policy
	}
	// AndPredicate.and: no conjunct is TRUE, one is itself.
	switch len(terms) {
	case 0:
		return nil
	case 1:
		return terms[0]
	}
	return predicates.NewAnd(terms...)
}
