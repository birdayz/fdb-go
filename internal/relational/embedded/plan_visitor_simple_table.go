// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

// visitSimpleTableBodyUnfolded builds the block; visitSimpleTableBody folds
// its ON-clause EXISTS afterwards.
func (v *PlanVisitor) visitSimpleTableBodyUnfolded(simpleTable *antlrgen.SimpleTableContext) (_ logical.LogicalOperator, err error) {
	// Step 1: parse the source before classifying the SELECT list. An absent
	// FROM yields a singleton with no visible attributes, as in QueryVisitor.
	fs, err := parseFromSource(simpleTable)
	if err != nil {
		return nil, err
	}
	fs.enclosingScope = v.enclosingScope
	v.resolveEnclosingAliasSources(fs)
	v.assignDerivedSourceBindings(fs)
	if err := v.prepareDerivedSourceBodies(fs); err != nil {
		return nil, err
	}

	// Classify SELECT elements, GROUP BY, HAVING, ORDER BY.
	//
	// The classifier is handed a star expander built from the FROM clause
	// alone. A `SELECT *` under GROUP BY has to be expanded BEFORE the
	// grouping rules are applied to it — Java generates the select-where
	// operator first (QueryVisitor.java:275) and expands the star against it
	// (QueryVisitor.java:286) before generateGroupBy validates the expansion
	// (LogicalOperator.java:436-439). Everything else in the classifier is
	// still pure parse-tree work.
	// The expander is built only when the branch that consumes it can be
	// reached at all, and even then it builds its scope LAZILY.
	//
	// GROUP BY, positional ORDER BY, and mixed star/ordinary SELECT slots
	// consume the expander. Gate its construction on those typed parse-tree
	// shapes: laziness alone still allocates a closure on every SELECT,
	// including star-free joins. A nil expander is the classifier's "cannot
	// expand" signal; branches outside these shapes do not consult it.
	var expandStar starExpander
	if simpleTable.GroupByClause() != nil || hasPositionalOrderBy(simpleTable) || hasMixedSelectStar(simpleTable) {
		expandStar = starExpanderFor(fs, v.md, v.templateName, v.cteScopes, v.enclosingScope)
	}
	unknownFn := unknownScalarFunction(simpleTable.SelectElements(), v.md)
	cls, err := classifySelectElements(simpleTable, expandStar)
	if err != nil {
		return nil, err
	}
	v.moveCorrelatedGroupColumns(cls, fs, simpleTable, expandStar)

	// Validate unsupported functions before building the plan.
	for _, expr := range cls.projExprs {
		if fn := findUnsupportedFunctionInParseTree(expr); fn != "" {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"Unsupported operator "+fn)
		}
	}

	resolvesToTable := newUnnestTableResolver(v.md, v.templateName)
	if err := retargetUsingJoins(fs.tableName, fs.tableAlias,
		fs.derivedQuery == nil && fs.inlineValues == nil && fs.tableName != "",
		fs.derivedQuery, fs.catalogAwareInnerPlan, fs.joins, v.md, v.templateName,
		cteNamePredicate(v.cteScopes), v.cteScopes, v.unnestLegDescriber(fs)); err != nil {
		return nil, err
	}

	op, err := v.visitFrom(simpleTable, fs)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, nil
	}

	// AT-on-a-table rejection (Java's generateAccess, at FROM-source analysis
	// time): a comma source carrying an AT ordinal alias that is in truth a TABLE /
	// non-array source (`FROM T1, U AT O`, `FROM T1, T1.ID AS X AT O`, …) is
	// WRONG_OBJECT_TYPE. Surfacing it HERE — before the SELECT/WHERE column
	// resolution below — prevents a scope-level undefined-column (the AT source's
	// virtual unnest binding shadows the real table, so a `U.ID` reference fails to
	// resolve) from MASKING the intended 42809. Mirrors the translator's
	// translateUnnestJoin AT-rejection exactly. RFC-142.
	if v.md != nil {
		if err := rejectAtOrdinalityOnTableWithCTEs(op, v.md, v.cteProducers, v.enclosingScope); err != nil {
			return nil, err
		}
	}
	// Repeated SQL labels (including AS X AT X) are legal here. Resolution
	// reports ambiguity only when a reference selects competing attributes;
	// the element and ordinal retain separate physical slots. RFC-256.

	// Step 2: WHERE → wrap with filter directly from ANTLR.
	op = v.visitWhere(op, simpleTable)

	// Step 3: SELECT + GROUP BY + HAVING → aggregate classification
	// and operator building.
	op, stripPrefix, err := v.visitSelectGroupBy(op, cls, fs)
	if err != nil {
		return nil, err
	}

	// Positional consumers share the classifier's expanded visible slots.
	selectCols, selectAliases := cls.selectCols, cls.selectAliases

	// Step 4: ORDER BY → wrap with sort directly from ANTLR. Reads
	// simpleTable.OrderByClause() and resolves positional references
	// against the SELECT column list.
	hasAggregate := cls.countStar || len(cls.aggCols) > 0
	op = v.visitOrderBy(op, simpleTable, selectCols, selectAliases, cls.aggCols, stripPrefix, groupKeyRefDisplays(cls.groupBy), cls.groupByAliases, cls.postSortStripProj, cls.postSortSQLNames, cls.postSortAggregateOutputOrdinals)

	// Post-sort strip projection: when hasSortOnly is true in the
	// aggregate path, the visible-only projection is deferred past
	// Sort so sort-key columns remain accessible.
	if len(cls.postSortStripProj) > 0 {
		proj := logical.NewProject(op, cls.postSortStripProj, cls.postSortStripAliases)
		proj.AggregateOutputOrdinals = append([]int(nil), cls.postSortAggregateOutputOrdinals...)
		proj.IsComputed = append([]bool(nil), cls.postSortIsComputed...)
		proj.SQLNames = append([]string(nil), cls.postSortSQLNames...)
		op = proj
	}

	// Step 5: Projection (non-aggregate) + DISTINCT → directly from
	// ANTLR. Only builds a projection for non-aggregate queries;
	// aggregate queries have their projection handled in visitSelectGroupBy.
	op = v.visitFinalProjection(op, cls, hasAggregate, stripPrefix)
	if simpleTable.DISTINCT() != nil {
		op = logical.NewDistinct(op)
	}

	// Step 6: LIMIT/OFFSET → wrap with limit directly from ANTLR. The LIMIT
	// is the OUTERMOST operator so it applies LAST — after the final
	// projection AND DISTINCT — matching SQL semantics (FROM→WHERE→GROUP BY→
	// HAVING→SELECT/DISTINCT→ORDER BY→LIMIT). RFC-128: with the LIMIT now a
	// real RecordQueryLimitPlan operator at its built position (no
	// post-execution hoist), stacking it below DISTINCT would dedup AFTER the
	// cap and return the wrong rows. It must wrap everything.
	op, limitErr := v.visitLimit(op, simpleTable)
	if limitErr != nil {
		return nil, limitErr
	}

	if v.md == nil {
		return op, nil
	}

	// --- Catalog-aware upgrades (inlined from _postBuild) ---
	//
	// Build a selectQuery from the classification + FROM source for the
	// upgrade functions. The operator tree was already built by the
	// visit methods above; the selectQuery carries parse-tree metadata
	// that the upgrade functions need for semantic resolution.
	sq := selectQueryFromClassification(cls, fs)
	sq.enclosingScope = v.enclosingScope
	rememberTemplateAliasTableQualifiers(sq, resolvesToTable)
	queryCTEScopes := singleSourceQueryBlockCTEScopes(sq, v.cteScopes, v.cteOnScopes)

	// Build the semantic scope once. All identifier resolution goes
	// through this scope — same architecture as Java's QueryVisitor
	// holding a SemanticAnalyzer.
	resolver := buildSelectScope(sq, v.md, v.templateName, queryCTEScopes)
	// Java resolves the WHERE before the select list (QueryVisitor.java:
	// 272-274 before :283-322): a fault in both reports the WHERE's.
	defer func() { err = whereFaultFirst(resolver, sq, err) }()
	if unknownFn != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+unknownFn)
	}

	// (1) Expand qualified stars (a.*) in the projection list.
	needRebuild := false
	if sq.projQualifier != "" && sq.projCols == nil {
		normalizeSoleQualifiedStar(sq)
		needRebuild = true
	}
	// A bare `SELECT *` over version-storing base tables expands into an
	// explicit non-ephemeral projection (the __ROW_VERSION pseudo-field must
	// not surface through the star — Java's nonEphemeralVisible star over the
	// ephemeral table-access attribute).
	if expanded, err := expandBareStarFromScope(sq, v.md, v.templateName, queryCTEScopes); err != nil {
		return nil, err
	} else if expanded {
		needRebuild = true
	}
	if hasProjectionStar(sq) {
		if starErr := expandProjectionStars(sq, v.md, v.templateName, queryCTEScopes); starErr != nil {
			return nil, starErr
		}
		needRebuild = true
	}
	if needRebuild {
		// The rebuild REPLACES op, discarding the LIMIT wrapper visitLimit
		// applied above — and sq (from selectQueryFromClassification) carries
		// limit:-1. Carry the clause's LIMIT/OFFSET into sq so buildSelectShell
		// re-applies it (RFC-128: with the post-execution hoist removed, the
		// in-tree operator is the only carrier; without this `SELECT a.* … LIMIT
		// 5` returned all rows). Only the rebuild path needs it — the non-rebuild
		// path keeps the visitLimit wrapper.
		// visitLimit above already validated the clause (a bad literal would
		// have returned early), so this re-read cannot error — but propagate
		// it rather than discard, keeping the reject total.
		var limitErr error
		if sq.limit, sq.offset, limitErr = parseLimitClause(simpleTable); limitErr != nil {
			return nil, limitErr
		}
		sq.resolvesToTable = newUnnestTableResolver(v.md, v.templateName)
		op = buildLogicalPlanForSelect(sq)
		if op == nil {
			return op, nil
		}
	}

	if err := bindLateralCollections(op, sq, v.md, v.templateName, queryCTEScopes); err != nil {
		return nil, err
	}

	// (2) Resolve projection columns through the scope.
	if resolver := aggregateClauseResolver(resolver, sq, v.md); resolver != nil && sq.projCols != nil && len(sq.aggCols) == 0 && !sq.countStar {
		proj := findProjection(op)
		for i, col := range sq.projCols {
			if col.bound != nil {
				if proj == nil || i >= len(proj.Projections) {
					return nil, api.NewError(api.ErrCodeInternalError, "star attribute has no logical projection slot")
				}
				if proj.ProjectedValues == nil {
					proj.ProjectedValues = make([]values.Value, len(proj.Projections))
				}
				proj.ProjectedValues[i] = col.bound
				continue
			}

			if i < len(sq.projExprs) && sq.projExprs[i] != nil {
				if proj != nil {
					wv, walkErr := resolver.WalkExpression(sq.projExprs[i])
					if walkErr != nil {
						var corrErr *CorrelatedExistsError
						if errors.As(walkErr, &corrErr) {
							return nil, corrErr
						}
						// A failed identifier is a semantic error, not an
						// unsupported-shape decline. Keep the first projection's
						// full reference instead of reporting a later column.
						var missing *semantic.ColumnNotFoundError
						if errors.As(walkErr, &missing) {
							return nil, mapColumnResolveError(walkErr, missing.Reference())
						}
						// The plan-time cast-pair gate's own rejection
						// (ResolveCast → 22F3H "No cast defined") must
						// surface verbatim: the name-channel fallback
						// below cannot plan the cast either and would
						// die later as an opaque 0AF00. Other walk
						// failures keep the fallback — they are
						// unwalkable-shape declines the legacy channel
						// may still plan.
						var apiErr *api.Error
						if errors.As(walkErr, &apiErr) && apiErr.Code == api.ErrCodeInvalidCast {
							return nil, apiErr
						}
					}
					if walkErr == nil && wv != nil {
						if proj.ProjectedValues == nil {
							proj.ProjectedValues = make([]values.Value, len(proj.Projections))
						}
						if i < len(proj.ProjectedValues) {
							proj.ProjectedValues[i] = wv
						}
					}
				}
				continue
			}
			if col.bare != "" {
				if err := resolveColumnRefStructural(resolver, col.bare, col.qualifier, col.qualified, col.segs); err != nil {
					return nil, err
				}
			} else if err := resolveColumnName(resolver, col.name); err != nil {
				return nil, err
			}
			// A BARE column that binds to a lateral-unnest SHADOWING source
			// (`FROM t, t.arr AS v, …`) must be projected QUALIFIED to the unnest
			// correlation (`v.v`), not as a bare `v`. The unnest element flows the
			// merged row under both bare `v` and qualified `v.v`, but a LATER FROM
			// item with its own `v` overwrites the bare key last-leg-wins in
			// mergeRows; the qualified `v.v` survives (dotted keys are preserved
			// verbatim). Without this the bare projection reads the wrong column
			// (P2, silent-wrong). RFC-142.
			if !col.qualified && col.bare != "" && proj != nil {
				id := semantic.FromNormalized(col.bare)
				qv, ok, qerr := resolver.ResolveColumnShadowingQualified(semantic.Identifier{}, id)
				if qerr == nil && ok {
					if proj.ProjectedValues == nil {
						proj.ProjectedValues = make([]values.Value, len(proj.Projections))
					}
					if i < len(proj.ProjectedValues) {
						proj.ProjectedValues[i] = qv
					}
				}
				var unresShadow *expr.UnresolvableOrdinalError
				if errors.As(qerr, &unresShadow) {
					// Born-baked (slice 2): the scope bound the name but the
					// source cannot answer a plan-time ordinal — never fall
					// through to the name channel.
					return nil, unresShadow
				}
				// A BARE non-shadowed column resolves through the scope so the
				// projection carries the construction-bound ordinal, by the SAME
				// shape rule the qualified site uses (resolveBaked). An
				// unresolvable name or a lazy result keeps the translator's name
				// emission unchanged.
				//
				// This used to accept ONLY the childless single-source bind, and
				// that is what made a bare reference lose an ordinal a qualified
				// one kept: over a multi-source FROM the resolver takes its
				// CORRELATED arm and hands back a QOV-child value, which the old
				// test rejected — leaving the slot nil with a good ordinal in
				// hand, for translateProjectOverExistsFilter to mint a lazy
				// carrier it has no bake pass to recover (RFC-223 §2).
				//
				// childlessOK=true preserves the single-source bind exactly. It
				// cannot admit a childless bake over a join: `needsQualification`
				// routes every multi-source bare resolution through the
				// correlated arm, so no childless value is produced there in the
				// first place.
				if proj.ProjectedValues == nil || (i < len(proj.ProjectedValues) && proj.ProjectedValues[i] == nil) {
					rv, rerr := resolveBareProjectionValue(resolver, col.bare)
					if rerr == nil {
						if resolved := resolveProjectionValue(rv); resolved != nil {
							if proj.ProjectedValues == nil {
								proj.ProjectedValues = make([]values.Value, len(proj.Projections))
							}
							if i < len(proj.ProjectedValues) {
								proj.ProjectedValues[i] = resolved
							}
						}
					}
					var unresIdent *expr.UnresolvableOrdinalError
					if errors.As(rerr, &unresIdent) {
						return nil, unresIdent
					}
				}
			}
			if col.qualified && proj != nil {
				if proj.ProjectedValues == nil {
					proj.ProjectedValues = make([]values.Value, len(proj.Projections))
				}
				if len(sq.joins) > 0 {
					// Qualified projections over joins run the per-attribute
					// check (Java's 42702), and a reference binding to a
					// LATER duplicate-alias leg is emitted QOV-correlated to
					// that leg's binding so the ordinal bake addresses the
					// right quantifier. Every other reference keeps the
					// alias-keyed merged-row read.
					qv, qerr := resolver.ResolveQualifiedProjectionPath(
						colRefIdentifiers(col.bare, col.qualifier, col.qualified, col.segs))
					if qerr != nil {
						var ambigErr *semantic.AmbiguousColumnError
						if errors.As(qerr, &ambigErr) {
							return nil, api.NewErrorf(api.ErrCodeAmbiguousColumn,
								"Ambiguous reference %s", ambigErr.Reference())
						}
						return nil, qerr
					}
					if i < len(proj.ProjectedValues) {
						if qv != nil {
							proj.ProjectedValues[i] = qv
						} else if bv := resolveQualifiedProjectionValuePath(resolver,
							colRefIdentifiers(col.bare, col.qualifier, col.qualified, col.segs)); bv != nil {
							// A qualified projection over a join emits the
							// resolver's QUANTIFIER-ADDRESSED source-relative
							// baked reference — the executor binds the leg
							// window off the merged row's own leg boundaries
							// (rowLegsBinder), so the read is positional. A
							// DUPLICATED bare leaf keeps its QUALIFIED datum
							// key (alias-pinned) so the two same-named columns
							// do not collapse; a unique leaf keys bare.
							proj.ProjectedValues[i] = bv
							if bareLeafDuplicated(sq.projCols, sq.projAliases, i) {
								mintQualifiedDatumKey(proj, i, col)
							}
						} else {
							// Born-baked (slice 3; the dup-alias flat-name
							// carve-out is RETIRED — a duplicated qualifier
							// bakes QOV(binding) per-attribute above, first
							// leg included, since only later duplicates were
							// renamed and QOV(alias) addresses exactly one
							// leg; ambiguous dup reads die 42702 upstream):
							// a validated qualified projection that cannot
							// bake a leg-window ordinal must fail the plan,
							// never mint a lazy name read.
							return nil, &expr.UnresolvableOrdinalError{Field: col.bare, Source: col.qualifier}
						}
					}
				} else {
					if rv, err := resolver.ResolveIdentifierPath(
						colRefIdentifiers(colBareOrName(col), col.qualifier, col.qualified, col.segs)); err == nil {
						if i < len(proj.ProjectedValues) {
							proj.ProjectedValues[i] = rv
						}
					}
				}
			}
		}
	}

	// (3) Validate ORDER BY columns (ambiguous/undefined, scalar subquery rejection).

	for _, ob := range sq.orderBy {
		if ob.rawExpr != nil {
			hasSubquery := false
			walkScalarSubqueries(ob.rawExpr, func(_ antlrgen.IQueryContext) {
				hasSubquery = true
			})
			if hasSubquery {
				return nil, api.NewError(api.ErrCodeUnsupportedSort,
					"ORDER BY with scalar subquery is not supported")
			}
			// RFC-141 R4: EXISTS in an ORDER BY key is NOT a
			// directly-handled position. The sort-key resolver carries no
			// SubqueryPlanner, so the EXISTS fails to resolve, the key keeps its
			// raw text form, and the existential is never evaluated → a silent
			// WRONG ORDERING (every row ties on a constant). Reject cleanly rather
			// than mis-order (mirrors the scalar-subquery rejection above).
			if expr.ContainsExistsAtom(ob.rawExpr) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"EXISTS in an ORDER BY clause is not yet supported")
			}
		}
	}
	if resolver := aggregateClauseResolver(resolver, sq, v.md); resolver != nil {
		for _, ob := range sq.orderBy {
			// Java resolves visible output aliases before consulting source scope,
			// including when the source has zero or one column with that name.
			if bare, matches := orderByOutputAliasBinding(ob.rawExpr, sq, resolver); bare && matches > 0 {
				if matches > 1 {
					name, _, _, _ := splitColumnRef(ob.rawExpr)
					return nil, api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous alias %s", name)
				}
				continue
			}
			if ob.rawExpr != nil {
				if _, walkErr := resolver.WalkExpression(ob.rawExpr); walkErr != nil {
					var ambigErr *semantic.AmbiguousColumnError
					if errors.As(walkErr, &ambigErr) {
						// Java's exact SemanticAnalyzer text — the reference as
						// written, byte-equal in the conformance harness
						// (verified for duplicate AND distinct aliases).
						return nil, api.NewErrorf(api.ErrCodeAmbiguousColumn,
							"Ambiguous reference %s", ambigErr.Reference())
					}
					var srcNotFound *semantic.SourceNotFoundError
					if errors.As(walkErr, &srcNotFound) {
						return nil, unknownSourceError(srcNotFound)
					}
					var notFoundErr *semantic.ColumnNotFoundError
					if errors.As(walkErr, &notFoundErr) {
						if ob.bare != "" {
							if resolveColumnRefStructural(resolver, ob.bare, ob.qualifier, ob.qualified, ob.segs) == nil {
								continue
							}
						} else if ob.colName != "" && resolveColumnName(resolver, ob.colName) == nil {
							continue
						}
						return nil, api.NewErrorf(api.ErrCodeUndefinedColumn,
							"Attempting to query non existing column %s", ob.colName)
					}
				}
			}
		}
	}

	// (4) Validate GROUP BY columns.
	if resolver := aggregateClauseResolver(resolver, sq, v.md); resolver != nil {
		for _, gb := range sq.groupBy {
			if gb.expr != nil || gb.bound != nil {
				continue
			}
			if gb.bare != "" {
				if err := resolveColumnRefStructural(resolver, gb.bare, gb.qualifier, gb.qualified, gb.segs); err != nil {
					return nil, err
				}
			} else if err := resolveColumnName(resolver, gb.display); err != nil {
				return nil, err
			}
		}
	}

	// (5) Validate aggregate argument columns.
	for _, resolver := range selectListResolvers(resolver, sq, v.md) {
		for _, ac := range sq.aggCols {
			if ac.aggArg != "" && ac.aggExpr == nil {
				if ac.aggArgBare != "" {
					if err := resolveColumnRefStructural(resolver, ac.aggArgBare, ac.aggArgQualifier, ac.aggArgQualified, ac.aggArgSegs); err != nil {
						return nil, err
					}
				} else if err := resolveColumnName(resolver, ac.aggArg); err != nil {
					return nil, err
				}
			}
		}
	}

	// (5b) Validate SELECT-list group-column re-reads through the scope: a
	// BARE re-read that is ambiguous across sources (GROUP BY po.id, pi.id
	// re-read as `id`) is 42702 (Java AMBIGUOUS_COLUMN) — the aggregate
	// output-name table matches keys qualifier-stripped, so an unvalidated
	// bare re-read would silently bind ONE leg's key last-wins.
	// Expression-redirected entries (groupCol = the GROUP BY expression's
	// display) carry no column reference and are skipped.
	for _, resolver := range selectListResolvers(resolver, sq, v.md) {
		exprKeyDisplays := map[string]bool{}
		for _, gn := range sq.groupBy {
			if gn.expr != nil {
				exprKeyDisplays[gn.display] = true
			}
		}
		for _, ac := range sq.aggCols {
			if ac.groupCol == "" || ac.groupColBare == "" || ac.groupColValue != nil || exprKeyDisplays[ac.groupCol] {
				continue
			}
			if err := resolveColumnRefStructural(resolver, ac.groupColBare, ac.groupColQualifier, ac.groupColQualified, ac.groupColSegs); err != nil {
				return nil, err
			}
		}
	}

	// (6) Validate GROUP BY projection constraints (42803), the QUALIFY of
	// an aggregated block first (42703).
	if err := validateQualifyOverAggregate(sq, resolver); err != nil {
		return nil, err
	}
	if len(sq.groupBy) > 0 && !sq.countStar {
		if err := validateGroupByProjection(sq, v.md, resolver); err != nil {
			return nil, err
		}
	}

	// (7) Detect overflow numeric literals and correlated-subquery
	// rejections in projection expressions.
	for _, resolver := range selectListResolvers(resolver, sq, v.md) {
		for _, e := range sq.projExprs {
			if e == nil {
				continue
			}
			if _, walkErr := resolver.WalkExpressionForProjection(e); walkErr != nil {
				var nfe *recordlayer.NumberFormatError
				if errors.As(walkErr, &nfe) {
					return nil, walkErr
				}
				var binErr *expr.InvalidBinaryLiteralError
				if errors.As(walkErr, &binErr) {
					return nil, api.NewError(api.ErrCodeInvalidBinaryRepresentation, binErr.Error())
				}
				var corrErr *CorrelatedExistsError
				if errors.As(walkErr, &corrErr) {
					// Route through the SAME classifier the WHERE-EXISTS path uses so
					// both forms agree on the SQLSTATE: a GENUINE resolution failure in
					// the ON (missing column/source) unwraps to 42703/42702, while only a
					// DELIBERATE Unsupported decline (nested-subquery / OUTER-ON /
					// collision / RIGHT-FULL) reports 0A000. Without this the projected
					// path reported 0A000 for a genuine missing column, diverging from the
					// WHERE-EXISTS path's 42703.
					if mapped := mapPredicateWalkError(walkErr); mapped != nil {
						return nil, mapped
					}
					return nil, api.NewError(api.ErrCodeUnsupportedOperation, corrErr.Error())
				}
				// RFC-141 R4 (P1b): a SELECT item with a NESTED EXISTS is
				// not foldable; reject cleanly (never a silent constant-false / NULL).
				var nestedExists *expr.NestedExistsProjectionError
				if errors.As(walkErr, &nestedExists) {
					return nil, api.NewError(api.ErrCodeUnsupportedQuery, nestedExists.Error())
				}
			}
		}
	}

	// (8) Derived-table references resolve to the OUTPUT column name verbatim;
	// the projection already emits under that name — nothing to rewrite.

	// (9) Upgrade JOIN ON predicates.
	if len(sq.joins) > 0 {
		if err := upgradeJoinOnPredicates(op, sq, v.md, v.templateName, queryCTEScopes, v.cteOnScopes, v.cteProducers); err != nil {
			return nil, err
		}
	}

	// (10) Upgrade aggregate operands + GROUP BY key values.
	if len(sq.aggCols) > 0 {
		if uerr := upgradeAggregateOperands(op, sq, v.md, v.templateName, queryCTEScopes); uerr != nil {
			return nil, uerr
		}
	}

	// (11) Create a unified SubqueryPlanner for EXISTS/scalar subqueries.
	existsPlanner := &existsSubqueryPlanner{
		bindings:     v.bindings,
		md:           v.md,
		templateName: v.templateName,
		outerScope:   resolverScope(resolver),
		outerScopes:  buildOuterScopeSources(sq, v.md, v.templateName, queryCTEScopes),
		cteScopes:    v.cteScopes,
		cteOnScopes:  v.cteOnScopes,
		cteProducers: v.cteProducers,
	}

	// (12) Upgrade projection values.
	if len(sq.projExprs) > 0 || len(sq.postAggExprs) > 0 {
		if err := upgradeProjectionValues(op, sq, v.md, v.templateName, queryCTEScopes, existsPlanner); err != nil {
			return nil, err
		}
	}
	// (13) Attach scalar subqueries from projections.
	if len(existsPlanner.scalarSubqueries) > 0 {
		if proj := findProjection(op); proj != nil {
			proj.ScalarSubqueries = existsPlanner.scalarSubqueries
		}
		existsPlanner.scalarSubqueries = nil
	}
	if len(existsPlanner.correlatedScalarSubqueries) > 0 {
		if proj := findProjection(op); proj != nil {
			proj.CorrelatedScalarSubqueries = existsPlanner.correlatedScalarSubqueries
		}
		existsPlanner.correlatedScalarSubqueries = nil
	}

	// (14) Upgrade HAVING predicate.
	if sq.havingExpr != nil {
		if herr := upgradeHavingPredicate(op, sq, v.md, v.templateName, queryCTEScopes, existsPlanner); herr != nil {
			return nil, herr
		}
	}

	// (15) Upgrade sort key values.
	if err := upgradeSortKeyValues(op, sq, v.md, v.templateName, queryCTEScopes); err != nil {
		return nil, err
	}

	// (15a) RFC-142 (P2a): a BARE ORDER BY sort key that binds to a
	// lateral-unnest SHADOWING source (`FROM t, t.arr AS v, …`) must sort by the
	// key QUALIFIED to the unnest correlation (`v.v`), exactly as the bare
	// PROJECTION column is qualified at step (2) above. The unnest element flows
	// the merged row under both bare `v` and qualified `v.v`, but a LATER FROM item
	// with its own `v` overwrites the bare sort key last-leg-wins in mergeRows; the
	// qualified `v.v` survives (dotted keys preserved verbatim). Without this the
	// SORT reads the wrong column (the projection reads `v.v`, the sort reads the
	// clobbered bare key) → rows in the WRONG ORDER (silent-wrong). Reuses the same
	// scope resolver and ResolveColumnShadowingQualified helper as the projection
	// path, so the two never diverge. RFC-142.
	if resolver != nil {
		if qerr := qualifyShadowedSortKeys(op, resolver); qerr != nil {
			return nil, qerr
		}
	}

	// (15b) RFC-141 Phase 2: register projected-EXISTS subqueries so the
	// translator attaches the existential quantifier and builds the FlatMap
	// even with no WHERE clause. upgradeProjectionValues already ran BuildExists
	// for projected EXISTS (populating existsPlanner.subqueries); synthesize a
	// filter to hold them. The existential boolean is computed by the
	// projection's ExistsValue inside the SelectExpression result value.
	if sq.whereExpr == nil && len(existsPlanner.subqueries) > 0 && projectionHasExistsValue(op) {
		op = attachOrSynthesizeExistsFilter(op, existsPlanner.subqueries)
		existsPlanner.subqueries = nil
	}

	// (16) Upgrade WHERE predicate.
	if sq.whereExpr == nil {
		// No WHERE, but a QUALIFY filter (vector K-NN ROW_NUMBER() <= K) must
		// still be attached — synthesize a filter above the scan if none exists.
		qualPred, qErr := buildQualifyPredicate(v.md, v.templateName, sq, queryCTEScopes)
		if qErr != nil {
			return nil, qErr
		}
		if qualPred != nil {
			op = attachOrSynthesizeFilter(op, qualPred)
			op = wrapGlobalRankVectorLimit(op, qualPred)
		}
		return op, nil
	}

	// RFC-141 R4: an EXISTS atom in the WHERE clause is directly-handled
	// only when it is a top-level boolean term (the whole WHERE, an AND conjunct,
	// or a single-NOT). An EXISTS nested inside a SCALAR expression — `WHERE CASE
	// WHEN EXISTS(...) THEN 1 ELSE 0 END = 1`, `WHERE (EXISTS(...)) = true`,
	// `WHERE f(EXISTS(...))` — is lowered into a scalar Value (a CASE / comparison
	// operand) with no existential quantifier driving it, so it evaluates to a
	// constant false → a silent wrong result (every row dropped). Detect such a
	// buried EXISTS structurally on the parse tree (the WHERE companion to the
	// projected nested-EXISTS guard) and reject cleanly.
	if expr.WhereExistsInScalarPosition(sq.whereExpr.Expression()) {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"EXISTS nested in a scalar expression is not yet supported")
	}

	var preWalkPred predicates.QueryPredicate
	if resolver != nil && sq.whereExpr.Expression() != nil {
		walked, walkErr := walkSubqueryPredicate(resolver, existsPlanner, sq.whereExpr.Expression())
		if walkErr != nil {
			// Classify the walk failure through the SHARED mapper (the same one the
			// projected-EXISTS path and every mapPredicateWalkError caller use) so
			// every path agrees on the SQLSTATE: a genuine resolution error
			// (Ambiguous/ColumnNotFound/SourceNotFound/Shadow/…) → 42703/42702, a
			// deliberate unsupported-shape decline → 0A000, and a structured
			// *api.Error (a nested subquery build's own already-classified rejection,
			// e.g. RFC-141 R4's ErrCodeUnsupportedQuery) verbatim rather than the
			// generic "could not plan" of the text-fallback below. A single ladder
			// so a new arm can never reach one EXISTS path but not the other.
			if mapped := mapPredicateWalkError(walkErr); mapped != nil {
				return nil, mapped
			}
		} else {
			preWalkPred = walked
		}
	}

	hasSubqueries := len(existsPlanner.subqueries) > 0 ||
		len(existsPlanner.scalarSubqueries) > 0 ||
		len(existsPlanner.correlatedScalarSubqueries) > 0
	if hasSubqueries && preWalkPred != nil {
		pred := preWalkPred
		combined, qErr := combineQualifyPred(v.md, v.templateName, sq, queryCTEScopes, pred)
		if qErr != nil {
			return nil, qErr
		}
		if installErr := installFirstWherePredicate(op, combined); installErr != nil {
			return nil, installErr
		}
		if len(existsPlanner.subqueries) > 0 {
			if !upgradeFirstFilterExistsSubqueries(op, existsPlanner.subqueries) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"WHERE subqueries could not be installed on the logical plan")
			}
		}
		if len(existsPlanner.scalarSubqueries) > 0 {
			if !upgradeFirstFilterScalarSubqueries(op, existsPlanner.scalarSubqueries) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"WHERE scalar subqueries could not be installed on the logical plan")
			}
		}
		if len(existsPlanner.correlatedScalarSubqueries) > 0 {
			if !upgradeFirstFilterCorrelatedScalarSubqueries(op, existsPlanner.correlatedScalarSubqueries) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"WHERE correlated scalar subqueries could not be installed on the logical plan")
			}
		}
		op = wrapGlobalRankVectorLimit(op, combined)
		return op, nil
	}

	if preWalkPred != nil {
		pred := preWalkPred
		combined, qErr := combineQualifyPred(v.md, v.templateName, sq, queryCTEScopes, pred)
		if qErr != nil {
			return nil, qErr
		}
		if installErr := installFirstWherePredicate(op, combined); installErr != nil {
			return nil, installErr
		}
		op = wrapGlobalRankVectorLimit(op, combined)
		return op, nil
	}

	var pred predicates.QueryPredicate
	var predOk bool
	if queryCTEScopes != nil && len(sq.joins) == 0 {
		if src, found := queryCTEScopes[unicode15.ToUpperString(sq.tableName)]; found && src.Table != nil {
			// A TOMBSTONE entry (nil Table: declared CTE, schema underivable)
			// must not reach scope construction — ResolveColumn nil-derefs.
			pred, predOk = buildWherePredicateFromCTEScope(src, sq.tableAlias, sq.whereExpr, v.md)
		}
	}
	if !predOk && queryCTEScopes != nil && len(sq.joins) > 0 {
		pred, predOk = buildWherePredicateForJoinsWithCTEScopes(v.md, v.templateName, sq, sq.whereExpr, queryCTEScopes)
	}
	if !predOk {
		pred, predOk = buildWherePredicate(v.md, v.templateName, sq, sq.whereExpr)
	}
	if !predOk {
		// Keep the canonical text filter created by visitWhere. The Cascades
		// translator deliberately declines text-only filters, so this remains
		// fail closed while downstream table/CTE validation can report a more
		// specific SQLSTATE for an unresolved source.
		return op, nil
	}
	if installErr := installFirstWherePredicate(op, pred); installErr != nil {
		return nil, installErr
	}
	return op, nil
}
