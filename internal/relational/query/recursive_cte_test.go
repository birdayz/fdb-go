package query

// Recursive-CTE truth pins. A join over a
// RECURSIVE-CTE REFERENCE (the cteExprScope temp-table scan) gates
// ordinal: the reference is an ordinal-eligible arity-1
// leaf whose seed leg type comes from cteColumnsScope. These pins turn that
// from drift-prone folklore (two header comments once claimed the class was a
// name-model survivor) into asserted behavior, both directions.

import (
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
)

func TestRecursiveRefJoinGatesOrdinal(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	// The recursive-branch translation state: the reference pre-registered as
	// a temp-table scan (presence keys the gate arm) with its OUTPUT columns.
	producer := testCTEProducer("R", nil)
	tr.cteScope = tr.cteScope.With(producer)
	tr.cteExprScope[producer] = nil
	tr.cteColumnsScope[producer] = []values.Field{
		{Name: "RID", FieldType: values.NotNullLong, Ordinal: 0},
	}

	j := logical.NewJoin(scan("R", "r"), scan("SRC", "s"), logical.JoinInner, "")
	d := tr.ordinalWedgeGateDecide(translateCtx{}, j)
	if !d.Gated || d.Arity != 2 {
		t.Fatalf("recursive-reference join gate = %+v, want Gated arity 2", d)
	}

	// The seed's reference leg is TYPED from cteColumnsScope.
	legs := tr.legsOfGatedJoin(j)
	rv, _ := tr.buildOrdinalJoinResultValue(translateCtx{}, legs)
	if rv == nil {
		t.Fatal("the recursive-reference join must build the ordinal seed")
	}
	rc := rv.(*values.RecordConstructorValue)
	if rc.Fields[0].Name != "RID" {
		t.Fatalf("seed leads with %q, want the reference leg's cteColumnsScope column RID", rc.Fields[0].Name)
	}
	fv := exactTestFieldView(t, rc.Fields[0].Value)
	qov, ok := values.AsQuantifiedObjectValue(fv.ChildValue())
	if !ok || !strings.EqualFold(qov.Correlation().Name(), "r") {
		t.Fatalf("reference-leg QOV = %v, want correlation r", qov)
	}

	// The OTHER direction: the recursive DEFINITION node in leg position
	// stays poison — defensively; the shape is production-unreachable
	// (derived-table WITH parses to 42F01 "table does not exist").
	recDef := logical.NewCTE("R2", scan("SRC", "s2"), scan("R2", "d"), true)
	jDef := logical.NewJoin(recDef, scan("AUX", "x"), logical.JoinInner, "")
	if dd := tr.ordinalWedgeGateDecide(translateCtx{}, jDef); dd.Gated {
		t.Fatal("a recursive DEFINITION node in leg position must stay poison (defensive; production-unreachable)")
	}
}

// Recursive-leg normalization is now an ordinal projection over the leg's
// exact flowed row. Output names are aliases only; neither a dotted alias nor a
// computed rendering is parsed back into a correlation.
func TestNormalizeRecursiveLegUsesExactOrdinalAuthority(t *testing.T) {
	t.Parallel()
	rowType := &values.RecordType{Fields: []values.Field{
		{Name: "LEFT", Ordinal: 0, FieldType: values.NotNullLong},
		{Name: "RIGHT", Ordinal: 1, FieldType: values.NotNullString},
	}}
	scanExpr, err := expressions.NewFullUnorderedScanExpression([]string{"T"}, rowType)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	tr := newGateTranslator(t)
	normalizedExpr := tr.normalizeLegToOutputColumns(scanExpr, []string{"A.B", "(T.RIGHT)"})
	if normalizedExpr == nil {
		t.Fatalf("normalize recursive leg: %v", tr.translateErr)
	}
	normalized, columns := blockColumns(t, normalizedExpr)
	if len(columns) != 2 || columns[0].Name != "A.B" || columns[1].Name != "(T.RIGHT)" {
		t.Fatalf("normalization output names = %v", columns)
	}
	for ordinal, column := range columns {
		field := exactTestFieldView(t, column.Value)
		if got := field.Path().Ordinals(); len(got) != 1 || got[0] != ordinal {
			t.Fatalf("normalized slot %d path = %v, want [%d]", ordinal, got, ordinal)
		}
		owner, ownerOK := values.AsQuantifiedObjectValue(field.ChildValue())
		if !ownerOK || owner.Correlation() != normalized.GetQuantifiers()[0].GetAlias() {
			t.Fatalf("normalized slot %d owner = %v, want inner quantifier %s",
				ordinal, owner, normalized.GetQuantifiers()[0].GetAlias())
		}
	}
}

