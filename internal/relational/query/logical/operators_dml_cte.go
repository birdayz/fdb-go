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
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/unicode15"
)

// --- DML -----------------------------------------------------------

// LogicalInsert describes an INSERT into Table. Source is the row-
// producing child (a SELECT); Columns is the projected-column list
// (may be empty to mean "all columns").
//
// ValuesArray holds the literal VALUES rows as a Cascades array Value
// (an ArrayConstructorValue of one RecordConstructorValue per row),
// mutually exclusive with Source. The translator wraps it in an
// ExplodeExpression so INSERT … VALUES streams through the same
// Cascades path as INSERT … SELECT — matching Java's
// RecordConstructorValue → array → Explode → Insert shape. It is a
// typed Value rather than a child operator because the rows are built
// from evaluated literals (parameters are already substituted at plan
// time), which needs the connection's evaluation context the pure
// logical builder lacks.
type LogicalInsert struct {
	Table string
	// TablePath preserves the target's normalized identifier segments from
	// the SQL parse, as LogicalScan.TablePath does: a quoted dotted name is
	// one segment, not a template qualifier. Nil denotes legacy programmatic
	// input, resolved from Table by splitting.
	TablePath   []string
	Columns     []string
	Source      LogicalOperator
	ValuesArray values.Value
}

func NewInsert(table string, cols []string, source LogicalOperator) *LogicalInsert {
	return &LogicalInsert{Table: table, Columns: cols, Source: source}
}

func (i *LogicalInsert) Children() []LogicalOperator {
	if i.Source == nil {
		return []LogicalOperator{}
	}
	return []LogicalOperator{i.Source}
}

func (i *LogicalInsert) Explain(indent string) string {
	header := fmt.Sprintf("%sInsert(%s", indent, i.Table)
	if len(i.Columns) > 0 {
		header += "(" + strings.Join(i.Columns, ", ") + ")"
	}
	header += ")"
	if i.Source == nil {
		return header
	}
	return fmt.Sprintf("%s\n%s", header, i.Source.Explain(indent+"  "))
}

// LogicalUpdate updates Target rows matching Input with the per-col
// expression assignments in Sets.
type LogicalUpdate struct {
	Target string
	// TargetPath is the target's identifier segments (LogicalInsert.TablePath).
	TargetPath []string
	Sets       []Assignment
	Input      LogicalOperator // the scan + filter producing target rows
}

// Assignment is one SET clause entry. Expr is the canonical text (used
// for explain and as a fallback); Value is the resolved RHS expression
// Value (populated by the catalog-aware builder) that the executor
// evaluates against each target row. A nil Value means the text builder
// ran without catalog resolution.
type Assignment struct {
	// Column is the SET column's identifier for display, its segments joined
	// by '.' as Java prints an Identifier (`Ambiguous reference X.X.F`). It is
	// never parsed back: a quoted segment holding a dot would split wrong, so
	// every reader of the path reads Segments or the resolved FieldOrdinals.
	// Its readers are the refusals' messages and Explain.
	Column string
	// Segments is the SET column's identifier, one normalized segment per
	// part (a quoted part keeps its case and any '.').
	Segments []string
	Expr     string // canonical text
	Value    values.Value
	// FieldOrdinals and FieldNames are the target field the identifier
	// resolved to, set by the catalog-aware builder and read by everything
	// after it (nil until then): the column's position in the target
	// descriptor, then each struct field's position in the struct before it,
	// and the fields' names (user identifiers) along the way.
	FieldOrdinals []int
	FieldNames    []string
}

func NewUpdate(target string, sets []Assignment, input LogicalOperator) *LogicalUpdate {
	return &LogicalUpdate{Target: target, Sets: sets, Input: input}
}

func (u *LogicalUpdate) Children() []LogicalOperator {
	if u.Input == nil {
		return []LogicalOperator{}
	}
	return []LogicalOperator{u.Input}
}

func (u *LogicalUpdate) Explain(indent string) string {
	sets := make([]string, len(u.Sets))
	for i, a := range u.Sets {
		sets[i] = fmt.Sprintf("%s=%s", a.Column, a.Expr)
	}
	header := fmt.Sprintf("%sUpdate(%s SET %s)", indent, u.Target, strings.Join(sets, ", "))
	if u.Input == nil {
		return header
	}
	return fmt.Sprintf("%s\n%s", header, u.Input.Explain(indent+"  "))
}

