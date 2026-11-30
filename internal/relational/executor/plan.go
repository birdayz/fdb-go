// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package relexec

import (
	"context"
	"database/sql/driver"
	"math"
	"time"

	"fdb.dev/internal/recordlayer/query/executor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/resultset"
	"fdb.dev/internal/relational/rowstruct"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// QueryConstantsAlias is the correlation identifier under which bound SQL
// literals and positional parameters are placed in the EvaluationContext.
var QueryConstantsAlias = values.NamedCorrelationIdentifier("__sql_literals")

// PlannedScalarSubquery pairs a scalar subquery's correlation alias with its
// planned physical plan. The executor pre-runs each plan
// (executor.EvaluateScalarSubquery) and binds the scalar result under the
// alias (EvaluationContext.WithScalarSubqueries) before running the outer
// plan — executing the outer plan without the binding fails loudly with
// values.UnboundScalarSubqueryError.
type PlannedScalarSubquery struct {
	Alias values.CorrelationIdentifier
	Plan  plans.RecordQueryPlan
}

// CascadesPlan wraps a Cascades-planned SELECT query with a pre-computed
// physical plan. Planning happens at Plan-time; Execute only runs the plan.
type CascadesPlan struct {
	Hooks            *Hooks
	MD               *recordlayer.RecordMetaData
	PhysicalPlan     plans.RecordQueryPlan
	ExplainText      string
	ScalarSubqueries []PlannedScalarSubquery
	Constants        map[string]any
	// OutputLabels is the top-level SQL publication contract. It is parallel to
	// the physical result row but intentionally not the same as its protobuf-safe,
	// deduplicated field names (for example [G,G] over physical [G,G_2]).
	OutputLabels []string

	// The indexes this plan depends on, revalidated inside every execution
	// transaction — including cache hits and every continuation page. Java's
	// continuation plan constraint (QueryPlan.java:726-735) does the same job;
	// see index_state_planning.go.
	IndexDependencies []predicates.UsedIndex

	// SQL is the canonical whitespace-preserved query text, carried from
	// planning to execution so an ExecutionStats record can name its statement
	// (RFC-211). It is "" whenever no execution-stats logger is installed —
	// execLogSQL gates the substring materialization, so the disabled path
	// pays nothing. Never GetText(): that concatenates tokens without
	// separators.
	SQL string

	// DryRun carries the statement's merged DRY RUN (its OPTIONS clause or the
	// connection's DRY_RUN) from planDML to execution: one CascadesPlan per
	// statement → PaginatingRows.dryRun → ExecuteProperties.DryRun, so the DML
	// executor previews via the store DryRun* primitives instead of mutating.
	DryRun bool
	// Snapshot is the statement-scoped OPTIONS (ISOLATION LEVEL SNAPSHOT) flag:
	// the statement's reads take no read-conflict ranges.
	Snapshot bool
}

// IsUpdate reports whether this is a DML plan (INSERT/UPDATE/DELETE),
// derived from the physical plan type rather than a stored flag —
// matching Java's QueryPlan.isUpdatePlan() (an instanceof check), so
// update-ness can never drift from the plan shape (DIVERGENCES Principle
// 10). CascadesPlan is only built for real execution (planDMLExplainOnly
// handles EXPLAIN separately), so there is no explain-mode case here.
func (p *CascadesPlan) IsUpdate() bool {
	switch p.PhysicalPlan.(type) {
	case *plans.RecordQueryInsertPlan, *plans.RecordQueryUpdatePlan, *plans.RecordQueryDeletePlan:
		return true
	default:
		return false
	}
}

func (p *CascadesPlan) Explain() string {
	if p.PhysicalPlan != nil {
		return p.PhysicalPlan.Explain()
	}
	return p.ExplainText
}

// txPageTimeLimit is the per-transaction time budget for SQL query
// execution. Set below FDB's 5s hard wall to leave margin for commit
// and cleanup. Matches Java's ExecuteProperties.setTimeLimit pattern.
const txPageTimeLimit = 4 * time.Second

// Execute runs the planned query. RFC-106a per-statement resource
// governance applies here:
//
//   - Statement timeout (§4): when the connection sets statementTimeout>0,
//     the whole-statement ctx is wrapped in context.WithTimeout. Every
//     cursor gates on ctx.Err() (CollectAllBounded, the sort/hash buffers),
//     so the deadline bounds the work with no per-operator plumbing. The
//     cancel func is tied to the RESULT-SET lifetime (PaginatingRows.Close),
//     not this function's return, because the ctx must stay live for the
//     whole iteration across pages.
//
//     PER-REQUEST, not per-logical-statement: one Execute() is
//     bounded. A continuation resumed by a NEW request (a fresh Execute on a
//     new plan) starts a fresh deadline — there is no cross-continuation
//     wall-clock, matching Java's per-ExecuteState TimeScanLimiter (reset on
//     every resume). The per-tx FDB timeout is unaffected.
func (p *CascadesPlan) Execute(ctx context.Context) (query.Result, error) {
	h := p.Hooks
	// Go SQL statement tokens are ENGINE-PRIVATE (no ContinuationProto
	// envelope, no version/plan/binding hashes, no resume entry point) —
	// paging is internal to one statement execution. Until a real resume
	// surface exists, a caller-supplied CONTINUATION option must reject
	// LOUDLY: consuming it silently would re-run the statement from row 1
	// while the caller believes they resumed (duplicate rows), and a
	// JAVA-minted token could never be honored here anyway (its envelope
	// binds to Java's plan serialization hashes).
	if h.Options().Get(api.OptContinuation) != nil {
		return query.Result{}, api.NewError(api.ErrCodeUnsupportedOperation,
			"statement continuations are not supported: Go SQL tokens are engine-private and no resume entry point exists")
	}
	ss, ssErr := h.SessionSchemaSubspace(ctx)
	if ssErr != nil {
		return query.Result{}, ssErr
	}

	cols, colsErr := p.labelledResultColumns()
	if colsErr != nil {
		return query.Result{}, colsErr
	}

	// RFC-211: start the execution-stats scope BEFORE the first page, so the
	// duration spans the work rather than reporting on it afterwards. nil when
	// no logger is installed. It is handed to the PaginatingRows below, whose
	// Close is the single emission funnel every path reaches.
	execLog := beginExecLog(ctx, h, p.SQL, p.PhysicalPlan)

	// Statement timeout: bound this whole Execute (all its pages). cancel
	// is carried on the PaginatingRows so it fires on Close (the result-set
	// lifetime), not when Execute returns.
	var cancel context.CancelFunc
	if statementTimeout := h.StatementTimeout(); statementTimeout > 0 {
		// Tag the internal deadline with errStatementTimeout as its cause so the error
		// translator can tell THIS timeout (→ 54F01) apart from a caller-supplied
		// QueryContext/ExecContext deadline (which must keep propagating as
		// context.DeadlineExceeded so errors.Is(err, context.DeadlineExceeded) holds).
		ctx, cancel = context.WithTimeoutCause(ctx, statementTimeout, errStatementTimeout)
	}

	// Each fetchPage creates a fresh cursor hierarchy from the plan +
	// continuation. The continuation carries all intermediate state
	// (aggregate accumulators, sort buffers) serialized as protobuf.
	// No cursor persists across transactions — this matches Java's
	// architecture.

	pr := p.newPaginatingRows(ctx, cancel, ss, cols, execLog)

	// SQL DML owns a single commit boundary, not one retrying transaction per
	// page. The captured transaction and ownership are separate: a statement
	// must never commit or abort an application's explicit transaction.
	if pr.isUpdate && pr.tx == nil {
		if err := beginOwnedTx(ctx, h, pr); err != nil {
			return query.Result{}, err
		}
		defer pr.Close()
		if err := h.EnsureMetaData(ctx); err != nil {
			pr.statsErr = err
			return query.Result{}, err
		}
	}

	// Eagerly fetch the first page so execution errors (type mismatches,
	// plan failures) surface at QueryContext time, not during row iteration.
	if err := pr.fetchPage(); err != nil {
		// The statement is over and it FAILED; Close is the emission funnel,
		// so the error has to reach it. A statement killed here by a scan
		// limit still reports what it consumed — the counters were charged
		// per attempt on the way out, not at a success-only checkpoint.
		if pr.ownsTx && ctx.Err() != nil {
			err = translateExecErrorCtx(ctx, ctx.Err())
		}
		pr.statsErr = err
		pr.Close()
		return query.Result{}, err
	}

	// DML (INSERT/UPDATE/DELETE) plans emit one row per affected record;
	// the affected-row count is the JDBC update count, not a result set.
	// Drain and count, matching Java's AbstractEmbeddedStatement.countUpdates.
	// An owned transaction commits only after the complete drain succeeds.
	if pr.isUpdate {
		return finishDMLStatement(ctx, pr)
	}

	return query.Result{Rows: pr}, nil
}

// labelledResultColumns derives the result columns of the physical plan and
// applies the SQL publication labels.
func (p *CascadesPlan) labelledResultColumns() ([]resultset.ColumnDef, error) {
	cols := ResultColumns(p.PhysicalPlan)
	if p.OutputLabels != nil {
		if len(p.OutputLabels) != len(cols) {
			return nil, api.NewErrorf(api.ErrCodeInternalError,
				"result label width %d does not match physical row width %d", len(p.OutputLabels), len(cols))
		}
		for i, label := range p.OutputLabels {
			if label == "" {
				label = values.OrdinalFieldName(i)
			}
			cols[i].Label = label
		}
	}
	return cols, nil
}

// newPaginatingRows builds the result set that pages through the plan; ctx is
// the statement context (with the statement timeout applied) that cancel
// belongs to.
func (p *CascadesPlan) newPaginatingRows(ctx context.Context, cancel context.CancelFunc, ss subspace.Subspace, cols []resultset.ColumnDef, execLog *execLogScope) *PaginatingRows {
	h := p.Hooks
	return &PaginatingRows{
		ctx:              ctx,
		cancel:           cancel,
		hooks:            h,
		opts:             h.Options(),
		execLog:          execLog,
		ss:               ss,
		plan:             p.PhysicalPlan,
		md:               p.MD,
		scalarSubqueries: p.ScalarSubqueries,
		constants:        p.Constants,

		indexDependencies: p.IndexDependencies,

		maxRows:        api.OptInt64(h.Options(), api.OptMaxRows, math.MaxInt32),
		maxResultBytes: h.MaxResultBytes(),
		cols:           cols,
		tx:             h.ActiveTx(),
		isUpdate:       p.IsUpdate(),
		dryRun:         p.DryRun,
		snapshot:       p.Snapshot,
		// The statement-stable CURRENT_TIMESTAMP-family instant is stamped
		// ONCE here, while the statement is in flight (the driver entry
		// point's session-clock stamp is still live). It must be captured on
		// the result set, not read per page: page 1 is fetched eagerly below,
		// but pages 2+ are fetched lazily from rows.Next() AFTER the driver
		// call returned and its deferred clock-restore zeroed the session
		// stamp — reading the session clock per page would fall back to wall
		// clock and drift across page boundaries. Internal page resume
		// therefore carries the ORIGINAL stamp; an external continuation
		// resume is rejected before this point and stamps afresh by design.
		statementTime: h.StatementNow(),
		// RFC-130: mint the statement-wide ExecuteState ONCE here (never nil),
		// with the memory byte budget from OptMaxStatementMemoryBytes (0/unset
		// → unlimited). It is held on PaginatingRows so it survives across the
		// per-page cursor hierarchies (each fetchPage rebuilds the cursors but
		// shares this one counter) and is assigned into every page's
		// ExecuteProperties in executeProps(). The "no budget" case is
		// memLimit<=0, not a nil state, so a missed accumulation site charges
		// an unlimited counter rather than silently no-oping.
		execState: recordlayer.NewExecuteState(
			api.OptInt64(h.Options(), api.OptMaxStatementMemoryBytes, 0),
		),
		// The statement-scoped scratch, minted ONCE for the same reason
		// execState is: each page rebuilds the cursor hierarchy, and an
		// operator whose resume state is O(rows already emitted) — the
		// unordered hash DISTINCT's seen-set — must hand that state to the next
		// page instead of serializing it into every page's continuation, which
		// costs O(pages^2) to write and re-parse. These continuations never
		// leave the statement (statement continuations are rejected outright,
		// see CascadesPlan's continuation check), so the scratch has exactly
		// their lifetime.
		scratch: executor.NewExecutionScratch(),
	}
}

// beginOwnedTx opens the transaction an internally owned DML statement runs in
// and binds it to ctx; on failure the statement's result set is already closed.
func beginOwnedTx(ctx context.Context, h *Hooks, pr *PaginatingRows) error {
	tx, err := h.BeginTransaction(ctx)
	if err != nil {
		pr.statsErr = err
		pr.Close()
		return err
	}
	pr.tx, pr.ownsTx = tx, true
	tx.BindContext(ctx)
	return nil
}

// finishDMLStatement drains an INSERT/UPDATE/DELETE result set and publishes its
// affected-row count.
func finishDMLStatement(ctx context.Context, pr *PaginatingRows) (query.Result, error) {
	n, err := pr.countAll()
	if pr.ownsTx {
		pr.tx.DetachContext() // a dispatched commit's outcome must not become ctx's error
		if err != nil && ctx.Err() != nil {
			err = translateExecErrorCtx(ctx, ctx.Err())
		}
		if err == nil {
			if ctx.Err() != nil {
				err = translateExecErrorCtx(ctx, ctx.Err())
			} else {
				// Cancellation cannot cancel a dispatched commit: its actual
				// result decides success/failure/ambiguity, not ctx.Err().
				err = pr.tx.Commit()
			}
		}
	}
	// A failed statement cannot publish a successful affected-row count.
	if err == nil {
		pr.execLog.setRows(0, n)
	}
	pr.statsErr = err
	pr.Close()
	if err != nil {
		return query.Result{}, err
	}
	return query.Result{RowsAffected: n}, nil
}

// materializeDriverValue converts the neutral in-engine representation of a
// UUID (a [16]byte, or a tuple.UUID read straight off a covering index) into
// the canonical 36-char string the SQL client expects. This is the ONE place a
// UUID leaves the value layer as a string — every internal path (filter
// compare, index-scan-range pack, INL join key) keeps it as [16]byte so
// equality/ordering stay wire-consistent with the tuple.UUID index encoding
// (RFC-162, decision (b)). A fixed [16]byte / tuple.UUID at this boundary
// is unambiguously a UUID: BYTES columns surface as a []byte slice, never a
// 16-array, so the type switch never misfires.
// A STRUCT column arrives here as the raw proto message the value layer
// carries (values.protoScalarToRowValue keeps nested non-UUID messages raw
// for further descent) and must NOT leave as one: Java hands a struct column
// to the client as a RelationalStruct, built at exactly this boundary —
// RowStruct.getObject's Types.STRUCT arm wraps the Message in an
// ImmutableRowStruct (RowStruct.java:184-197, :293-294). An ARRAY of structs
// is the same conversion per element (Java: getArray → the array's element
// materialization → getStruct).
func materializeDriverValue(v any) any {
	switch u := v.(type) {
	case [16]byte:
		return tuple.UUID(u).String()
	case tuple.UUID:
		return u.String()
	case rowstruct.TypedOrdinalRow:
		s, err := rowstruct.NewOrdinal(u)
		if err != nil {
			// Match the protobuf arm below: never discard the value when its
			// declared STRUCT shape is malformed. A valid record-valued ordinal
			// row becomes api.Struct; an invalid internal value stays visible as
			// itself rather than being guessed into a different public shape.
			return v
		}
		return s
	case protoreflect.ProtoMessage:
		s, err := rowstruct.New(u.ProtoReflect())
		if err != nil {
			// The descriptor could not be described as a struct type. Left
			// as the raw message rather than dropped: the row still carries
			// the value, and the client sees an unconverted message instead
			// of a silent NULL.
			return v
		}
		return s
	case []any:
		out := make([]any, len(u))
		for i, e := range u {
			out[i] = materializeDriverValue(e)
		}
		return out
	default:
		return v
	}
}

// materializePageRow converts one executor row into the public SELECT row.
// DML result rows are instead an executor-private mutation echo (UPDATE is
// exact {OLD, NEW}; INSERT/DELETE have their corresponding internal carriers).
// Embedded SQL exposes only their count, never those columns, so the DML arm
// deliberately consumes the cursor row without consulting ResultSet.Object.
// Asking the SELECT adapter to align an UPDATE echo to the target table's
// public columns made a successful write fail afterwards with "no positional
// output row aligned to column ID".
func materializePageRow(
	rs *resultset.RecordLayerResultSet,
	cols []resultset.ColumnDef,
	isUpdate bool,
) ([]driver.Value, error) {
	if isUpdate {
		return []driver.Value{}, nil
	}
	row := make([]driver.Value, len(cols))
	for i := range row {
		v, err := rs.Object(i + 1)
		if err != nil {
			return nil, err
		}
		row[i] = materializeDriverValue(enumValuesAsNames(v, rs.ColumnType(i+1)))
	}
	return row, nil
}

// enumValuesAsNames hands an enum column to the client as its value's name, as
// Java's RowStruct.getString does (ProtoUtils.toUserIdentifier of the value
// descriptor's name, RowStruct.java:214-215): in the value layer an enum
// carries its declared number, an int64 only its type tells apart from a
// BIGINT. An array of enums is the same per element. A number the enum does
// not declare is left as it is (a closed enum's undeclared number reads unset,
// so none reaches here).
func enumValuesAsNames(v any, t values.Type) any {
	switch typed := t.(type) {
	case *values.EnumType:
		if n, ok := v.(int64); ok {
			if member, found := typed.LookupValueByNumber(int32(n)); found { //nolint:gosec
				return member.Name
			}
		}
	case *values.ArrayType:
		if elems, ok := v.([]any); ok && typed.ElementType != nil {
			if _, isEnum := typed.ElementType.(*values.EnumType); isEnum {
				out := make([]any, len(elems))
				for i, e := range elems {
					out[i] = enumValuesAsNames(e, typed.ElementType)
				}
				return out
			}
		}
	}
	return v
}

// ResultColumns are the columns Java reports for a plan: the fields of its
// result row type (QueryPlan.getResultType). The SQL labels come from the
// logical output row and are applied by Execute.
func ResultColumns(plan plans.RecordQueryPlan) []resultset.ColumnDef {
	switch t := plan.GetResultType().(type) {
	case *values.RecordType:
		return columnsOfRowType(t)
	case *values.RelationType:
		row, _ := t.InnerType.(*values.RecordType)
		return columnsOfRowType(row)
	}
	return nil
}

func columnsOfRowType(rowType *values.RecordType) []resultset.ColumnDef {
	if rowType == nil {
		return nil
	}
	cols := make([]resultset.ColumnDef, len(rowType.Fields))
	for ordinal, field := range rowType.Fields {
		typeName := cascadesTypeName(field.FieldType)
		if typeName == "" {
			typeName = "UNKNOWN"
		}
		nullable := api.ColumnNoNulls
		if field.FieldType.IsNullable() {
			nullable = api.ColumnNullable
		}
		cols[ordinal] = resultset.ColumnDef{
			Name:     field.Name,
			TypeName: typeName,
			Nullable: nullable,
		}
		if dt, err := rowstruct.DataTypeOf(field.FieldType); err == nil {
			cols[ordinal].DataType = dt
		}
	}
	return cols
}

type innerPlan interface {
	GetInner() plans.RecordQueryPlan
}

type multiInnerPlan interface {
	GetInners() []plans.RecordQueryPlan
}

// cascadesTypeName is the SQL type NAME of a cascades Type — the tail of
// valueTypeName, split out because the ARRAY arm needs to ask the same question
// of its element type and a value is the wrong thing to synthesize for that.
//
// "" means "this type has no ResultSet name here"; every caller has its own
// fallback for that and none of them wants a guess.
func cascadesTypeName(t values.Type) string {
	if t == nil {
		return ""
	}
	switch t.Code() {
	case values.TypeCodeInt:
		return "INTEGER"
	case values.TypeCodeLong:
		return "BIGINT"
	case values.TypeCodeFloat:
		return "FLOAT"
	case values.TypeCodeDouble:
		return "DOUBLE"
	case values.TypeCodeString:
		return "STRING"
	case values.TypeCodeBytes:
		// BINARY, not "BYTES": the JDBC type name for a SQL binary column, which
		// is what the descriptor-side authority protoKindToTypeName already
		// returns for BytesKind. The DDL keyword stays BYTES. Missing, this
		// branch cost the same as the ARRAY one below and for the same reason —
		// a BYTES member of a struct has no descriptor to fall back on, so it
		// reported UNKNOWN where the identical column at top level reported
		// BINARY.
		return "BINARY"
	case values.TypeCodeBoolean:
		return "BOOLEAN"
	case values.TypeCodeDate:
		return "DATE"
	case values.TypeCodeTimestamp:
		return "TIMESTAMP"
	case values.TypeCodeUuid, values.TypeCodeEnum:
		// JDBC getColumnTypeName for UUID and ENUM is the catch-all "OTHER"
		// (Java DataType's JDBC map → Types.OTHER → "OTHER"), matching the
		// field-path protoFieldTypeName so all metadata paths agree.
		return "OTHER"
	case values.TypeCodeRecord:
		// A STRUCT column (java.sql.Types.STRUCT; api.SQLTypeNameStruct) —
		// without this case a record-typed value (a struct-array unnest
		// ELEMENT) fell through to "" and the BIGINT fallback silently
		// mistyped it (review finding, pinned).
		return "STRUCT"
	case values.TypeCodeArray:
		// Java's getColumnTypeName for an array column is "ARRAY"
		// (SqlTypeNamesSupport over Types.ARRAY); the element type is the
		// column's DataType (ColumnDataType, Java's getArrayMetaData).
		return "ARRAY"
	}
	return ""
}
