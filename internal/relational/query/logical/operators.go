// Portions derived from FoundationDB Record Layer (LogicalOperator.java,
// QueryVisitor.java, RecordConstructorValue.java, Expressions.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package logical

import (
	"fmt"
	"slices"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/unicode15"
)

// ExistsSubquery pairs an existential alias with the logical plan for
// an EXISTS subquery. Carried on LogicalFilter so the Cascades
// translator can build ExistentialQuantifiers over the subquery plans.
type ExistsSubquery struct {
	Alias values.CorrelationIdentifier
	// FlowedType is the exact whole-row type of Plan. It is captured when the
	// subquery is built so every ExistsValue and existential Quantifier use one
	// stable type authority rather than re-deriving a placeholder type.
	FlowedType values.Type
	// Input owns the lowered producer and its scalar edges. Plan retains the
	// bound logical source/placement information; it is not rebuilt to type or
	// translate an attachment that already owns Input.
	Input         *ExistsInput
	Plan          LogicalOperator
	JoinPredicate predicates.QueryPredicate
	// KnownTruth is non-nil when the front-end can prove the EXISTS result from
	// relational cardinality alone. A non-grouped aggregate produces exactly one
	// row before pagination; applying a literal LIMIT/OFFSET therefore makes the
	// result statically TRUE (the row survives) or FALSE (the row is skipped).
	// LIMIT 0 is likewise empty for every supported inner shape. The translator
	// substitutes the constant in positive and negated WHERE consumers instead
	// of building a correlated semi-join. Nil means the result is data-dependent.
	KnownTruth predicates.TriBool
	// Constraint is an admission requirement, independent of dependency and
	// predicate placement. Only the completed owning clause can discharge it.
	Constraint ExistsConstraint
	consumers  ExistsConsumer
}

// ScalarSubquery pairs a correlation alias with the logical plan for
// a scalar subquery `(SELECT MAX(v) FROM t2)`. Carried on
// LogicalFilter and LogicalProject so the Cascades translator can
// build inner plans. The executor pre-evaluates these and binds the
// scalar result under Alias before evaluating the outer plan's
// predicates/projections.
type ScalarSubquery struct {
	Alias values.CorrelationIdentifier
	Plan  LogicalOperator
}

// CorrelatedScalarSubquery pairs a correlation alias with a logical
// plan for a correlated scalar subquery like
// `(SELECT COUNT(*) FROM orders o WHERE o.customer_id = c.id)`.
// The inner plan has the correlation predicate baked in as a filter
// child of the aggregate — the executor re-evaluates it per outer
// row via FlatMap. Carried on LogicalProject or LogicalFilter,
// depending on whether the scalar is consumed by SELECT or WHERE.
type CorrelatedScalarSubquery struct {
	Alias      values.CorrelationIdentifier
	InnerPlan  LogicalOperator
	InnerAlias string
	ScalarCol  string // output column name from the inner aggregate
	// StrictSingle is true when the source can produce multiple post-pagination
	// rows, so SQL standard at-most-one-row semantics apply: a second inner row
	// per outer row is a cardinality violation (21000), not silent truncation.
	// It is false when exact pagination caps a multi-row-capable source to 0/1,
	// or when the source is intrinsically <=1 (for example a non-grouped real
	// aggregate, for which even LIMIT >1 remains safe). Data-dependent LIMIT >1
	// is rejected before this IR until post-pagination scalar collapse exists.
	StrictSingle bool
}

// --- Leaf operators (no children) ----------------------------------

// LogicalScan reads a single table. Empty Alias means "use the table
// name as the source alias."
type LogicalScan struct {
	Source ScanSource
	Table  string
	Alias  string
	// TablePath preserves normalized identifier segments from the SQL parse
	// boundary. A quoted dotted name is one segment, not a template qualifier.
	// Nil denotes legacy programmatic input; non-nil empty is malformed.
	TablePath []string
	// Binding is the scan's binding correlation name when its FROM alias
	// DUPLICATES an earlier leg's at the same level ("" = the alias binds —
	// every non-duplicate leg). Carried from the
	// parser's single mint authority (assignFromLegBindingIDs); consumers
	// read it via sourceBinding and never re-derive binding identity from
	// the alias. The SQL alias stays the DISPLAY qualifier (sourceAlias).
	Binding string
}

