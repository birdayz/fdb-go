package query

import (
	"fmt"
	"slices"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
)

func testCTEProducer(name string, body logical.LogicalOperator) *logical.CTEProducer {
	cte := logical.NewCTE(name, body, nil, false)
	logical.BindCTESources(cte, logical.CTERegistry{})
	return cte.CTEProducer
}

func testCTERegistry(bodies map[string]logical.LogicalOperator) logical.CTERegistry {
	registry := logical.CTERegistry{}
	for name, body := range bodies {
		registry = registry.With(testCTEProducer(name, body))
	}
	return registry
}

func TestRetainedCTETranslationSharesProducerReferenceAndAliases(t *testing.T) {
	t.Parallel()
	first := logical.NewCTE("A", cteColumnAliasBodyFixture(t), nil, false, logical.CTEColumns("quoted", "a.b"))
	logical.BindCTESources(first, logical.CTERegistry{})
	defining := logical.CTERegistry{}.With(first.CTEProducer)
	builds := 0
	producer, err := logical.PrepareCTE("B", false, defining, func(logical.CTERegistry) (logical.LogicalOperator, error) {
		builds++
		return logical.NewScan("A", "BODY"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	shadow := testCTEProducer("A", logical.NewScan("MISSING", ""))
	tr := &cascadesTranslator{cteScope: defining.With(producer).With(shadow)}
	left, right := logical.NewScan("B", "L"), logical.NewScan("B", "R")
	logical.BindCTESources(logical.NewJoin(left, right, logical.JoinInner, ""), tr.cteScope)
	for _, scan := range []*logical.LogicalScan{left, right} {
		labels, err := ExactLogicalOutputLabels(scan, nil, nil)
		if err != nil || !slices.Equal(labels, []string{"quoted", "a.b"}) {
			t.Fatalf("retained labels = %v, %v", labels, err)
		}
		row, err := ExactLogicalResultType(scan, nil)
		if err != nil || row == nil {
			t.Fatalf("retained row = %v, %v", row, err)
		}
	}
	leftRef, rightRef := tr.translateRef(translateCtx{}, left), tr.translateRef(translateCtx{}, right)
	if leftRef == nil || rightRef != leftRef || builds != 1 {
		t.Fatalf("producer translated independently: left=%p right=%p builds=%d error=%v", leftRef, rightRef, builds, tr.translateErr)
	}
	leftQuantifier, rightQuantifier := expressions.ForEachQuantifier(leftRef), expressions.ForEachQuantifier(rightRef)
	if leftQuantifier.GetAlias() == rightQuantifier.GetAlias() || leftQuantifier.GetRangesOver() != rightQuantifier.GetRangesOver() {
		t.Fatal("consumer correlation identity was shared with producer identity")
	}
	if tr.cteScope.Lookup("A") != shadow || producer.DefiningRegistry().Lookup("A") != first.CTEProducer {
		t.Fatal("translation failed to restore the consumer's environment")
	}
}

func TestRetainedRecursiveCTERestoresOuterTranslation(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	outer := logical.NewCTE("R", nil, nil, true).CTEProducer
	outerFields := []values.Field{{Name: "OUTER", Ordinal: 0, FieldType: values.NotNullInt}}
	outerScan, err := expressions.NewTempTableScanExpression(outer.ScanBinding(), &values.RecordType{Fields: outerFields})
	if err != nil {
		t.Fatal(err)
	}
	tr.cteScope = tr.cteScope.With(outer)
	tr.cteExprScope[outer], tr.cteColumnsScope[outer] = outerScan, outerFields
	seed := logical.NewProject(logical.NewScan("Order", "S"), []string{"N"}, nil)
	seed.ProjectedValues = []values.Value{&values.ConstantValue{Value: int32(0), Typ: values.NotNullInt}}
	step := logical.NewProject(logical.NewScan("R", "SELF"), []string{"N"}, nil)
	step.ProjectedValues = []values.Value{&values.ConstantValue{Value: int32(1), Typ: values.NotNullInt}}
	inner := logical.NewCTE("R", logical.NewUnion([]logical.LogicalOperator{seed, step}, false), logical.NewScan("R", "RESULT"), true)
	result := tr.translateRecursiveCTE(translateCtx{}, inner)
	if result == nil {
		t.Fatalf("nested recursive declaration: %v", tr.translateErr)
	}
	if tr.cteScope.Lookup("R") != outer || tr.cteExprScope[outer] != outerScan || !slices.EqualFunc(tr.cteColumnsScope[outer], outerFields, func(a, b values.Field) bool { return a.Name == b.Name && a.FieldType.Equals(b.FieldType) }) {
		t.Fatal("inner recursion changed the outer temp scan or seed row")
	}
	if _, leaked := tr.cteExprScope[inner.CTEProducer]; leaked {
		t.Fatal("inner recursive temp/result registration escaped its scope")
	}
	if _, leaked := tr.cteColumnsScope[inner.CTEProducer]; leaked {
		t.Fatal("inner recursive row registration escaped its scope")
	}
}

func TestRetainedRecursiveCTEConsumerCommonRow(t *testing.T) {
	t.Parallel()
	for _, retainedOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("retained_only_%t", retainedOnly), func(t *testing.T) {
			t.Parallel()
			declared := &values.RecordType{Fields: []values.Field{{Name: "N", Ordinal: 0, FieldType: values.NotNullInt}}}
			seed := logical.NewProject(scan("Order", "S"), []string{"N"}, nil)
			seed.ProjectedValues = []values.Value{&values.ConstantValue{Value: int32(0), Typ: values.NotNullInt}}
			step := logical.NewProject(scan("R", "STEP"), []string{"N"}, nil)
			step.ProjectedValues = []values.Value{&values.ArithmeticValue{
				Op: values.OpAdd, Left: exactTestField(t, exactTestQOV(t, "STEP", declared), 0),
				Right: &values.ConstantValue{Value: int32(1), Typ: values.NotNullInt},
			}}
			main := logical.NewProject(scan("R", "RESULT"), []string{"N"}, nil)
			main.ProjectedValues = []values.Value{exactTestField(t, exactTestQOV(t, "RESULT", declared), 0)}
			declaration := logical.NewCTE("R", logical.NewUnion([]logical.LogicalOperator{seed, step}, false), main, true)
			logical.BindCTESources(declaration, logical.CTERegistry{})
			var input logical.LogicalOperator = declaration
			if retainedOnly {
				input = main
			}
			tr := newGateTranslator(t)
			ref := tr.translateRef(translateCtx{}, input)
			if ref == nil {
				t.Fatalf("recursive consumer failed: %v", tr.translateErr)
			}
			block, ok := ref.Get().(*expressions.SelectExpression)
			if !ok {
				t.Fatalf("recursive consumer = %T, want its block select", ref.Get())
			}
			columns, isRecord := block.GetResultValue().(*values.RecordConstructorValue)
			if !isRecord || !columns.Fields[0].Value.Type().Equals(values.NotNullInt) {
				t.Fatalf("recursive consumer did not adopt the seed row: %v", block.GetResultValue())
			}
			other := logical.NewScan("R", "OTHER")
			other.Source = logical.CTEScanSource(declaration.CTEProducer)
			otherRef := tr.translateRef(translateCtx{}, other)
			if otherRef == nil || block.GetQuantifiers()[0].GetRangesOver() != otherRef {
				t.Fatal("recursive consumers do not share one lowered producer reference")
			}
			if len(tr.cteExprScope) != 0 || len(tr.cteColumnsScope) != 0 {
				t.Fatal("recursive temporary or consumer scope leaked after translation")
			}
		})
	}
}

func TestCTEMetadataReadsDoNotPublishBindings(t *testing.T) {
	t.Parallel()
	for _, reader := range []string{"exact", "promoted", "labels"} {
		for _, envelope := range []bool{false, true} {
			for _, failFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/envelope_%t/failure_first_%t", reader, envelope, failFirst), func(t *testing.T) {
					t.Parallel()
					first, second := metadataReaderRegistries(t)
					input, scans := metadataReaderInput(envelope)
					if failFirst {
						checkCTEMetadataRead(t, reader, input, nil, "", nil)
					}
					for _, test := range []struct {
						registry *logical.CTERegistry
						name     string
						typ      values.Type
					}{{&first, "FIRST", values.NotNullInt}, {&second, "SECOND", values.NotNullString}, {nil, "", nil}} {
						checkCTEMetadataRead(t, reader, input, test.registry, test.name, test.typ)
						for _, scan := range scans {
							if scan.Source.Resolved() {
								t.Fatal("metadata read published source ownership into its caller's graph")
							}
						}
					}
				})
			}
		}
	}
}