// blockColumns is the block SelectExpression expr and its result columns.
func blockColumns(t *testing.T, expr expressions.RelationalExpression) (*expressions.SelectExpression, []values.RecordConstructorField) {
	t.Helper()
	block, ok := expr.(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("expression = %T, want a block SelectExpression", expr)
	}
	columns, ok := block.GetResultValue().(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("block result = %T, want a record of columns", block.GetResultValue())
	}
	return block, columns.Fields
}

// TestRecursiveCTESeedRowPrecedesSelfScanAndConsumerBinding pins Java's
// fixed point: every iteration keeps the seed's row (SemanticAnalyzer
// .getRecursiveCteType), so `0 AS level` stays NOT NULL for the self scan, the
// union and the consumer, and the nullable `level + 1` is narrowed on write.
func TestRecursiveCTESeedRowPrecedesSelfScanAndConsumerBinding(t *testing.T) {
	t.Parallel()
	constantInt := func(value int32) values.Value {
		return &values.ConstantValue{Value: value, Typ: values.NotNullInt}
	}
	declaredRow := &values.RecordType{Fields: []values.Field{
		{Name: "LEVEL", Ordinal: 0, FieldType: values.NotNullInt},
	}}

	seed := logical.NewProject(scan("Order", "o"), []string{"LEVEL"}, nil)
	seed.ProjectedValues = []values.Value{constantInt(0)}
	recursive := logical.NewProject(scan("WALK", "w"), []string{"LEVEL"}, nil)
	recursive.ProjectedValues = []values.Value{&values.ArithmeticValue{
		Op:    values.OpAdd,
		Left:  exactTestField(t, exactTestQOV(t, "W", declaredRow), 0),
		Right: constantInt(1),
	}}
	main := logical.NewProject(scan("WALK", "r"), []string{"LEVEL"}, nil)
	main.ProjectedValues = []values.Value{
		exactTestField(t, exactTestQOV(t, "R", declaredRow), 0),
	}
	cte := logical.NewCTE("WALK",
		logical.NewUnion([]logical.LogicalOperator{seed, recursive}, false), main, true)

	tr := newGateTranslator(t)
	translated := tr.translateRecursiveCTE(translateCtx{}, cte)
	if translated == nil {
		t.Fatalf("translate nullable recursive CTE: %v", tr.translateErr)
	}
	projection, mainColumns := blockColumns(t, translated)
	mainLevel := exactTestFieldView(t, mainColumns[0].Value)
	if !mainLevel.ResultType().Equals(values.NotNullInt) {
		t.Fatalf("main LEVEL type = %s, want NOT NULL INT", mainLevel.ResultType())
	}
	mainOwner, ok := values.AsQuantifiedObjectValue(mainLevel.ChildValue())
	if !ok || !mainOwner.FlowedType().Equals(declaredRow) {
		t.Fatalf("main LEVEL owner = %v, want the seed row", mainOwner)
	}

	recursiveUnion, ok := projection.GetQuantifiers()[0].GetRangesOver().Get().(*expressions.RecursiveUnionExpression)
	if !ok {
		t.Fatalf("main child = %T, want RecursiveUnionExpression",
			projection.GetQuantifiers()[0].GetRangesOver().Get())
	}
	if !recursiveUnion.GetResultValue().Type().Equals(mainOwner.FlowedType()) {
		t.Fatalf("recursive union type = %s, want main common owner %s",
			recursiveUnion.GetResultValue().Type(), mainOwner.FlowedType())
	}
	var tempScan *expressions.TempTableScanExpression
	var findTempScan func(expressions.RelationalExpression)
	findTempScan = func(expression expressions.RelationalExpression) {
		if expression == nil || tempScan != nil {
			return
		}
		if scanExpression, isScan := expression.(*expressions.TempTableScanExpression); isScan {
			tempScan = scanExpression
			return
		}
		for _, quantifier := range expression.GetQuantifiers() {
			if rangesOver := quantifier.GetRangesOver(); rangesOver != nil {
				findTempScan(rangesOver.Get())
			}
		}
	}
	findTempScan(recursiveUnion.GetRecursiveState().GetRangesOver().Get())
	if tempScan == nil || !tempScan.GetResultValue().Type().Equals(mainOwner.FlowedType()) {
		t.Fatalf("recursive self scan = %v, want the seed row %s", tempScan, mainOwner.FlowedType())
	}
	if narrowed := recursiveLegSlot(t, recursiveUnion, 0); !narrowed.Target.Equals(values.NotNullInt) {
		t.Fatalf("recursive LEVEL slot = %v, want narrowed to NOT NULL INT", narrowed)
	}

	incompatibleRecursive := logical.NewProject(scan("WALK", "w"), []string{"LEVEL"}, nil)
	incompatibleRecursive.ProjectedValues = []values.Value{
		&values.ConstantValue{Value: "wrong", Typ: values.NotNullString},
	}
	// Fresh seed and main: the first translation bound their scans to its own
	// producer.
	incompatibleSeed := logical.NewProject(scan("Order", "o"), []string{"LEVEL"}, nil)
	incompatibleSeed.ProjectedValues = []values.Value{constantInt(0)}
	incompatibleConsumer := logical.NewProject(scan("WALK", "r"), []string{"LEVEL"}, nil)
	incompatibleConsumer.ProjectedValues = []values.Value{
		exactTestField(t, exactTestQOV(t, "R", declaredRow), 0),
	}
	incompatibleCTE := logical.NewCTE("WALK",
		logical.NewUnion([]logical.LogicalOperator{incompatibleSeed, incompatibleRecursive}, false), incompatibleConsumer, true)
	incompatibleTranslator := newGateTranslator(t)
	incompatibleMain, ok := incompatibleTranslator.translateRecursiveCTE(translateCtx{}, incompatibleCTE).(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("incompatible recursive leg: %v", incompatibleTranslator.translateErr)
	}
	incompatibleUnion := incompatibleMain.GetQuantifiers()[0].GetRangesOver().Get().(*expressions.RecursiveUnionExpression)
	if narrowed := recursiveLegSlot(t, incompatibleUnion, 0); narrowed.Child.Type().Code() != values.TypeCodeString ||
		!narrowed.Target.Equals(values.NotNullInt) {
		t.Fatalf("a STRING written to the INT seed slot = %v, want it narrowed to NOT NULL INT", narrowed)
	}
}