// NewScan constructs a LogicalScan. SQL builders supply captured tablePath
// segments; synthesized alias references supply exactly one literal segment.
// Omitting tablePath retains the legacy string-only programmatic interface.
func NewScan(table, alias string, tablePath ...string) *LogicalScan {
	return &LogicalScan{Table: table, Alias: alias, TablePath: slices.Clone(tablePath)}
}

func (*LogicalScan) Children() []LogicalOperator { return []LogicalOperator{} }
func (s *LogicalScan) Explain(indent string) string {
	if s.Alias != "" && s.Alias != s.Table {
		return fmt.Sprintf("%sScan(%s AS %s)", indent, s.Table, s.Alias)
	}
	return fmt.Sprintf("%sScan(%s)", indent, s.Table)
}

// LogicalUnnest is a lateral array UNNEST source in the FROM list
// (`FROM t, t.arr AS x [AT ord]`). It is the RIGHT child of a lateral
// LogicalJoin whose LEFT child is the source `t` it correlates to. The
// translator lowers it to an Explode of the correlated array field under a
// FlatMap of the outer source. Mirrors Java's
// `LogicalOperator.generateCorrelatedFieldAccess`. RFC-142 R5.
type LogicalUnnest struct {
	// Segments is the un-flattened dotted name of the array source
	// (`["T1","ARR1"]` for `T1.arr1`). Segment 0 names the in-scope outer
	// source; the remaining segments name the array field on it. Kept
	// un-flattened (no re-split of a joined string) so the translator
	// resolves segment-by-segment against the scope.
	Segments []string
	// Binding carries the comma source's duplicate-alias binding id
	// (see LogicalScan.Binding) so the
	// TABLE-FIRST demotion (demoteQualifiedTableUnnest) can restore it on
	// the demoted LogicalScan. A genuine unnest consumes the same identity;
	// repeated SQL labels do not replace it or collapse element/ordinal
	// slots (RFC-256).
	Binding string
	// Alias is the AS alias (`x` in `... AS x`) bound to each unnested
	// element. Empty when the AS alias is omitted (AT-only form).
	Alias string
	// AtAlias is the AT ordinal alias (`ord` in `... AT ord`), empty when
	// absent. Its presence makes the Explode WITH ORDINALITY.
	AtAlias string
	// CorrelatedCollection is the already-resolved array Value over the outer
	// correlation. A lateral FROM leg binds it against its preceding FROM
	// prefix; a correlated primary source in EXISTS binds it against its outer
	// scope. Carrying the value preserves the owner, exact type and ordinal
	// path instead of resolving the syntax again during translation.
	CorrelatedCollection values.Value
	// EnclosingOwner records that a lateral FROM leg's collection resolved to a
	// source of an ENCLOSING query, not of this FROM (`EXISTS (SELECT 1 FROM h,
	// w.arr AS v)` over an outer w; Java's resolveCorrelatedIdentifier reads
	// the operators including the outer ones). The binder sets it from the
	// resolution; the translator explodes such a collection as it is, correlated
	// to the outer query, and declines a collection its FROM's left side does
	// not own unless this is set.
	EnclosingOwner bool
}

// UnnestBindingName reads a lateral source's runtime identity. A nonempty
// binding is the parser's collision-free identity; the empty-binding convention
// uses the captured AS/default name (AT for programmatic ordinal-only sources).
// Display aliases never replace a carried binding at a consumer.
func UnnestBindingName(binding, alias, atAlias string) string {
	if binding != "" {
		return unicode15.ToUpperString(binding)
	}
	if alias != "" {
		return unicode15.ToUpperString(alias)
	}
	return unicode15.ToUpperString(atAlias)
}