func TestCTEMetadataReadersShareUnboundInput(t *testing.T) {
	t.Parallel()
	first, second := metadataReaderRegistries(t)
	input, scans := metadataReaderInput(true)
	for _, reader := range []string{"exact", "promoted", "labels"} {
		for _, test := range []struct {
			registry *logical.CTERegistry
			name     string
			typ      values.Type
		}{{&first, "FIRST", values.NotNullInt}, {&second, "SECOND", values.NotNullString}} {
			t.Run(reader+"/"+test.name, func(t *testing.T) {
				t.Parallel()
				for range 10 {
					checkCTEMetadataRead(t, reader, input, test.registry, test.name, test.typ)
					for _, scan := range scans {
						if scan.Source.Resolved() {
							t.Fatal("parallel metadata reader published a binding")
						}
					}
				}
			})
		}
	}
}

func metadataReaderRegistries(t *testing.T) (logical.CTERegistry, logical.CTERegistry) {
	t.Helper()
	producer := func(name string, typ values.Type) *logical.CTEProducer {
		t.Helper()
		row := &values.RecordType{Fields: []values.Field{{Name: name, Ordinal: 0, FieldType: typ}}}
		body, err := logical.NewInlineValues("ROWS", values.NewArrayConstructorValue(row, nil))
		if err != nil {
			t.Fatal(err)
		}
		return testCTEProducer("C", body)
	}
	return logical.CTERegistry{}.With(producer("FIRST", values.NotNullInt)), logical.CTERegistry{}.With(producer("SECOND", values.NotNullString))
}

