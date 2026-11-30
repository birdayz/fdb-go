package embedded

import (
	"maps"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

type bindingSet map[values.CorrelationIdentifier]struct{}

// boundQuery is the return value of query construction, not visitor scratch.
// Plan owns resolved clauses and the retained FROM/CTE/attachment graph. Free is
// derived before existential normalization, including output-only references.
// Parent retains the actual lexical frame, independently of restored WITH maps.
type boundQuery struct {
	plan   logical.LogicalOperator
	parent []semantic.ScopeSource
	free   bindingSet
}

func (p *existsSubqueryPlanner) bindQuery(q antlrgen.IQueryContext) (*boundQuery, error) {
	// OVER is erased by aggregate construction. Bound classification must not
	// depend on a caller having already run the public SQL validation pre-pass.
	if err := expr.RejectWindowedAggregate(q); err != nil {
		return nil, err
	}
	visitor, err := p.newSubqueryVisitor()
	if err != nil {
		return nil, err
	}
	plan, err := visitor.VisitQuery(q)
	if err == nil {
		err = expr.RejectArrayAggOrderBy(q)
	}
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "bound query has no logical plan")
	}
	if err := demoteQualifiedTableUnnest(plan, p.effectiveTemplateName(), p.md); err != nil {
		return nil, err
	}
	if err := resolveQualifiedTableNames(plan, p.effectiveTemplateName()); err != nil {
		return nil, err
	}
	logical.BindCTESources(plan, p.cteProducers)
	return newBoundQuery(plan, visitor.enclosingScope)
}

// newBoundQuery seals a constructed graph before either scalar or existential
// consumers classify it. Both use the same logical dependency property; memo
// translation is not a prerequisite for deciding whether a query is correlated.
func newBoundQuery(plan logical.LogicalOperator, enclosing *semantic.Scope) (*boundQuery, error) {
	logical.BindCTESources(plan, logical.CTERegistry{})
	property, err := boundDependencies(plan, make(map[*logical.CTEProducer]bindingSet))
	if err != nil {
		return nil, err
	}
	var parent []semantic.ScopeSource
	for frame := enclosing; frame != nil; frame = frame.Parent() {
		for _, source := range frame.Sources() {
			source.HiddenColumns = maps.Clone(source.HiddenColumns)
			source.AdditionalQualifiers = append([]semantic.Identifier(nil), source.AdditionalQualifiers...)
			source.NamePath = append([]semantic.Identifier(nil), source.NamePath...)
			parent = append(parent, source)
		}
	}
	if err := validateBoundDependencies(property.free, parent); err != nil {
		return nil, err
	}
	return &boundQuery{plan: plan, parent: parent, free: property.free}, nil
}

// validateBoundDependencies distinguishes an inherited binding from a missing
// attachment owner. An orphan generated identifier cannot classify as an
// independent subquery just because it is absent from the lexical parent.
func validateBoundDependencies(free bindingSet, parent []semantic.ScopeSource) error {
	inherited := make(bindingSet, len(parent))
	for _, source := range parent {
		name := source.CorrelationName
		if name == "" {
			name = source.Alias.Name()
		}
		inherited[values.NamedCorrelationIdentifier(name)] = struct{}{}
	}
	for id := range free {
		if _, found := inherited[id]; !found {
			return api.NewErrorf(api.ErrCodeInternalError, "bound query reference %s has no source or attachment owner", id)
		}
	}
	return nil
}

type boundProperty struct {
	free  bindingSet
	local bindingSet
}

func sourceBindingName(op logical.LogicalOperator) string {
	switch node := op.(type) {
	case *logical.LogicalScan:
		if node.Binding != "" {
			return node.Binding
		}
		if node.Alias != "" {
			return node.Alias
		}
		return node.Table
	case *logical.LogicalInlineValues:
		if node.Binding != "" {
			return node.Binding
		}
		return node.Alias
	case *logical.LogicalUnnest:
		return logical.UnnestBindingName(node.Binding, node.Alias, node.AtAlias)
	case *logical.LogicalCTE:
		if node.PreserveMainSource {
			return sourceBindingName(node.Main)
		}
		if node.Binding != "" {
			return node.Binding
		}
		return node.Name()
	}
	return ""
}

