package compiler

import (
	"errors"
	"testing"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// planCalls counts the planner hooks a build reached, so a test can tell
// "refused before any body was planned" from "planned and accepted".
type planCalls struct{ parse, plan int }

func (c *planCalls) hooks() Hooks {
	return Hooks{
		ParseQuery: func(sql string, _ *recordlayer.RecordMetaData) (antlrgen.IQueryContext, error) {
			c.parse++
			return parser.ParseView(sql)
		},
		PlanQuery: func(antlrgen.IQueryContext, *recordlayer.RecordMetaData, string) (logical.LogicalOperator, string, error) {
			c.plan++
			return nil, "", nil
		},
	}
}

func parseTemplate(t *testing.T, ddl string) *antlrgen.CreateSchemaTemplateStatementContext {
	t.Helper()
	root, err := parser.Parse("CREATE SCHEMA TEMPLATE t " + ddl)
	if err != nil {
		t.Fatalf("parse %q: %v", ddl, err)
	}
	cs, ok := root.Statements().AllStatement()[0].DdlStatement().CreateStatement().(*antlrgen.CreateSchemaTemplateStatementContext)
	if !ok {
		t.Fatalf("%q is not a CREATE SCHEMA TEMPLATE statement", ddl)
	}
	return cs
}

const tableDDL = `create table t(id bigint, a bigint, primary key(id)) `

func TestBuildSchemaTemplate_TablesNeedNoPlanner(t *testing.T) {
	t.Parallel()
	var calls planCalls
	tmpl, err := BuildSchemaTemplate(parseTemplate(t, tableDDL), calls.hooks())
	if err != nil {
		t.Fatalf("a plain table: %v, want it built", err)
	}
	if got := tmpl.MetadataName(); got != "T" {
		t.Errorf("template name = %q, want T", got)
	}
	if _, err := tmpl.FindTable("T"); err != nil {
		t.Errorf("FindTable(T): %v", err)
	}
	if calls.parse != 0 || calls.plan != 0 {
		t.Errorf("planner reached for a table-only template: %+v", calls)
	}
}

func TestBuildSchemaTemplate_ViewBodyGoesThroughHooks(t *testing.T) {
	t.Parallel()
	var calls planCalls
	tmpl, err := BuildSchemaTemplate(parseTemplate(t, tableDDL+`create view v as select a from t`), calls.hooks())
	if err != nil {
		t.Fatalf("a view: %v, want it built", err)
	}
	if calls.parse != 1 || calls.plan != 1 {
		t.Errorf("planner calls = %+v, want one parse and one plan", calls)
	}
	if _, err := tmpl.FindView("V"); err != nil {
		t.Errorf("FindView(V): %v", err)
	}
}

func TestBuildSchemaTemplate_RefusesBeforePlanning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ddl  string
		code api.ErrorCode
	}{
		{"duplicate column", `create table t(id bigint, id bigint, primary key(id))`, api.ErrCodeColumnAlreadyExists},
		{"primary key over an unknown column", `create table t(id bigint, primary key(nope))`, api.ErrCodeUndefinedColumn},
		{"NOT NULL on a scalar", `create table t(id bigint not null, primary key(id))`, api.ErrCodeUnsupportedOperation},
		{"limit in a view body", tableDDL + `create view v as select a from t limit 5`, api.ErrCodeUnsupportedQuery},
		{"limit wins over an earlier faulty table", `create table u(id bigint, primary key(nope)) ` + tableDDL +
			`create view v as select a from t limit 5`, api.ErrCodeUnsupportedQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls planCalls
			_, err := BuildSchemaTemplate(parseTemplate(t, tc.ddl), calls.hooks())
			var ae *api.Error
			if !errors.As(err, &ae) || ae.Code != tc.code {
				t.Fatalf("got %v, want code %s", err, tc.code)
			}
			if calls.parse != 0 || calls.plan != 0 {
				t.Errorf("planner reached before the refusal: %+v", calls)
			}
		})
	}
}

func TestTemplateNameOf(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"t1": "T1", `"t1"`: "t1", `"Mixed Case"`: "Mixed Case"} {
		if got := TemplateNameOf(in); got != want {
			t.Errorf("TemplateNameOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckRoutineCharacteristics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ddl  string
		ok   bool
	}{
		{"defaults", `create function f() as select a from t`, true},
		{"sql language", `create function f() language sql as select a from t`, true},
		{"called on null input", `create function f() called on null input as select a from t`, true},
		{"returns null on null input", `create function f() returns null on null input as select a from t`, false},
		{"java language", `create function f() language java as select a from t`, false},
		{"general parameter style", `create function f() parameter style general as select a from t`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var fd antlrgen.ISqlInvokedFunctionContext
			for _, clause := range parseTemplate(t, tableDDL+tc.ddl).AllTemplateClause() {
				if f := clause.SqlInvokedFunction(); f != nil {
					fd = f
				}
			}
			if fd == nil {
				t.Fatalf("%q declares no function", tc.ddl)
			}
			err := CheckRoutineCharacteristics(fd.FunctionSpecification())
			if (err == nil) != tc.ok {
				t.Fatalf("CheckRoutineCharacteristics = %v, want ok=%v", err, tc.ok)
			}
			if err != nil {
				var ae *api.Error
				if !errors.As(err, &ae) || ae.Code != api.ErrCodeUnsupportedOperation {
					t.Fatalf("error = %v, want %s", err, api.ErrCodeUnsupportedOperation)
				}
			}
		})
	}
}