// UnnestOrdinalityNames names the two physical slots without changing their
// order. Semantic labels remain untouched. For AT-only input the visible ordinal
// keeps its name; only the hidden element is renamed on a collision.
func UnnestOrdinalityNames(alias, atAlias string) []string {
	if alias == "" {
		names := values.DedupFieldNames([]string{atAlias, values.OrdinalFieldName(0)})
		return []string{names[1], names[0]}
	}
	return values.DedupFieldNames([]string{alias, atAlias})
}

func (*LogicalUnnest) Children() []LogicalOperator { return []LogicalOperator{} }
func (u *LogicalUnnest) Explain(indent string) string {
	src := strings.Join(u.Segments, ".")
	suffix := ""
	if u.Alias != "" {
		suffix += " AS " + u.Alias
	}
	if u.AtAlias != "" {
		suffix += " AT " + u.AtAlias
	}
	return fmt.Sprintf("%sUnnest(%s%s)", indent, src, suffix)
}

// --- Unary operators (single child) --------------------------------

// LogicalFilter applies a WHERE/HAVING predicate to its child.
//
// Predicate is the preferred representation — a cascades
// QueryPredicate tree produced by the expr walker. When non-nil,
// Explain renders it via Predicate.Explain(), which yields the
// normalised form after simplification (tautology-folded, NOTs
// pushed to leaves, operands tree-walked).
//
// PredicateText is the fallback: the canonical source text of the
// WHERE expression. Used when the expression shape is out of the
// walker's scope (UnsupportedExpressionShapeError) or when the
// builder is constructed without a metadata-backed catalog (the
// catalog-less Explain path, which has no transaction in scope).
type LogicalFilter struct {
	// HasQualify preserves the owning block's clause provenance when QUALIFY
	// is combined with WHERE. Correlated EXISTS admission must not infer that
	// provenance from a predicate that may already have folded to a constant.
	HasQualify                 bool
	Input                      LogicalOperator
	Predicate                  predicates.QueryPredicate  // preferred when non-nil
	PredicateText              string                     // source-text fallback
	ExistsSubqueries           []ExistsSubquery           // subquery plans for EXISTS predicates
	ScalarSubqueries           []ScalarSubquery           // uncorrelated scalar plans (pre-evaluated)
	CorrelatedScalarSubqueries []CorrelatedScalarSubquery // correlated scalar plans (per-row LEFT scalar join)
}

// NewFilter constructs a text-only LogicalFilter — used by the
// non-catalog-aware logical-builder path where only canonical
// source text is available. Pair with NewFilterWithPredicate when
// a predicates.QueryPredicate tree is in scope (catalog-aware
// builder); the predicate-tree form takes precedence in Explain
// output when both are set.
func NewFilter(input LogicalOperator, pred string) *LogicalFilter {
	return &LogicalFilter{Input: input, PredicateText: pred}
}

// NewFilterWithPredicate constructs a LogicalFilter whose predicate
// is a cascades QueryPredicate tree. The text form is retained for
// diagnostics so Explain output stays stable even when the
// Predicate render differs from the source text (e.g. after
// tautology-folding).
func NewFilterWithPredicate(input LogicalOperator, pred predicates.QueryPredicate, text string) *LogicalFilter {
	return &LogicalFilter{Input: input, Predicate: pred, PredicateText: text}
}

func (f *LogicalFilter) Children() []LogicalOperator { return []LogicalOperator{f.Input} }
func (f *LogicalFilter) Explain(indent string) string {
	body := f.PredicateText
	if f.Predicate != nil {
		body = f.Predicate.Explain()
	}
	return fmt.Sprintf("%sFilter(%s)\n%s", indent, body, f.Input.Explain(indent+"  "))
}