func unionBindings(dst bindingSet, src bindingSet) {
	for id := range src {
		dst[id] = struct{}{}
	}
}

func addBoundValue(own bindingSet, v values.Value) {
	unionBindings(own, values.GetCorrelatedToOfValue(v))
}

func addBoundPred(own bindingSet, p predicates.QueryPredicate) {
	if p != nil {
		unionBindings(own, predicates.GetCorrelatedToOfPredicate(p))
	}
}

// boundDependencies is the logical analogue of Java's quantifier property:
// local value references lose only their satisfying binders; child dependencies
// cross non-correlating boundaries unchanged. CTE definitions are evaluated in
// their defining registry and contribute only at an actual scan of that body.
// No translation, parser walk, undefined-column retry, or SQL-name veto occurs.
func boundDependencies(op logical.LogicalOperator, ctes map[*logical.CTEProducer]bindingSet) (boundProperty, error) {
	if ctes == nil {
		logical.BindCTESources(op, logical.CTERegistry{})
		ctes = make(map[*logical.CTEProducer]bindingSet)
	}
	r := boundProperty{free: make(bindingSet), local: make(bindingSet)}
	own := make(bindingSet)
	var scalar []logical.ScalarSubquery
	var correlated []logical.CorrelatedScalarSubquery
	var existential []logical.ExistsSubquery
	var children []logical.LogicalOperator
	switch node := op.(type) {
	case *logical.LogicalScan:
		if err := boundScanCTEDependencies(node, &r, ctes); err != nil {
			return r, err
		}
	case *logical.LogicalInlineValues:
		if node.StreamValue() != nil {
			addBoundValue(own, node.StreamValue())
		} else {
			addBoundValue(own, node.CollectionValue())
		}
		r.local[values.NamedCorrelationIdentifier(unicode15.ToUpperString(sourceBindingName(node)))] = struct{}{}
	case *logical.LogicalUnnest:
		addBoundValue(own, node.CorrelatedCollection)
		r.local[values.NamedCorrelationIdentifier(unicode15.ToUpperString(sourceBindingName(node)))] = struct{}{}
	case *logical.LogicalCTE:
		return boundDependencies(node.Main, ctes)
	case *logical.LogicalUnion:
		for _, branch := range node.Inputs {
			property, err := boundDependencies(branch, ctes)
			if err != nil {
				return r, err
			}
			unionBindings(r.free, property.free)
		}
		return r, nil
	case *logical.LogicalFilter:
		children = []logical.LogicalOperator{node.Input}
		addBoundPred(own, node.Predicate)
		scalar, correlated, existential = node.ScalarSubqueries, node.CorrelatedScalarSubqueries, node.ExistsSubqueries
	case *logical.LogicalProject:
		children = []logical.LogicalOperator{node.Input}
		for _, value := range node.ProjectedValues {
			addBoundValue(own, value)
		}
		scalar, correlated = node.ScalarSubqueries, node.CorrelatedScalarSubqueries
	case *logical.LogicalSort:
		children = []logical.LogicalOperator{node.Input}
		for _, key := range node.Keys {
			addBoundValue(own, key.Value)
		}
	case *logical.LogicalLimit:
		children = []logical.LogicalOperator{node.Input}
		addBoundValue(own, node.LimitValue)
	case *logical.LogicalDistinct:
		children = []logical.LogicalOperator{node.Input}
	case *logical.LogicalAggregate:
		children = []logical.LogicalOperator{node.Input}
		for _, key := range node.GroupKeys {
			addBoundValue(own, key.Value)
		}
		for _, operand := range node.AggregateOperands {
			addBoundValue(own, operand)
		}
		addBoundPred(own, node.HavingPredicate)
		scalar, existential = node.HavingScalarSubqueries, node.HavingExistsSubqueries
	case *logical.LogicalJoin:
		children = []logical.LogicalOperator{node.Left, node.Right}
		if pred, ok := node.OnPredicate.(predicates.QueryPredicate); ok {
			addBoundPred(own, pred)
		}
		existential = node.OnExistsSubqueries
	case *logical.LogicalSingleton:
	default:
		return r, api.NewErrorf(api.ErrCodeUnsupportedQuery, "no bound dependency property for %T", op)
	}
	if err := boundChildDependencies(&r, children, ctes); err != nil {
		return r, err
	}
	if err := boundSubqueryEdgesDependencies(&r, own, scalar, correlated, existential, ctes); err != nil {
		return r, err
	}
	// FROM joins satisfy lateral dependencies; ordinary unary wrappers cannot
	// satisfy a dependency originating inside their input's definition.
	if _, join := op.(*logical.LogicalJoin); join {
		for id := range r.local {
			delete(r.free, id)
		}
	}
	for id := range own {
		if _, bound := r.local[id]; !bound {
			r.free[id] = struct{}{}
		}
	}
	return r, nil
}

