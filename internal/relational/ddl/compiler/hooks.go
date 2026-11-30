package compiler

import (
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/pkg/recordlayer"
)

// Hooks is the query planner the DDL compiler plans view, function and index
// bodies with. The planner lives in the embedded engine, which imports this
// package, so the compiler reaches it through these callbacks instead of
// importing it. Every field must be set.
type Hooks struct {
	// ParseQuery parses a SQL query string, expanding the SQL table-valued
	// functions registered on md.
	ParseQuery func(sql string, md *recordlayer.RecordMetaData) (antlrgen.IQueryContext, error)

	// PlanQuery plans q against md under templateName. It returns the logical
	// plan and the template name the planner resolved, which
	// RunFromResolutionPostPasses takes as its schema.
	PlanQuery func(q antlrgen.IQueryContext, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, string, error)

	// PlanQueryTerm is PlanQuery for a query term.
	PlanQueryTerm func(qt antlrgen.IQueryTermContext, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, string, error)

	// RunFromResolutionPostPasses runs the mandatory FROM-resolution post-passes
	// over a freshly planned logical plan, the sequence the production query path
	// runs.
	RunFromResolutionPostPasses func(op logical.LogicalOperator, schema string, md, unnestMD *recordlayer.RecordMetaData) error

	// BuildMacroFunction compiles a CREATE FUNCTION macro body (a RETURN or AS
	// expression); aux resolves the struct types no table stores.
	BuildMacroFunction func(spec antlrgen.IFunctionSpecificationContext, body *antlrgen.UserDefinedMacroFunctionStatementBodyContext,
		md *recordlayer.RecordMetaData, aux func(name string) (protoreflect.MessageDescriptor, error)) (*values.MacroFunction, error)

	// CompileSQLFunction reads a table-valued SQL function and, when md is not
	// nil, compiles its body against md under templateName. It returns the
	// function's name.
	CompileSQLFunction func(spec antlrgen.IFunctionSpecificationContext, routine antlrgen.IRoutineBodyContext,
		md *recordlayer.RecordMetaData, templateName string) (string, error)
}
