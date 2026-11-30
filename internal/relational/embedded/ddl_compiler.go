package embedded

import (
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ddl/compiler"
	"fdb.dev/internal/relational/metadata"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/pkg/recordlayer"
)

// ddlCompilerHooks is the query planner the DDL compiler compiles view,
// function and index bodies with.
func ddlCompilerHooks() compiler.Hooks {
	return compiler.Hooks{
		ParseQuery: func(sql string, md *recordlayer.RecordMetaData) (antlrgen.IQueryContext, error) {
			return parseQueryWithFunctions(sql, metaDataFunctions(md))
		},
		PlanQuery: func(q antlrgen.IQueryContext, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, string, error) {
			visitor := NewPlanVisitorWithTemplate(md, templateName)
			op, err := visitor.VisitQuery(q)
			return op, visitor.templateName, err
		},
		PlanQueryTerm: func(qt antlrgen.IQueryTermContext, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, string, error) {
			visitor := NewPlanVisitorWithTemplate(md, templateName)
			op, err := visitor.VisitQueryTerm(qt)
			return op, visitor.templateName, err
		},
		RunFromResolutionPostPasses: runFromResolutionPostPasses,
		BuildMacroFunction: func(spec antlrgen.IFunctionSpecificationContext, body *antlrgen.UserDefinedMacroFunctionStatementBodyContext,
			md *recordlayer.RecordMetaData, aux func(name string) (protoreflect.MessageDescriptor, error),
		) (*values.MacroFunction, error) {
			return buildMacroFunction(spec, body, md, aux)
		},
		CompileSQLFunction: func(spec antlrgen.IFunctionSpecificationContext, routine antlrgen.IRoutineBodyContext,
			md *recordlayer.RecordMetaData, templateName string,
		) (string, error) {
			fn, err := sqlFunctionOf(spec, routine)
			if err != nil {
				return "", err
			}
			if md != nil {
				if err := compileSQLFunction(fn, md, templateName); err != nil {
					return "", err
				}
			}
			return fn.name, nil
		},
	}
}

// buildSchemaTemplate is the one DDL front end, internal/relational/ddl/compiler's
// BuildSchemaTemplate over this package's planner.
func buildSchemaTemplate(s *antlrgen.CreateSchemaTemplateStatementContext) (*metadata.RecordLayerSchemaTemplate, error) {
	return compiler.BuildSchemaTemplate(s, ddlCompilerHooks())
}