func boundScanCTEDependencies(node *logical.LogicalScan, r *boundProperty, ctes map[*logical.CTEProducer]bindingSet) error {
	// A recursive CTE's reference to itself, met while its body is still
	// being built, has no body yet; its free bindings are that body's,
	// which the enclosing walk already counts.
	if producer := node.Source.Producer(); producer != nil && producer.Body() != nil {
		if _, found := ctes[producer]; !found {
			ctes[producer] = make(bindingSet)
			body, err := boundDependencies(producer.Body(), ctes)
			if err != nil {
				return err
			}
			ctes[producer] = body.free
		}
		unionBindings(r.free, ctes[producer])
	}
	r.local[values.NamedCorrelationIdentifier(unicode15.ToUpperString(sourceBindingName(node)))] = struct{}{}
	return nil
}

func boundChildDependencies(r *boundProperty, children []logical.LogicalOperator, ctes map[*logical.CTEProducer]bindingSet) error {
	for _, child := range children {
		property, err := boundDependencies(child, ctes)
		if err != nil {
			return err
		}
		unionBindings(r.free, property.free)
		unionBindings(r.local, property.local)
	}
	return nil
}

func boundSubqueryEdgesDependencies(
	r *boundProperty,
	own bindingSet,
	scalar []logical.ScalarSubquery,
	correlated []logical.CorrelatedScalarSubquery,
	existential []logical.ExistsSubquery,
	ctes map[*logical.CTEProducer]bindingSet,
) error {
	for _, edge := range scalar {
		property, err := boundDependencies(edge.Plan, ctes)
		if err != nil {
			return err
		}
		unionBindings(own, property.free)
		r.local[edge.Alias] = struct{}{}
		// Independent scalars are materialized before their owner's input is
		// evaluated. Their bindings satisfy surviving predicates inside that
		// input too; this is not permission to subtract source/CTE binders at
		// an ordinary unary boundary.
		delete(r.free, edge.Alias)
	}
	for _, edge := range correlated {
		property, err := boundDependencies(edge.InnerPlan, ctes)
		if err != nil {
			return err
		}
		unionBindings(own, property.free)
		r.local[edge.Alias] = struct{}{}
	}
	for _, edge := range existential {
		property, err := boundDependencies(edge.Plan, ctes)
		if err != nil {
			return err
		}
		refs := maps.Clone(property.free)
		if edge.JoinPredicate != nil {
			for id := range predicates.GetCorrelatedToOfPredicate(edge.JoinPredicate) {
				if _, local := property.local[id]; !local {
					refs[id] = struct{}{}
				}
			}
		}
		unionBindings(own, refs)
		r.local[edge.Alias] = struct{}{}
	}
	return nil
}

func (b *boundQuery) correlated() bool {
	for _, source := range b.parent {
		name := source.CorrelationName
		if name == "" {
			name = source.Alias.Name()
		}
		if _, found := b.free[values.NamedCorrelationIdentifier(name)]; found {
			return true
		}
	}
	return false
}

type loweredExists struct {
	plan       logical.LogicalOperator
	join       predicates.QueryPredicate
	truth      predicates.TriBool
	constraint logical.ExistsConstraint
	scalars    []logical.ScalarSubquery
	retained   []logical.ExistsSubquery
	free       bindingSet
}