// LogicalProject selects / renames columns and computes expressions.
// Each element of Projections is the canonical text of the projected
// expression or column name. Aliases (parallel slice) hold the output
// name; empty string means "use the underlying name."
//
// ProjectedValues (parallel to Projections) carries resolved Value
// trees when the catalog-aware builder successfully walks the ANTLR
// expression. nil slots mean the walker declined (unsupported shape)
// — the Cascades translator treats nil as "cannot translate" and
// returns nil for the whole query. Non-nil slots are used directly
// as projection Values in the Cascades plan.
type LogicalProject struct {
	Input           LogicalOperator
	Projections     []string
	Aliases         []string       // parallel to Projections; "" means no alias
	ProjectedValues []values.Value // parallel to Projections; nil slot = walker declined
	IsComputed      []bool         // parallel to Projections; true = expression, not plain column ref
	// SQLNames preserves semantic name presence independently of physical
	// aliases: an empty slot is unnamed, even when its emitted field is _N.
	// nil means names derive from the projection's authored references/aliases.
	SQLNames []string
	// AliasMinted is parallel to Aliases: true = the alias in that slot was
	// written by the MACHINERY, not by the user's `AS`. It is the provenance of
	// the name, carried, because the name's SHAPE cannot carry it: the
	// duplicated-bare-leaf dedup pins a projected reference's QUALIFIED
	// spelling ("A.K") as the alias so two same-named datum keys stay
	// distinguishable in the executor's row map, and a user is equally free to
	// write `AS "A.K"`. A consumer that decides between them by inspecting the
	// string gets the user's alias wrong, which is how `SELECT u.name AS
	// "U.NAME"` came to report the label NAME.
	//
	// Java needs no such marker because its internal column for a duplicate is
	// ANONYMOUS (Expressions.java:268-287) while the label is untouched; where
	// it genuinely needs two names for one column it carries a SEPARATE
	// construction-time field (Type.Record.Field.fieldStorageNameOptional,
	// Type.java:2826-2827,2897-2899) rather than recovering provenance from a
	// spelling later. Go's executor keys its row map by name, so the qualified
	// key must stay — deleting it returns ONE column for `SELECT a.k, b.k` —
	// and the provenance rides beside it instead.
	//
	// nil (or a short slice) reads as "user alias" for every slot it does not
	// cover: a machinery mint is the exceptional case and states itself.
	AliasMinted []bool
	// AliasSources is parallel to AliasMinted. A present entry is the
	// STRUCTURED authored source identity captured at the instant the machinery
	// minted that slot's alias. It is not the later physical Value owner: a
	// projection Value can be reanchored onto `_current` while the alias remains
	// the datum key minted from source A. A short/nil vector means the source was
	// not captured; consumers must never reconstruct it from alias text.
	AliasSources []values.ProjectionAliasSource
	// SQLNameAuthored is parallel to Projections: true = the SQL name the slot
	// publishes was written by the statement — an explicit `AS`, or an
	// un-aliased reference to a column whose own name was (an unnest's AS/AT
	// alias, a derived table's or CTE's authored label). Aliases cannot say
	// this: the builder fills an un-aliased reference's slot with the selected
	// attribute's inherited name. A derived table or CTE over this projection
	// publishes an authored slot as semantic.Column.SQLAuthored, which
	// resolution compares exactly. nil (or a short slice) reads as NOT
	// authored — the descriptor-name reading, which keeps the relaxed pass.
	SQLNameAuthored []bool
	// AggregateOutputOrdinals is the exact native [group keys..., aggregate
	// calls...] input slot for each post-aggregate projection item. A negative
	// entry marks a computed item whose Value tree is bound separately. nil
	// means this is not the SQL aggregate-output boundary. Keeping this
	// identity separate from Projections/Aliases prevents a group key and an
	// aggregate alias with the same spelling from being rebound by name.
	AggregateOutputOrdinals []int
	// InputOrdinals is a complete positional projection contract for machinery
	// boundaries that are created before their input quantifier exists (for
	// example a CTE column-list rename). The logical node deliberately leaves
	// the corresponding ProjectedValues nil; cascades translation resolves each
	// slot against the real input quantifier's exact flowed object value. nil
	// means no such positional boundary.
	InputOrdinals []int
	// AggregateSlots is parallel to Projections; true = the slot's value tree
	// CONTAINS an aggregate. Captured pre-rewrite, where the *AggregateValue
	// node is still present (rewriteAggregateValuesInTree destructively replaces
	// it with a typed FieldValue). Read once by the INSERT…SELECT promotion guard
	// to identify reliably-typed aggregate-result columns — plain columns are
	// concrete-typed too (ResolveIdentifier), so type-presence cannot
	// discriminate. A bridge until the Java end-state (PromoteValue projection
	// nodes), which dissolves this marker.
	AggregateSlots             []bool
	ScalarSubqueries           []ScalarSubquery           // uncorrelated scalar subquery plans (pre-evaluated)
	CorrelatedScalarSubqueries []CorrelatedScalarSubquery // correlated scalar subquery plans (re-evaluated per outer row via FlatMap)
	// ProjectionRefs is parallel to Projections and carries the parse-tree
	// SEGMENTS of a plain column item — the same triple SortKey and GroupKey
	// already carry, for the same reason (RFC-197: qualification is FullId
	// SEGMENT COUNT, never a scan of the rendered name).
	//
	// Projections is a RENDERING. `A.B` written as a qualified reference and
	// `"A.B"` written as one quoted identifier are the same bytes, so a consumer
	// that recovers the qualifier by slicing at the first dot cannot tell a
	// reference to source A from a column literally so named — it manufactures a
	// qualifier out of a name and resolves against the wrong row. The segments
	// are what the parser actually saw, so they decide it.
	//
	// A zero entry means "no segments": a computed item, a sentinel slot, or a
	// producer that has not been taught to capture them. Consumers must treat
	// that as "unknown", never as "not qualified" — the ONLY safe reading of an
	// absent segment triple is to fall back to whatever the rendered name
	// supported before.
	ProjectionRefs []ColumnRef
}