// LogicalDelete removes rows matching Input from Target.
type LogicalDelete struct {
	Target string
	// TargetPath is the target's identifier segments (LogicalInsert.TablePath).
	TargetPath []string
	Input      LogicalOperator
}

func NewDelete(target string, input LogicalOperator) *LogicalDelete {
	return &LogicalDelete{Target: target, Input: input}
}

func (d *LogicalDelete) Children() []LogicalOperator {
	if d.Input == nil {
		return []LogicalOperator{}
	}
	return []LogicalOperator{d.Input}
}

func (d *LogicalDelete) Explain(indent string) string {
	header := fmt.Sprintf("%sDelete(%s)", indent, d.Target)
	if d.Input == nil {
		return header
	}
	return fmt.Sprintf("%s\n%s", header, d.Input.Explain(indent+"  "))
}

// --- LogicalSingleton (SELECT without FROM) ------------------------

// LogicalSingleton is a source containing one row with no public columns.
// Java's FROM-less source uses Explode([true]) with empty visible expressions;
// the translator hides that private BOOLEAN behind an empty-record projection.
// SELECT expressions belong to the ordinary LogicalProject above this source.
type LogicalSingleton struct{}

// NewSingleton constructs the one-row, zero-column FROM-less source.
func NewSingleton() *LogicalSingleton { return &LogicalSingleton{} }

func (*LogicalSingleton) Children() []LogicalOperator { return nil }

func (*LogicalSingleton) Explain(indent string) string { return indent + "Singleton()" }

// --- CTE -----------------------------------------------------------

// LogicalCTE retains a Common Table Expression declaration around a Main query.
// Its consumers select the shared producer through LogicalScan.Source.
type LogicalCTE struct {
	*CTEProducer
	// Alias retains a derived source's SQL qualifier independently of its
	// private CTE registration Name (empty = Name is also the qualifier).
	Alias string
	Main  LogicalOperator
	// PreserveMainSource marks a scope-only envelope: Name registers Body for
	// scans in Main, but the envelope does not replace Main's outward source
	// identity. Derived-table alias carriers leave it false because their
	// binding is the outward source identity.
	PreserveMainSource bool
	// Binding is the derived/CTE leg's binding correlation name when its
	// FROM alias duplicates an earlier leg's ("" = Name binds). See
	// LogicalScan.Binding.
	Binding string
}

type TraversalOrder int

// The zero value is ANY — a recursion with NO traversal clause leaves the
// order to the planner (Java TraversalStrategy.ANY: both the level union
// and the DFS join implement, the cost model picks). An EXPLICIT
// `TRAVERSAL ORDER level_order` is TraversalLevelOrder and PINS the level
// union (Java's LEVEL gates the DFS rule off) — the two were once
// conflated, which made the explicit clause unable to force the plan.
const (
	TraversalAnyOrder TraversalOrder = iota
	TraversalLevelOrder
	TraversalPreOrder
	TraversalPostOrder
)

// NewCTE constructs a LogicalCTE.
func NewCTE(name string, body, main LogicalOperator, recursive bool, options ...CTEOption) *LogicalCTE {
	return &LogicalCTE{CTEProducer: newCTEProducer(name, body, recursive, options...), Main: main}
}

// NewCTEReference retains a prepared declaration without copying its metadata.
func NewCTEReference(producer *CTEProducer, main LogicalOperator) *LogicalCTE {
	return &LogicalCTE{CTEProducer: producer, Main: main}
}

func (c *LogicalCTE) Children() []LogicalOperator {
	return []LogicalOperator{c.Body(), c.Main}
}

func (c *LogicalCTE) Explain(indent string) string {
	tag := "CTE"
	if c.Recursive() {
		tag = "RecursiveCTE"
	}
	header := fmt.Sprintf("%s%s(%s)", indent, tag, c.Name())
	return fmt.Sprintf("%s\n%s\n%s", header, c.Body().Explain(indent+"  "), c.Main.Explain(indent+"  "))
}

// --- DDL + passthrough ---------------------------------------------

// LogicalDDL wraps a DDL statement that has no meaningful tree
// shape (CREATE TABLE, DROP INDEX, …). Kind carries the DDL command
// ("CREATE TABLE" etc.) and Text the canonical source.
type LogicalDDL struct {
	Kind string
	Text string
}