// recursiveLegSlot is the narrowed value the recursive leg writes to slot i.
func recursiveLegSlot(t *testing.T, union *expressions.RecursiveUnionExpression, i int) *values.NarrowValue {
	t.Helper()
	insert, ok := union.GetRecursiveState().GetRangesOver().Get().(*expressions.TempTableInsertExpression)
	if !ok {
		t.Fatalf("recursive state = %T, want a temp table insert", union.GetRecursiveState().GetRangesOver().Get())
	}
	_, columns := blockColumns(t, insert.GetInner().GetRangesOver().Get())
	narrowed, ok := columns[i].Value.(*values.NarrowValue)
	if !ok {
		t.Fatalf("recursive leg slot %d = %T, want a NarrowValue", i, columns[i].Value)
	}
	return narrowed
}

// TestRecursiveBodyGatesOrdinal is a structural sentinel over the actual
// recursive-CTE translation: a plain-join recursive body remains on the exact
// ordinal join path before its output is normalized by position.
func TestRecursiveBodyGatesOrdinal(t *testing.T) {
	t.Parallel()
	// Recursive branch: SELECT c.order_id FROM Order c, WALK w  (plain inner join
	// over the CTE self-reference — the RFC-130 recursive-join-body shape).
	bodyJoin := inner(scan("Order", "c"), scan("WALK", "w"))
	rec := logical.NewProject(bodyJoin, []string{"ORDER_ID"}, nil)
	rec.ProjectedValues = []values.Value{exactTestNamedField(t, "C", "ORDER_ID", values.NotNullLong)}
	// Seed: SELECT order_id FROM Order o.
	seed := logical.NewProject(scan("Order", "o"), []string{"ORDER_ID"}, nil)
	seed.ProjectedValues = []values.Value{exactTestNamedField(t, "O", "ORDER_ID", values.NotNullLong)}
	cte := logical.NewCTE("WALK", logical.NewUnion([]logical.LogicalOperator{seed, rec}, false), scan("WALK", ""), true)

	tr := newGateTranslator(t)
	if tr.translateRecursiveCTE(translateCtx{}, cte) == nil {
		t.Fatalf("recursive CTE translation failed: %v", tr.translateErr)
	}

	// THE sentinel: the body join gated ordinal after the FULL run (blanket lifted).
	d, ok := tr.wedgeGate[bodyJoin]
	if !ok || !d.Gated {
		t.Fatalf("recursive plain-join body join = %+v (recorded=%v), want GATED after the full translateRecursiveCTE run", d, ok)
	}
}