// ColumnRef is the parse-tree segment triple of a plain column reference.
// Present mirrors SortKey/GroupKey's convention of a populated Bare, made
// explicit because an unqualified reference and an uncaptured one are otherwise
// the same zero value and mean opposite things.
type ColumnRef struct {
	Present   bool
	Bare      string // last segment
	Qualifier string // leading segment(s); "" when unqualified
	Qualified bool   // parse-tree segment count > 1
}

// ColumnRefFor states a segment triple against the name that was actually
// RENDERED for it, and is the only way a ColumnRef should be built from a
// producer's fields.
//
// The reconciliation is the invariant, not a formality. The rendered name is
// not always the segments joined: the derived-table shell strips a `X.`
// qualifier prefix off the rendering, and a rebase can rewrite a key's text
// entirely. A triple describing a DIFFERENT string than the one downstream
// carries is worse than no triple, because it is trusted — told a bare `ID` is
// qualified by X, a consumer looks for leg X's ID instead of the flat column
// the shell just produced.
//
// So Present is claimed only when the triple demonstrably spells the rendered
// name. Anything else reads as "not captured", which every consumer already
// handles by keeping the behaviour it had.
//
// It lives here rather than beside any one producer because three of them now
// build these — projected columns, ORDER BY keys and aggregate operands — and
// three copies of an invariant is three chances for one to drift.
func ColumnRefFor(bare, qualifier string, qualified bool, rendered string) ColumnRef {
	if bare == "" || rendered == "" {
		return ColumnRef{}
	}
	if unicode15.EqualFold(rendered, bare) {
		// Either the reference was never qualified, or a prefix strip removed
		// the qualifier — in both cases what survives is ONE segment.
		return ColumnRef{Present: true, Bare: bare}
	}
	if qualified && unicode15.EqualFold(rendered, qualifier+"."+bare) {
		return ColumnRef{Present: true, Bare: bare, Qualifier: qualifier, Qualified: true}
	}
	return ColumnRef{}
}