func NewDDL(kind, text string) *LogicalDDL {
	return &LogicalDDL{Kind: kind, Text: text}
}

func (*LogicalDDL) Children() []LogicalOperator { return []LogicalOperator{} }
func (d *LogicalDDL) Explain(indent string) string {
	return fmt.Sprintf("%sDDL(%s: %s)", indent, d.Kind, d.Text)
}

// --- Lateral array UNNEST source resolution (RFC-142) ---------------------

// FindOuterScanTable resolves a lateral unnest's outer source alias to the
// scanned table name by matching a LogicalScan whose source alias is `alias`
// (case-insensitive) among the VISIBLE FROM-scope sources of the outer leg
// `op`. It is used to resolve the outer source of a lateral unnest
// (`FROM t, t.arr AS x` → the scan of `t`) so its proto descriptor can be
// inspected for the array field.
//
// The walk MUST NOT descend into a CTE / derived-table BODY. A derived table
// `(SELECT … FROM T1) AS d` lowers to a `LogicalCTE{Body: <…scan of T1…>,
// Main: Scan(d)}`; only `d` is a visible source — `T1` is hidden inside the
// body and out of scope. Descending into `Body` would match the hidden `T1`
// scan and explode a correlated array against a source the query can't see (a
// silent-wrong / mis-classification). So at a `LogicalCTE` we resolve ONLY
// against its `Main` (the visible alias projection), never its `Body`. This
// mirrors Java's `resolveCorrelatedIdentifier` resolving against
// `getLogicalOperatorsIncludingOuter()` — the in-scope quantifiers, not nested
// query bodies.
//
// Returns "" when no VISIBLE matching scan is found (a non-scan outer, or a
// name hidden behind a derived-table boundary), so the caller falls back to
// the table path.
func FindOuterScanTable(op LogicalOperator, alias string) string {
	want := unicode15.ToUpperString(alias)
	var walk func(LogicalOperator) string
	walk = func(o LogicalOperator) string {
		switch n := o.(type) {
		case *LogicalScan:
			a := n.Alias
			if a == "" {
				a = n.Table
			}
			if unicode15.EqualFold(a, want) {
				return n.Table
			}
			return ""
		case *LogicalUnnest:
			return ""
		case *LogicalCTE:
			// A derived table / CTE exposes ONLY its outer alias (its Main leg).
			// Do NOT descend into Body — the body's scans are out of scope.
			return walk(n.Main)
		default:
			for _, c := range o.Children() {
				if r := walk(c); r != "" {
					return r
				}
			}
			return ""
		}
	}
	return walk(op)
}

// FindOwnerUnnest returns the LogicalUnnest in the outer sub-plan `op` whose
// element (AS) alias matches `alias` — the OWNER of a CHAINED lateral unnest
// (`FROM t, t.arr AS x, x.sub AS y`: the second unnest's segment-0 `x` names
// the first unnest's element). Mirrors FindOuterScanTable's walk (does not
// descend into a CTE/derived Body — a derived table is its own FROM scope, so
// a chain rooted inside a derived body is out of scope), but matches unnest
// element aliases instead of scans. nil when no such prior unnest.
//
// The AT ordinal alias (`t.arr AS x AT o`) is deliberately NOT matched: `o`
// binds a scalar INTEGER ordinal, not a struct, so `o.sub` can never be a valid
// chain root. Matching it would misclassify `o.sub` as owned by this unnest and
// resolve `sub` against the ELEMENT's descriptor — emitting a plan that
// silently returns zero rows where Java rejects `o.sub` (a field access on a
// scalar). Only the AS element alias carries a chainable struct.
func FindOwnerUnnest(op LogicalOperator, alias string) *LogicalUnnest {
	var walk func(LogicalOperator) *LogicalUnnest
	walk = func(o LogicalOperator) *LogicalUnnest {
		switch n := o.(type) {
		case *LogicalUnnest:
			if unicode15.EqualFold(n.Alias, alias) {
				return n
			}
			return nil
		case *LogicalCTE:
			return walk(n.Main)
		default:
			for _, c := range o.Children() {
				if r := walk(c); r != nil {
					return r
				}
			}
			return nil
		}
	}
	return walk(op)
}