// lowerBoundExists consumes only retained operators and resolved Values. It
// never reparses the child or publishes to the parent planner's registrations.
func lowerBoundExists(bound *boundQuery) (loweredExists, error) {
	out := loweredExists{plan: bound.plan, free: maps.Clone(bound.free)}
	if !bound.correlated() {
		return out, nil
	}
	var err error
	out.plan, err = stripExistsModifiers(bound.plan, &out)
	if err != nil {
		return out, err
	}
	out.plan, err = lowerExistsFilter(out.plan, bound.parent, &out)
	if err != nil {
		return out, err
	}
	// Projection elision and predicate extraction change the evaluation graph.
	// Re-derive over every retained edge, including scalars moved to the owner
	// and the attachment predicate; neither Plan alone nor the old free set is
	// the residual property.
	residual, err := boundDependencies(&logical.LogicalFilter{
		Input: out.plan, Predicate: out.join, ScalarSubqueries: out.scalars,
	}, nil)
	if err != nil {
		return out, err
	}
	if err := validateBoundDependencies(residual.free, bound.parent); err != nil {
		return out, err
	}
	out.free = residual.free
	if out.truth != nil {
		// A cardinality proof substitutes the result without evaluating the
		// existential input; it does not waive consumer admission.
		out.free = make(bindingSet)
	}
	return out, nil
}

func stripExistsModifiers(op logical.LogicalOperator, out *loweredExists) (logical.LogicalOperator, error) {
	switch node := op.(type) {
	case *logical.LogicalCTE:
		copy := *node
		var err error
		copy.Main, err = stripExistsModifiers(node.Main, out)
		return &copy, err
	case *logical.LogicalUnion:
		// A set-operation body keeps each branch's correlation inside
		// the branch, read from the outer binding, as Java evaluates it:
		// nothing is lifted to the attachment predicate.
		return node, nil
	case *logical.LogicalProject:
		return stripExistsModifiers(node.Input, out)
	case *logical.LogicalSort:
		return stripExistsModifiers(node.Input, out)
	case *logical.LogicalDistinct:
		return stripExistsModifiers(node.Input, out)
	case *logical.LogicalLimit:
		if node.LimitValue != nil {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery, "a correlated EXISTS with a planning-time unresolved LIMIT/OFFSET is not supported")
		}
		input, err := stripExistsModifiers(node.Input, out)
		if err != nil {
			return nil, err
		}
		if node.Limit == 0 || node.Offset > 0 && out.truth != nil {
			out.truth = predicates.TriFalse
		} else if node.Offset > 0 {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery, "a correlated EXISTS with data-dependent OFFSET is not supported")
		}
		return input, nil
	case *logical.LogicalAggregate:
		if node.HasHaving {
			// HAVING filters groups, so the aggregate cannot be dropped:
			// the body is kept whole, its correlations read from the
			// outer binding where they are, as a set-operation body is.
			return node, nil
		}
		if len(node.GroupKeys) == 0 {
			out.truth = predicates.TriTrue
		}
		return stripExistsModifiers(node.Input, out)
	}
	return op, nil
}

func lowerExistsFilter(op logical.LogicalOperator, parent []semantic.ScopeSource, out *loweredExists) (logical.LogicalOperator, error) {
	if cte, ok := op.(*logical.LogicalCTE); ok {
		copy := *cte
		var err error
		copy.Main, err = lowerExistsFilter(cte.Main, parent, out)
		return &copy, err
	}
	filter, ok := op.(*logical.LogicalFilter)
	if !ok {
		filter = &logical.LogicalFilter{Input: op}
	}
	if filter.HasQualify {
		// QUALIFY filters the finished rows, so nothing below it can be
		// lifted: the body is kept whole, its correlations read from the
		// outer binding where they are, as a HAVING body is.
		return op, nil
	}
	from, on, err := lowerBoundOn(filter.Input, parent)
	if err != nil {
		return nil, err
	}
	filterCopy := *filter
	filterCopy.Input = from
	filter = &filterCopy
	if len(filter.CorrelatedScalarSubqueries) != 0 {
		return nil, &CorrelatedExistsError{Message: "correlated EXISTS: a correlated scalar subquery inside an EXISTS WHERE clause is not supported"}
	}
	out.scalars = append(out.scalars, filter.ScalarSubqueries...)
	// An inner FROM source that reuses an outer source's name has its own
	// binding (the subquery's legs are minted, PlanVisitor.
	// assignDerivedSourceBindings), so a reference to it reads the inner
	// source, Java's inner shadow; nothing here is ambiguous, and the
	// predicate reaches Cascades unfolded (RFC-257 WS-E 5.4(a)).
	pred := andOfConjuncts(append(on, conjunctsOf(filter.Predicate)...))
	if pred == nil {
		return filter.Input, nil
	}
	if _, collection := filter.Input.(*logical.LogicalUnnest); collection {
		// A primary collection is already evaluated in its owner's frame.
		// Keep its element predicate on Explode so the existing fan-out
		// access rewrite sees the collection and predicate together.
		copy := *filter
		copy.Predicate = pred
		copy.ScalarSubqueries = nil
		return &copy, nil
	}
	inner := innerSourceAliases(filter.Input)
	if len(filter.ExistsSubqueries) != 0 {
		return lowerNestedExistsFilter(filter, pred, out), nil
	}
	outerOnly, rest := splitOuterOnlyConjuncts(pred, inner)
	out.join = rest
	if outerOnly != nil {
		return &logical.LogicalFilter{Input: filter.Input, Predicate: outerOnly}, nil
	}
	return filter.Input, nil
}