// Ref is the SortKey's segment triple, reconciled against its canonical text.
// A positional or computed key captures nothing: its Expr is a rendering only,
// and BareRef is what says so.
func (k SortKey) Ref() ColumnRef {
	if k.Pos > 0 {
		return ColumnRef{}
	}
	return ColumnRefFor(k.Bare, k.Qualifier, k.Qualified, k.Expr)
}

// Ref is the GroupKey's segment triple, reconciled against its display text.
func (g GroupKey) Ref() ColumnRef {
	return ColumnRefFor(g.Bare, g.Qualifier, g.Qualified, g.Display)
}

func NewProject(input LogicalOperator, projs, aliases []string) *LogicalProject {
	return &LogicalProject{Input: input, Projections: projs, Aliases: aliases}
}

func (p *LogicalProject) Children() []LogicalOperator { return []LogicalOperator{p.Input} }
func (p *LogicalProject) Explain(indent string) string {
	parts := make([]string, len(p.Projections))
	for i, pj := range p.Projections {
		if i < len(p.Aliases) && p.Aliases[i] != "" {
			parts[i] = fmt.Sprintf("%s AS %s", pj, p.Aliases[i])
		} else {
			parts[i] = pj
		}
	}
	return fmt.Sprintf("%sProject(%s)\n%s", indent, strings.Join(parts, ", "), p.Input.Explain(indent+"  "))
}

// SortDir distinguishes ASC (default) from DESC.
type SortDir int

const (
	SortAsc SortDir = iota
	SortDesc
)

func (d SortDir) String() string {
	if d == SortDesc {
		return "DESC"
	}
	return "ASC"
}

// SortKey is one ORDER BY entry.
type SortKey struct {
	Expr       string // canonical text
	Dir        SortDir
	NullsFirst bool
	Value      values.Value // resolved Value expression (nil = use text as FieldValue)
	// Pos is a selected output's 1-based position; 0 means no slot selected.
	// ORDER BY <n>, a resolved SELECT alias, and a resolved UNION output name
	// use the same slot-binding mechanism. Authored numeric syntax remains in
	// the parser's orderByClause, independently of this semantic address.
	// The translator bakes a surviving Pos directly to the output slot, without
	// reinterpreting its rendered spelling as another alias or expression.
	Pos int
	// AggregateOutputOrdinal is an exact address into the grouped input's
	// native [keys..., calls...] row. The bool distinguishes native slot zero
	// from an unset field. It is used when the visible aggregate Project is
	// deliberately above ORDER BY.
	AggregateOutputOrdinal    int
	HasAggregateOutputOrdinal bool
	// AggregateOutputValueExact marks Value as a validated structural draft
	// over the aggregate's grouping keys and calls. The translator binds that
	// draft to its real aggregate-row owner; generic sort rebasing must not
	// overwrite it by name.
	AggregateOutputValueExact bool
	// Bare/Qualifier/Qualified: parse-tree segments of a plain column
	// reference key; zero values for positional and expression keys (their
	// Expr is a rendering only). Qualification is FullId SEGMENT COUNT.
	Bare      string
	Qualifier string
	Qualified bool
	// Segs is the FULL ordered segment list of the reference (`a.n.sk` ->
	// [A N SK]). Resolution consumes Segs; Qualifier is a rendering that
	// cannot say where one segment ends and the next begins, so a deeper
	// reference resolved through it looks for a source named "A.N".
	Segs []string
	// BareRef marks a key whose source text is a plain ONE-segment column
	// reference — the only shape SQL binds to an output alias. False for
	// qualified references (`ORDER BY d.x`), aggregates and computed
	// expressions: their canonical renderings ("X" after qualifier
	// stripping, "SUM(S.SCORE)") are indistinguishable from a delimited
	// alias's spelling, so alias-binding passes REQUIRE BareRef instead of
	// inspecting Expr text.
	BareRef bool
}

// LogicalSort sorts its child rows by the given keys.
type LogicalSort struct {
	Input LogicalOperator
	Keys  []SortKey
}

func NewSort(input LogicalOperator, keys []SortKey) *LogicalSort {
	return &LogicalSort{Input: input, Keys: keys}
}