// IsUnnestOrdinalAlias reports whether `alias` names a prior lateral unnest's AT
// ORDINAL alias (`t.arr AS x AT o` → `o`) in the outer sub-plan `op`. That alias
// binds a scalar INTEGER ordinal, so a field access on it (`o.sub`) is a
// resolution error, not a chainable source — the caller surfaces the honest
// UNDEFINED_COLUMN Java produces instead of the generic unnest fallback. Same
// walk as FindOwnerUnnest (no CTE-Body descent), matching the AT alias only.
func IsUnnestOrdinalAlias(op LogicalOperator, alias string) bool {
	var walk func(LogicalOperator) bool
	walk = func(o LogicalOperator) bool {
		switch n := o.(type) {
		case *LogicalUnnest:
			return n.AtAlias != "" && unicode15.EqualFold(n.AtAlias, alias)
		case *LogicalCTE:
			return walk(n.Main)
		default:
			for _, c := range o.Children() {
				if walk(c) {
					return true
				}
			}
			return false
		}
	}
	return walk(op)
}

// OuterSourceIsDerivedTable reports whether `alias` (a lateral unnest's
// segment-0 outer source name) is bound, in the outer sub-plan `op`, to a
// DERIVED-TABLE / CTE leg — i.e. a `LogicalCTE` whose Name equals `alias`. It
// reads the logical tree STRUCTURALLY (not a translator-internal cteScope
// map), so it fires independent of cteScope population order and regardless of
// whether the alias also names a real same-named base table.
//
// A derived table `(SELECT …) AS D` lowers to a `LogicalCTE{Name:D,
// Main:Scan(D)}` inside the outer leg. When such a leg shadows a real
// same-named table, validating the unnest's array field against the base-table
// descriptor would explode the WRONG column (a derived-output silent-wrong).
// Detecting the derived/CTE leg here — by the in-scope quantifier alias,
// exactly as Java's generateCorrelatedFieldAccess resolves the in-scope source
// rather than the catalog table — lets the caller reject (or skip a base-table
// check for) the derived-output unnest in ALL cases.
//
// Like FindOuterScanTable, it does NOT descend into a CTE's Body (only its
// Main): a derived table is its own FROM scope; a same-named CTE nested inside
// another derived body is out of the current scope.
func OuterSourceIsDerivedTable(op LogicalOperator, alias string) bool {
	want := unicode15.ToUpperString(alias)
	var walk func(LogicalOperator) bool
	walk = func(o LogicalOperator) bool {
		switch n := o.(type) {
		case *LogicalCTE:
			if unicode15.EqualFold(n.Name(), want) {
				return true
			}
			// Only the visible Main leg is in scope; never the Body.
			return walk(n.Main)
		case *LogicalUnnest:
			return false
		default:
			for _, c := range o.Children() {
				if walk(c) {
					return true
				}
			}
			return false
		}
	}
	return walk(op)
}

// AttachedPlans returns the SUBQUERY plans attached to op beyond Children():
// EXISTS/scalar plans on filters, projections, aggregates (HAVING) and joins
// (ON). Tree walkers that must see EVERY built operator (e.g. the CTE
// alias-arity validator) traverse Children() + AttachedPlans(). Keep this
// switch in lockstep with the attachment fields on the structs above — a new
// attachment field added without an arm here silently escapes whole-tree
// validation.
func AttachedPlans(op LogicalOperator) []LogicalOperator {
	var out []LogicalOperator
	add := func(p LogicalOperator) {
		if p != nil {
			out = append(out, p)
		}
	}
	switch o := op.(type) {
	case *LogicalFilter:
		for _, sq := range o.ExistsSubqueries {
			add(sq.Plan)
		}
		for _, sq := range o.ScalarSubqueries {
			add(sq.Plan)
		}
		for _, sq := range o.CorrelatedScalarSubqueries {
			add(sq.InnerPlan)
		}
	case *LogicalProject:
		for _, sq := range o.ScalarSubqueries {
			add(sq.Plan)
		}
		for _, sq := range o.CorrelatedScalarSubqueries {
			add(sq.InnerPlan)
		}
	case *LogicalAggregate:
		for _, sq := range o.HavingExistsSubqueries {
			add(sq.Plan)
		}
		for _, sq := range o.HavingScalarSubqueries {
			add(sq.Plan)
		}
	case *LogicalJoin:
		for _, sq := range o.OnExistsSubqueries {
			add(sq.Plan)
		}
	}
	return out
}