func lowerNestedExistsFilter(filter *logical.LogicalFilter, pred predicates.QueryPredicate, out *loweredExists) logical.LogicalOperator {
	nonExists := splitNonExistsPredicatesFromWalked(pred)
	// Existential associativity: ∃m∈M: ∃n∈N: P(m,n,o) is
	// ∃(m,n)∈M×N: P(m,n,o). Keep M even when only N reads o:
	// replacing the middle query by N loses M's empty-input constraint.
	// The inner producer is a retained edge, never retranslated here.
	if alias, positive := predicates.IsExistentialPredicate(pred); positive && len(filter.ExistsSubqueries) == 1 {
		edge := filter.ExistsSubqueries[0]
		if alias == edge.Alias && edge.KnownTruth == nil {
			out.join = edge.JoinPredicate
			out.constraint = edge.Constraint
			// P(m,n,o) ranges over M×N: the WHERE N's block folded into
			// its plan is the product's predicate. Left on N it would
			// make N a lateral leg of M, read below M's bindings
			// once the product is re-associated.
			if factor, where := productFactor(edge); where != nil {
				out.join = where
				return &logical.LogicalJoin{Left: filter.Input, Right: factor, Kind: logical.JoinInner}
			}
			out.retained = append(out.retained, edge)
			return &logical.LogicalJoin{Left: filter.Input, Right: edge.Plan, Kind: logical.JoinInner}
		}
	}
	// The non-EXISTS conjuncts, outer-only ones included, stay in the
	// attachment predicate, inside the existential, so every
	// consumer (NOT EXISTS, a projected EXISTS) reads them as Java
	// does (conformance "ExistsInnerShadowJavaProbe", the case1 and
	// projected rows).
	out.join = nonExists
	copy := *filter
	copy.Predicate = stripNonExistsPredicates(pred)
	copy.ScalarSubqueries = nil
	return &copy
}

// productFactor splits an EXISTS edge whose block WHERE was folded into its
// plan into the block's FROM and that WHERE. where is nil when the plan carries
// no such filter, or one with subquery riders whose bindings it owns.
func productFactor(edge logical.ExistsSubquery) (factor logical.LogicalOperator, where predicates.QueryPredicate) {
	if edge.JoinPredicate != nil {
		return edge.Plan, nil
	}
	factor = edge.Plan
	var conjuncts []predicates.QueryPredicate
	for {
		filter, ok := factor.(*logical.LogicalFilter)
		if !ok || filter.Predicate == nil || filter.HasQualify || len(filter.ExistsSubqueries) != 0 ||
			len(filter.ScalarSubqueries) != 0 || len(filter.CorrelatedScalarSubqueries) != 0 {
			break
		}
		conjuncts = append(conjuncts, filter.Predicate)
		factor = filter.Input
	}
	switch len(conjuncts) {
	case 0:
		return edge.Plan, nil
	case 1:
		return factor, conjuncts[0]
	}
	return factor, predicates.NewAnd(conjuncts...)
}