func (s *LogicalSort) Children() []LogicalOperator { return []LogicalOperator{s.Input} }
func (s *LogicalSort) Explain(indent string) string {
	parts := make([]string, len(s.Keys))
	for i, k := range s.Keys {
		parts[i] = fmt.Sprintf("%s %s", k.Expr, k.Dir.String())
	}
	return fmt.Sprintf("%sSort(%s)\n%s", indent, strings.Join(parts, ", "), s.Input.Explain(indent+"  "))
}

// LogicalLimit caps the row count, optionally after skipping Offset.
// Negative Limit means "no limit" (pure offset).
//
// LimitValue is an OPTIONAL runtime row cap (RFC-156 parameterized vector rank
// limit `... <= ?`): when non-nil the cap is evaluated at execution against the
// bound parameters and Limit is the no-cap sentinel (-1).
type LogicalLimit struct {
	Input      LogicalOperator
	Limit      int64
	Offset     int64
	LimitValue values.Value
}

func NewLimit(input LogicalOperator, limit, offset int64) *LogicalLimit {
	return &LogicalLimit{Input: input, Limit: limit, Offset: offset}
}

// NewRuntimeLimit builds a LIMIT whose row cap is a runtime Value (evaluated at
// execution). The static Limit is the no-cap sentinel (-1).
func NewRuntimeLimit(input LogicalOperator, limitValue values.Value, offset int64) *LogicalLimit {
	return &LogicalLimit{Input: input, Limit: -1, Offset: offset, LimitValue: limitValue}
}

// FoldTransparentUnaryInput returns (input, true) when op is a fold-transparent
// unary operator — one the RFC-141 projected-EXISTS fold descends THROUGH to
// reach the existential filter without changing the row shape. Only Sort and
// Limit qualify (a Project/Join/Aggregate/Distinct/Union reshapes the rows and is
// NOT fold-transparent). This is the SINGLE source of truth for the transparency
// set: both the translator's `findExistsFilterUnderUnaryChain` (which folds the
// projection through the chain) and the generator's `existsFilterReachableForFold`
// (which rejects a projected EXISTS the fold cannot reach) consult it, so the two
// can never silently diverge. Returns (nil, false) for any non-transparent op.
func FoldTransparentUnaryInput(op LogicalOperator) (LogicalOperator, bool) {
	switch o := op.(type) {
	case *LogicalSort:
		return o.Input, true
	case *LogicalLimit:
		return o.Input, true
	default:
		return nil, false
	}
}

func (l *LogicalLimit) Children() []LogicalOperator { return []LogicalOperator{l.Input} }
func (l *LogicalLimit) Explain(indent string) string {
	if l.LimitValue != nil {
		return fmt.Sprintf("%sLimit(%s)\n%s", indent, values.ExplainValue(l.LimitValue), l.Input.Explain(indent+"  "))
	}
	// Negative Limit means "no cap" — plan output reads better as
	// Offset(N) than as Limit(-1 offset N).
	if l.Limit < 0 {
		return fmt.Sprintf("%sOffset(%d)\n%s", indent, l.Offset, l.Input.Explain(indent+"  "))
	}
	if l.Offset > 0 {
		return fmt.Sprintf("%sLimit(%d offset %d)\n%s", indent, l.Limit, l.Offset, l.Input.Explain(indent+"  "))
	}
	return fmt.Sprintf("%sLimit(%d)\n%s", indent, l.Limit, l.Input.Explain(indent+"  "))
}

// LogicalDistinct removes duplicate rows from its input.
type LogicalDistinct struct {
	Input LogicalOperator
}

func NewDistinct(input LogicalOperator) *LogicalDistinct {
	return &LogicalDistinct{Input: input}
}

func (d *LogicalDistinct) Children() []LogicalOperator { return []LogicalOperator{d.Input} }
func (d *LogicalDistinct) Explain(indent string) string {
	return fmt.Sprintf("%sDistinct\n%s", indent, d.Input.Explain(indent+"  "))
}