func metadataReaderInput(envelope bool) (logical.LogicalOperator, []*logical.LogicalScan) {
	body := logical.NewScan("C", "BODY")
	if !envelope {
		return body, []*logical.LogicalScan{body}
	}
	main := logical.NewScan("D", "RESULT")
	return logical.NewCTE("D", body, main, false), []*logical.LogicalScan{body, main}
}

func checkCTEMetadataRead(t *testing.T, reader string, input logical.LogicalOperator, registry *logical.CTERegistry, wantName string, wantType values.Type) {
	t.Helper()
	if reader == "labels" {
		labels, err := ExactLogicalOutputLabels(input, nil, registry)
		if registry == nil {
			if err == nil {
				t.Fatalf("absent CTE registry unexpectedly labelled the input: %v", labels)
			}
			return
		}
		if err != nil || !slices.Equal(labels, []string{wantName}) {
			t.Fatalf("labels = %v, %v; want [%s] from this reader's registry", labels, err, wantName)
		}
		return
	}
	derive := ExactLogicalResultTypeWithCTEs
	if reader == "promoted" {
		derive = LogicalResultTypeAfterUnionPromotionWithCTEs
	}
	typ, err := derive(input, nil, registry)
	if registry == nil {
		if err == nil {
			t.Fatalf("absent CTE registry unexpectedly typed the input: %v", typ)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	row, ok := typ.(*values.RecordType)
	if !ok || len(row.Fields) != 1 || row.Fields[0].Name != wantName || row.Fields[0].Ordinal != 0 || !row.Fields[0].FieldType.Equals(wantType) {
		t.Fatalf("row = %v; want exactly %s %v from this reader's registry", typ, wantName, wantType)
	}
}
