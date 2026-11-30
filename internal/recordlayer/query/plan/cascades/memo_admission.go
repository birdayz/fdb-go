package cascades

import (
	"bytes"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// referenceMemberIntent is one member insertion in an invocation-local draft.
// It stays root-owned: expressions owns storage/equality mechanics, while root
// owns the closed logical+physical expression registry.
type referenceMemberIntent struct {
	set        expressions.ReferenceMemberSet
	expression expressions.RelationalExpression
}

type preparedReferenceBatch struct {
	reference        *expressions.Reference
	view             *expressions.ReferenceAdmissionView
	relationType     values.ExactTypeHandle
	exploratory      []expressions.RelationalExpression
	final            []expressions.RelationalExpression
	inserted         []bool
	aliasAwareDedups int
	equality         expressions.PreparedMemberEquality
}

// prepareReferenceMemberBatch performs every fallible/method-driven operation
// before returning a batch. In particular, the complete existing+incoming
// population is closed-registry admitted and exact-result-type checked before
// the first HashCodeWithoutChildren/EqualsWithoutChildren invocation.
func prepareReferenceMemberBatch(
	reference *expressions.Reference,
	intents []referenceMemberIntent,
) (*preparedReferenceBatch, error) {
	if reference == nil {
		return nil, memoAdmissionError(values.MemoInvalidHandle, "memo.reference", "Reference is nil")
	}
	view := reference.AdmissionView()
	if view == nil {
		return nil, memoAdmissionError(values.MemoInvalidHandle, "memo.reference", "Reference cannot produce an admission view")
	}
	relationType, err := checkedStoredRelationType(view.ResultType())
	if err != nil {
		return nil, err
	}

	existingExploratory := view.BorrowedMembers(expressions.ReferenceExploratoryMembers)
	existingFinal := view.BorrowedMembers(expressions.ReferenceFinalMembers)
	all := make([]expressions.RelationalExpression, 0, len(existingExploratory)+len(existingFinal)+len(intents))
	all = append(all, existingExploratory...)
	all = append(all, existingFinal...)
	for _, intent := range intents {
		switch intent.set {
		case expressions.ReferenceExploratoryMembers, expressions.ReferenceFinalMembers:
		default:
			return nil, memoAdmissionError(values.MemoBatchConflict, "memo.memberSet", "unknown Reference member set")
		}
		all = append(all, intent.expression)
	}
	if len(all) == 0 {
		return nil, memoAdmissionError(values.MemoEmptyReference, "memo.reference", "empty Reference has no result type")
	}

	// Admission is deliberately a separate complete pass from dedup. An invalid
	// later expression therefore prevents hashing an earlier valid expression.
	//
	// ONLY THE MEMBERS THIS BATCH HAS NOT ALREADY ADMITTED ARE ADMITTED, and the
	// reduction is what keeps this off an O(N²) curve. An admitted member is
	// immutable and its Reference already stores the RELATION type it agreed
	// with, so re-admitting it re-derives a value that cannot have changed —
	// and re-deriving it is not cheap: admitMemoExpression calls
	// GetResultValue().Type(), which THAWS a fresh Type graph out of the exact
	// handle, then ExactRelationOf re-walks, re-canonicalizes and re-hashes it.
	// Doing that for every existing member on every batch made a six-way star
	// spend most of its planning time in GC.
	//
	// The full pass survives where it is load-bearing: every member of THIS
	// batch is admitted before any of them is hashed, and each is still
	// compared against the Reference's type, so a batch that would install a
	// disagreeing member is refused exactly as before. What is skipped is
	// re-proving a proof the Reference already holds.
	firstAdmitted := 0
	if relationType != nil {
		firstAdmitted = len(existingExploratory) + len(existingFinal)
	}
	admittedTypes := make([]values.ExactTypeHandle, 0, len(all)-firstAdmitted)
	for i := firstAdmitted; i < len(all); i++ {
		admitted, err := admitMemoExpression(all[i])
		if err != nil {
			return nil, fmt.Errorf("memo member %d: %w", i, err)
		}
		admittedTypes = append(admittedTypes, admitted)
	}

	if relationType == nil {
		relationType = admittedTypes[0]
	}
	want := relationType.CanonicalBytes()
	for i, admittedType := range admittedTypes {
		if !bytes.Equal(want, admittedType.CanonicalBytes()) {
			return nil, memoAdmissionError(
				values.MemoResultTypeMismatch,
				fmt.Sprintf("memo.member[%d].resultType", firstAdmitted+i),
				fmt.Sprintf("member RELATION result type %v disagrees with its Reference type %v",
					admittedType.Type(), relationType.Type()),
			)
		}
	}

	prepared := &preparedReferenceBatch{
		reference:    reference,
		view:         view,
		relationType: relationType,
		inserted:     make([]bool, len(intents)),
	}
	prepared.equality.SeedMemberCorrelations(reference)
	exploratoryIndex := prepared.equality.NewMemberIndex(existingExploratory, reference.MemberHashes(existingExploratory))
	finalIndex := prepared.equality.NewMemberIndex(existingFinal, reference.MemberHashes(existingFinal))
	for i, intent := range intents {
		index := exploratoryIndex
		if intent.set == expressions.ReferenceFinalMembers {
			index = finalIndex
		}
		duplicate, aliasAware := index.Duplicate(intent.expression)
		if duplicate {
			if aliasAware {
				prepared.aliasAwareDedups++
			}
			continue
		}
		prepared.inserted[i] = true
		index.Add(intent.expression)
		if intent.set == expressions.ReferenceExploratoryMembers {
			prepared.exploratory = append(prepared.exploratory, intent.expression)
		} else {
			prepared.final = append(prepared.final, intent.expression)
		}
	}
	prepared.equality.PrepareCorrelations(reference, append(append([]expressions.RelationalExpression(nil), prepared.exploratory...), prepared.final...))
	return prepared, nil
}

func (p *preparedReferenceBatch) commit() error {
	if p == nil || p.reference == nil || p.view == nil {
		return memoAdmissionError(values.MemoInvalidHandle, "memo.batch", "prepared Reference batch is nil or incomplete")
	}
	if err := p.equality.ApplyPreparedMemberBatch(
		p.reference,
		p.view,
		p.relationType,
		p.exploratory,
		p.final,
		p.aliasAwareDedups,
	); err != nil {
		return err
	}
	p.equality.PublishCorrelations()
	p.equality.PublishMemberCorrelations(p.reference)
	return nil
}

func checkedStoredRelationType(handle values.ExactTypeHandle) (values.ExactTypeHandle, error) {
	if handle == nil {
		return nil, nil
	}
	exact, ok := values.AsExactTypeHandle(handle)
	if !ok || exact == nil {
		return nil, memoAdmissionError(values.MemoInvalidHandle, "memo.resultType", "Reference contains a foreign exact-type handle")
	}
	inner, relation := exact.RelationInner()
	if !relation || inner == nil {
		return nil, memoAdmissionError(values.MemoMissingRelationWrapper, "memo.resultType", "Reference result type is not RELATION<T>")
	}
	if _, doubled := inner.RelationInner(); doubled {
		return nil, memoAdmissionError(values.MemoDoubleRelationWrapper, "memo.resultType", "Reference result type is RELATION<RELATION<T>>")
	}
	return exact, nil
}

// admitMemoRegistry answers ONLY the closed-manifest question: is this a
// concrete expression type the repository knows, and is it non-nil as that type?
//
// It is split from the result-type derivation below because the two are needed
// at DIFFERENT MOMENTS. The memo calls HashCodeWithoutChildren and
// EqualsWithoutChildren on a candidate before it has any Reference — those are
// OPEN interface methods, so a foreign implementation or a typed nil reaches
// them first and this switch is what stands in the way. The derivation cannot
// move that early (it is the expensive half and the memo may be about to
// discard the candidate as a duplicate), and this half does not need to be
// late: it is a pure type switch and allocates nothing.
//
// Java's shape is the same split by a different route. Reference.insertUnchecked
// wraps its type-agreement check in Debugger.sanityCheck, which does not run in
// production at all; the check that always runs is Reference.getResultType's
// Verify.verify, taken LAZILY when the type is demanded. So: cheap structural
// guard early, expensive type agreement late.
func admitMemoRegistry(expression expressions.RelationalExpression) error {
	if expression == nil {
		return memoAdmissionError(values.MemoUnsupportedExpression, "memo.member", "expression is nil")
	}
	if known, err := admitMemoExpressionRegistry(expression); known {
		return err
	}
	if known, err := admitMemoPlanRegistryFirst(expression); known {
		return err
	}
	if known, err := admitMemoPlanRegistrySecond(expression); known {
		return err
	}
	return memoAdmissionError(values.MemoUnsupportedExpression, "memo.member", "expression concrete type is outside the repository manifest")
}

func admitMemoExpressionRegistry(expression expressions.RelationalExpression) (bool, error) {
	switch typed := expression.(type) {
	case *expressions.DeleteExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.ExplodeExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.FullUnorderedScanExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.GroupByExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.InsertExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalDistinctExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalFilterExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalIntersectionExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalLimitExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalSortExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalTypeFilterExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalUnionExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalUniqueExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.LogicalValuesExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.MatchableSortExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.RecursiveUnionExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.SelectExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.TableFunctionExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.TempTableInsertExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.TempTableScanExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *expressions.UpdateExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *scanPlanExpression:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	default:
		return false, nil
	}
	return true, nil
}

func admitMemoPlanRegistryFirst(expression expressions.RelationalExpression) (bool, error) {
	switch typed := expression.(type) {
	case *plans.RecordQueryAggregateIndexPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryComparatorPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryCoveringIndexPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryDefaultOnEmptyPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryDeletePlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryDistinctPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryExplodePlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryFilterPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryFirstOrDefaultPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryFlatMapPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryInJoinPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryInMemorySortPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryInUnionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryIndexPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryInsertPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryIntersectionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryLimitPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	default:
		return false, nil
	}
	return true, nil
}

func admitMemoPlanRegistrySecond(expression expressions.RelationalExpression) (bool, error) {
	switch typed := expression.(type) {
	case *plans.RecordQueryLoadByKeysPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryMapPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryMergeSortUnionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryMultiIntersectionOnValuesPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryNestedLoopJoinPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryPredicatesFilterPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryRecursiveDfsJoinPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryRecursiveLevelUnionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryScanPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryScoreForRankPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQuerySelectorPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryStreamingAggregationPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryTableFunctionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryTempTableInsertPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryTempTableScanPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryTextIndexPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryTypeFilterPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryUnionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryUnorderedUnionPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryUpdatePlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryValuesPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	case *plans.RecordQueryVectorIndexPlan:
		if typed == nil {
			return true, unsupportedTypedNilExpression()
		}
	default:
		return false, nil
	}
	return true, nil
}

// admitMemoExpression is the registry check followed by the exact result-type
// derivation. Callers that need only the first half — because they are about to
// call an OPEN method on the expression and must know it is a manifest member
// first — call admitMemoRegistry directly.
func admitMemoExpression(expression expressions.RelationalExpression) (values.ExactTypeHandle, error) {
	if err := admitMemoRegistry(expression); err != nil {
		return nil, err
	}

	result := expression.GetResultValue()
	if result == nil {
		return nil, memoAdmissionError(values.MemoResultTypeMismatch, "memo.member.result", "expression returned a nil result Value")
	}
	objectType, err := values.ExactTypeForValue(result)
	if err != nil {
		return nil, fmt.Errorf("memo member result type: %w", err)
	}
	if _, alreadyRelation := objectType.RelationInner(); alreadyRelation {
		return nil, memoAdmissionError(values.MemoDoubleRelationWrapper, "memo.member.resultType", "expression result Value already has a RELATION type")
	}
	relationType, err := values.ExactRelationOfHandle(objectType)
	if err != nil {
		return nil, fmt.Errorf("memo member result type: %w", err)
	}
	inner, ok := relationType.RelationInner()
	if !ok || inner == nil {
		return nil, memoAdmissionError(values.MemoMissingRelationWrapper, "memo.member.resultType", "failed to construct RELATION<T> result type")
	}
	if _, doubled := inner.RelationInner(); doubled {
		return nil, memoAdmissionError(values.MemoDoubleRelationWrapper, "memo.member.resultType", "expression result Value already has a RELATION type")
	}
	return relationType, nil
}

func unsupportedTypedNilExpression() error {
	return memoAdmissionError(values.MemoUnsupportedExpression, "memo.member", "repository expression is typed nil")
}

func memoAdmissionError(code values.ResolutionErrorCode, path, detail string) error {
	return &values.ResolutionError{ErrorCode: code, Path: path, Detail: detail}
}

// InitialOf, FinalOf, and FinalOfAtStage are the checked root factories. They
// return no Reference until exact admission and the complete singleton commit
// succeed.
func InitialOf(expression expressions.RelationalExpression) (*expressions.Reference, error) {
	return referenceOfAt(expression, expressions.ReferenceExploratoryMembers, expressions.StageCanonical)
}

func FinalOf(expression expressions.RelationalExpression) (*expressions.Reference, error) {
	return referenceOfAt(expression, expressions.ReferenceFinalMembers, expressions.StagePlanned)
}

func FinalOfAtStage(expression expressions.RelationalExpression, stage expressions.PlannerStage) (*expressions.Reference, error) {
	return referenceOfAt(expression, expressions.ReferenceFinalMembers, stage)
}

func referenceOfAt(
	expression expressions.RelationalExpression,
	set expressions.ReferenceMemberSet,
	stage expressions.PlannerStage,
) (*expressions.Reference, error) {
	switch stage {
	case expressions.StageInitial, expressions.StageCanonical, expressions.StagePlanned:
	default:
		return nil, memoAdmissionError(values.MemoBatchConflict, "memo.stage", "unknown planner stage")
	}
	reference := &expressions.Reference{}
	batch, err := prepareReferenceMemberBatch(reference, []referenceMemberIntent{{set: set, expression: expression}})
	if err != nil {
		return nil, err
	}
	if err := batch.commit(); err != nil {
		return nil, err
	}
	if stage != expressions.StageInitial {
		reference.AdvanceStagePreservingMembers(stage)
	}
	return reference, nil
}
