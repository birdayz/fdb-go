// Portions derived from FoundationDB Record Layer (SemanticAnalyzer.java,
// FieldValue.java, LogicalPlanFragment.java, Identifier.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package semantic

import (
	"fmt"
)

// NestedResolutionError reports a reference that resolved by DESCENDING into a
// struct column, asked of a lookup form that cannot express the descent. It is
// never a user-facing error: every SQL path resolves through
// ResolveQualifiedColumnNested. It exists so the chain-free form fails LOUDLY
// instead of answering with the struct root.
type NestedResolutionError struct {
	Qualifier Identifier
	Id        Identifier
}

func (e *NestedResolutionError) Error() string {
	return fmt.Sprintf("reference %s.%s descends into a struct column; resolve it "+
		"through ResolveQualifiedColumnNested, which carries the accessor chain",
		e.Qualifier.Name(), e.Id.Name())
}

// NestedAccessor is one resolved step of a descent INTO a struct column —
// Java's FieldValue.Accessor(name, ordinal) as lookupNestedField mints it
// (SemanticAnalyzer.java:586-588). Ordinal is the field's position in the
// enclosing struct's declared field list, which is the ordinal Java's
// resolveFieldPath ends up storing (FieldValue.java:288-295).
type NestedAccessor struct {
	// Name is the struct field's declared name.
	Name string
	// Ordinal is its position in the enclosing struct's field list.
	Ordinal int
	// Col is the field's own column view, so a consumer can type the result
	// and a deeper descent can continue from it.
	Col Column
}

// ResolveQualifiedColumnNested is ResolveQualifiedColumn plus Java's
// lookupNestedField rule (SemanticAnalyzer.java:481-488 — the fifth and last
// matching rule `lookup` applies per output attribute).
//
// Two candidate kinds, in Java's order (ResolvePathNested):
//
//   - a DIRECT match: `qualifier` names a FROM source and `col` is one of its
//     columns. This is the shape every reference had before struct columns
//     existed.
//   - a NESTED match: `qualifier` names a STRUCT COLUMN of some source in
//     scope and `col` is one of that struct's fields, so the reference
//     `home_address.city` descends rather than addressing a source.
//
// Java 4.14.2.0's resolveIdentifierMaybe looks the direct (qualified) match
// up first and the nested one only when that finds nothing, so a source's
// column outranks a same-named struct column's field (measured: `SELECT h.f
// FROM y, h` is table h's f). Two candidates of one kind at a level are an
// ambiguity ("Ambiguous reference %s", ErrorCode.AMBIGUOUS_COLUMN).
//
// Everything else about the level walk is unchanged, including the property
// that a zero-match level falls through to the parent.
func (s *Scope) ResolveQualifiedColumnNested(qualifier, col Identifier) (Column, ScopeSource, []NestedAccessor, error) {
	return s.ResolvePathNested([]Identifier{qualifier, col})
}

// descendStruct walks `rest` as a chain of struct-field steps starting from
// `col`, returning one NestedAccessor per step — Java's remainingPath accessor
// loop (SemanticAnalyzer.java:576-593). The loop is UNBOUNDED there and here:
// each step re-types on the field it just consumed, so `n.inner.leaf` descends
// as far as the declared struct nesting goes. A step whose current type is not
// a struct, or whose name is not one of its fields, fails the whole descent —
// Java returns Optional.empty() in both cases rather than a partial path.
//
// An empty `rest` succeeds with no accessors: the reference addresses the
// column itself, which is what makes the alias-qualified direct form
// (`a.id`) and the descending form (`a.n.sk`) one rule instead of two.
func descendStruct(col Column, rest []Identifier, pass resolutionPass) ([]NestedAccessor, bool) {
	if len(rest) == 0 {
		return nil, true
	}
	acc := make([]NestedAccessor, 0, len(rest))
	cur := col
	for _, seg := range rest {
		field, ord, found := pass.lookupStructField(cur, seg)
		if !found {
			return nil, false
		}
		acc = append(acc, NestedAccessor{Name: field.Id.Name(), Ordinal: ord, Col: field})
		cur = field
	}
	return acc, true
}

// ResolvePathNested resolves a dotted reference of ARBITRARY depth — the shape
// Java resolves natively because its Identifier carries `name` plus a
// `List<String> qualifier` and every rule reasons over the joined
// `fullyQualifiedName()` list (IdentifierVisitor.java:56-64 builds it segment
// by segment; SemanticAnalyzer.lookupNestedField consumes a matched PREFIX and
// walks whatever remains). Go's two-argument (qualifier, column) shape could
// express only the first two segments, so `a.n.sk` was flattened into a
// qualifier string "A.N" that names neither a source nor a struct column and
// the reference died as UNDEFINED_COLUMN.
//
// Two candidate kinds, in Java's order (SemanticAnalyzer.resolveIdentifierMaybe
// runs lookup(…, matchQualifiedOnly=true) and only when that finds nothing
// lookup(…, false)):
//
//   - QUALIFIED, first: the leading segments name the source (its alias, or the
//     whole NamePath), the next segment one of its columns, and the rest
//     descend into that column (`a.id`, `a.n.sk`, `T.W.id`); or Java's doubled
//     qualifier names a top-level column (doubledQualifierColumn, `t.t.c`).
//     Every such candidate at the level counts, so two are an ambiguity.
//   - STRUCT-RELATIVE, only when no qualified candidate exists: segs[0] names a
//     column of the source and segs[1:] descend into it (`n.sk`,
//     `n.inner.leaf`). It carries no source qualifier, so it is tried against
//     EVERY source in scope. Java's qualified lookup cannot produce it (a named
//     operator's attributes carry the operator's name, and a reference without
//     it is no prefix of theirs), so `x.f` over a table x with a column f and
//     a struct column x holding f is x's f, as Java answers (measured).
//
// The qualified arm is what keeps two sources declaring the same struct apart:
// `a.n.sk` and `b.n.sk` each match exactly one source because the leading
// segment is compared against the source ALIAS, not discarded. The RELAXED
// pass (the declared case over-resolution) takes both kinds together, so a
// fold that reaches a field by both readings is ambiguous rather than the
// first reading's, as resolveUpdateColumn's fold is.
//
// The scope-chain walk is unchanged from the two-segment form it subsumes:
// ambiguity at a level is terminal, a zero-match level falls through to the
// parent, and exhaustion reports ColumnNotFound when some alias matched
// somewhere and SourceNotFound when nothing did.
func (s *Scope) ResolvePathNested(segs []Identifier) (Column, ScopeSource, []NestedAccessor, error) {
	if len(segs) == 0 {
		return Column{}, ScopeSource{}, nil, &ColumnNotFoundError{}
	}
	if len(segs) == 1 {
		c, src, err := s.ResolveColumn(segs[0])
		return c, src, nil, err
	}
	qualifier := segs[0]
	leaf := segs[len(segs)-1]
	var firstAliasTable QualifiedName
	aliasSeen := false
	for cur := s; cur != nil; cur = cur.parent {
		var matches []pathCandidate
		// STRICT then RELAXED at this level; only then the parent. The
		// qualifier is compared exactly in BOTH passes — a source alias never
		// comes from a descriptor, so a fold has nothing to repair there.
		for _, pass := range [...]resolutionPass{strictPass, relaxedPass} {
			direct, structRelative, seen, table := cur.levelPathCandidates(segs, pass)
			if seen && !aliasSeen {
				aliasSeen, firstAliasTable = true, table
			}
			matches = narrowPathMatches(direct, structRelative, pass)
			if len(matches) > 0 {
				break
			}
		}
		switch len(matches) {
		case 1:
			return matches[0].col, matches[0].src, matches[0].accessors, nil
		case 0:
			continue // zero-match level: fall through to the parent (Java)
		default:
			sources := make([]Identifier, 0, len(matches))
			for _, m := range matches {
				sources = append(sources, m.src.Alias)
			}
			return Column{}, ScopeSource{}, nil, &AmbiguousColumnError{
				Id: leaf, Qualifier: qualifier, Path: segs,
				Matches: len(matches), Sources: sources,
			}
		}
	}
	if aliasSeen {
		return Column{}, ScopeSource{}, nil, &ColumnNotFoundError{TableName: firstAliasTable, Id: leaf, Path: append([]Identifier(nil), segs...)}
	}
	// Collect all visible aliases across the chain for a better
	// error message.
	all := s.AllSourcesRecursive()
	avail := make([]Identifier, 0, len(all))
	for _, src := range all {
		avail = append(avail, src.Alias)
	}
	return Column{}, ScopeSource{}, nil, &SourceNotFoundError{
		Alias: qualifier, Available: avail, Path: append([]Identifier(nil), segs...),
	}
}

// pathCandidate is one attribute a multi-segment path reads at a scope level.
type pathCandidate struct {
	col              Column
	src              ScopeSource
	accessors        []NestedAccessor
	ephemeralDerived bool
	// doubled marks the doubled reading's match. Java names it by its
	// attribute's own name, not by the requested path, so it does not
	// cover a nested match through an ephemeral whole object (lookup
	// drops an ephemeral-derived match only when a direct match carries
	// its name): `item.item.b` over a record element aliased item is
	// ambiguous (measured).
	doubled bool
}

// levelPathCandidates is ONE scope level's lookup of a multi-segment path under
// one pass. direct holds the readings Java's first (qualified-only) lookup
// returns — a source-qualified reading, a doubled reading, a struct column of
// an unnamed operator read by its bare name — and structRelative a named
// source's struct-relative readings, which only Java's second lookup returns.
// aliasSeen and firstAliasTable report the first source the leading segment
// named, for the refusal's wording.
func (s *Scope) levelPathCandidates(segs []Identifier, pass resolutionPass) (matches, structRelative []pathCandidate, aliasSeen bool, firstAliasTable QualifiedName) {
	qualifier := segs[0]
	for _, src := range s.sources {
		// Rule 5 (nested): segs[0] names a STRUCT column of this source.
		// Checked for EVERY source, not only alias-matching ones, because
		// the struct column is reached through the source's columns — the
		// reference `home_address.city` carries no source qualifier at all.
		k := src.qualifierLength(segs)
		for _, structCol := range matchingColumns(src.Table, qualifier, pass) {
			if acc, found := descendStruct(structCol, segs[1:], pass); found {
				c := pathCandidate{structCol, src, acc, structCol.Ephemeral, false}
				if src.Unnamed {
					// An unnamed operator's attribute keeps its qualified
					// name, so a reference spelling exactly that name is
					// the attribute's direct match, and Java stops there
					// (lookup's `continue`) before the nested path through
					// the same attribute: `ss.ss` over table ss with a
					// struct column ss holding ss is the column (measured).
					if k > 0 && len(segs) == k+1 && pass.matchesColumn(structCol, segs[k]) {
						continue
					}
					// Otherwise it is looked up by its bare name in the
					// qualified pass (lookupNestedField clears the
					// qualifier), beside the qualified reading.
					matches = append(matches, c)
				} else {
					structRelative = append(structRelative, c)
				}
			}
		}
		doubled, isDoubled := src.doubledQualifierColumn(segs)
		if k == 0 && !isDoubled {
			continue
		}
		if !aliasSeen {
			aliasSeen = true
			firstAliasTable = src.Table.Name()
		}
		// Per-attribute, exactly as the bare form: a source emitting the
		// name twice makes `nested.id` ambiguous, not first-match.
		if k > 0 {
			for _, c := range matchingColumns(src.Table, segs[k], pass) {
				// Through an unnamed operator, a path beginning with the
				// column's bare name is read from the column
				// (lookupNestedField's cleared-qualifier prefix) and never
				// as the qualified path through it: `x.x.f` over table x
				// with a struct column x names no column there (measured).
				if src.Unnamed && len(segs) > k+1 && pass.matchesColumn(c, segs[0]) {
					continue
				}
				// A lateral unnest's whole element is named by its bare
				// alias (LogicalOperator.generateCorrelatedFieldAccess
				// names the EphemeralExpression by the alias alone), so
				// through an unnamed operator nothing qualifies it:
				// `COUNT(item.item) … GROUP BY` is 42703 where
				// `COUNT(item)` is the element (measured).
				if src.Unnamed && src.Shadowing && src.FlowedObject != nil && c.Ephemeral {
					continue
				}
				acc, found := descendStruct(c, segs[k+1:], pass)
				if !found {
					continue
				}
				matches = append(matches, pathCandidate{c, src, acc, c.Ephemeral && len(acc) > 0, false})
			}
		}
		if isDoubled {
			for _, c := range matchingColumns(src.Table, doubled, pass) {
				// Java tries each attribute's direct forms before its
				// nested path and stops at the first that matches
				// (lookup's `continue`), so the doubled reading of a
				// column replaces a qualified path through that same
				// column rather than competing with it: `ss.ss.ss`, where
				// table ss has a struct column ss holding a field ss, is
				// the column (measured).
				kept := matches[:0]
				for _, m := range matches {
					if m.src.CorrelationName != src.CorrelationName || !m.col.Id.EqualsIgnoreQuoting(c.Id) {
						kept = append(kept, m)
					}
				}
				matches = append(kept, pathCandidate{c, src, nil, false, true})
			}
		}
	}
	return matches, structRelative, aliasSeen, firstAliasTable
}

// narrowPathMatches applies Java's lookup rules to one lookup's candidates: the
// struct-relative readings count only when no direct one does (strict), both
// together when folding; and a nested route through an ephemeral whole object
// drops out when a direct attribute carries the name.
func narrowPathMatches(matches, structRelative []pathCandidate, pass resolutionPass) []pathCandidate {
	// Java's second lookup: a named source's struct-relative reading
	// only when the qualified one found nothing (strict), both together
	// when folding.
	if pass == relaxedPass || len(matches) == 0 {
		matches = append(matches, structRelative...)
	}
	// Every match but the doubled one is named by this requested
	// identifier. Java drops a nested route through an ephemeral whole
	// object when a direct attribute already carries that name.
	// Independent non-ephemeral attributes still compete, regardless of
	// source.
	hasDirect := false
	for _, match := range matches {
		if !match.ephemeralDerived && !match.doubled {
			hasDirect = true
			break
		}
	}
	if hasDirect {
		kept := matches[:0]
		for _, match := range matches {
			if !match.ephemeralDerived {
				kept = append(kept, match)
			}
		}
		matches = kept
	}
	return matches
}

// ResolvePathAcrossLevels resolves a FROM item's correlated path as Java does:
// resolveCorrelatedIdentifier's resolveIdentifier over the operators of this
// query block and every enclosing one as ONE list
// (LogicalPlanFragment.getLogicalOperatorsIncludingOuter). Java looks up that
// list twice (SemanticAnalyzer.resolveIdentifier): the qualified-only lookup
// first, where more than one answer is ambiguous, and the struct-relative
// lookup only when the first finds nothing. So a qualified reading at one level
// wins over a struct-relative one at another — `EXISTS (SELECT 1 FROM w AS n,
// n.arr AS x)` under an outer t2 whose struct column n holds arr is the inner
// N.ARR (measured) — and two qualified readings at different levels are 42702
// (`EXISTS (SELECT 1 FROM w, w.arr AS v)` under an outer w, measured).
//
// Each level contributes the candidates ResolvePathNested reads there
// (levelPathCandidates), under the strict pass and then Go's relaxed pass,
// which folds case; the relaxed pass runs only when the strict one answers
// nothing at any level. A single-segment path is not a correlated identifier
// (Java refuses it as an unknown table before any lookup); it keeps
// ResolvePathNested's innermost-level reading.
func (s *Scope) ResolvePathAcrossLevels(segs []Identifier) (Column, ScopeSource, []NestedAccessor, error) {
	if len(segs) < 2 {
		return s.ResolvePathNested(segs)
	}
	for _, pass := range [...]resolutionPass{strictPass, relaxedPass} {
		var direct, structRelative []pathCandidate
		for cur := s; cur != nil; cur = cur.parent {
			d, r, _, _ := cur.levelPathCandidates(segs, pass)
			direct = append(direct, d...)
			structRelative = append(structRelative, r...)
		}
		matches := narrowPathMatches(direct, structRelative, pass)
		switch len(matches) {
		case 0:
			continue
		case 1:
			return matches[0].col, matches[0].src, matches[0].accessors, nil
		}
		sources := make([]Identifier, len(matches))
		for i, m := range matches {
			sources[i] = m.src.Alias
		}
		return Column{}, ScopeSource{}, nil, &AmbiguousColumnError{
			Id: segs[len(segs)-1], Qualifier: segs[0], Path: append([]Identifier(nil), segs...),
			Matches: len(matches), Sources: sources,
		}
	}
	// Nothing answers: ResolvePathNested's own refusal, which names what the
	// leading segment reached.
	return s.ResolvePathNested(segs)
}

// ResolveSourceQualifiedPath resolves a path whose leading segment is already
// proven by the grammar/caller to name a FROM source. Unlike ResolvePathNested,
// it does not also consider the leading segment as a struct column, which a
// FROM item's path never is once the FROM-item classifier has established that
// its first segment names a preceding source (`FROM t, t.records AS item,
// item.item AS leaf`). Nor does it take the doubled reading: its callers
// resolve Go's own expansion of a FROM item's path through a prior unnest's
// whole element (`item.m` read as `item.item.m`, unnestSemanticPath), never a
// path a user spelled, whose doubled reading ResolvePathNested and
// ResolvePathAcrossLevels take (`FROM w, w.w.arr AS x` unnests w.arr, measured).
//
// Duplicate source aliases retain Java's per-attribute ambiguity rule: all
// alias-matching sources at one scope level are considered, and more than one
// complete match is loud. Zero matches fall through to the parent exactly as
// ResolvePathNested does. An ordinary expression resolves through
// ResolvePathNested, which weighs the source-qualified reading against the
// struct-relative and doubled ones as Java's lookup does.
func (s *Scope) ResolveSourceQualifiedPath(segs []Identifier) (Column, ScopeSource, []NestedAccessor, error) {
	if len(segs) < 2 {
		return Column{}, ScopeSource{}, nil, &ColumnNotFoundError{}
	}
	qualifier := segs[0]
	leaf := segs[len(segs)-1]
	var firstAliasTable QualifiedName
	aliasSeen := false
	for cur := s; cur != nil; cur = cur.parent {
		var matches []struct {
			col       Column
			src       ScopeSource
			accessors []NestedAccessor
		}
		// STRICT then RELAXED at this level, as in ResolvePathNested.
		for _, pass := range [...]resolutionPass{strictPass, relaxedPass} {
			for _, src := range cur.sources {
				k := src.qualifierLength(segs)
				if k == 0 {
					continue
				}
				if !aliasSeen {
					aliasSeen = true
					firstAliasTable = src.Table.Name()
				}
				for _, c := range matchingColumns(src.Table, segs[k], pass) {
					accessors, found := descendStruct(c, segs[k+1:], pass)
					if !found {
						continue
					}
					matches = append(matches, struct {
						col       Column
						src       ScopeSource
						accessors []NestedAccessor
					}{c, src, accessors})
				}
			}
			if len(matches) > 0 {
				break
			}
		}
		switch len(matches) {
		case 1:
			return matches[0].col, matches[0].src, matches[0].accessors, nil
		case 0:
			continue
		default:
			sources := make([]Identifier, 0, len(matches))
			for _, match := range matches {
				sources = append(sources, match.src.Alias)
			}
			return Column{}, ScopeSource{}, nil, &AmbiguousColumnError{
				Id: leaf, Qualifier: qualifier, Path: segs,
				Matches: len(matches), Sources: sources,
			}
		}
	}
	if aliasSeen {
		return Column{}, ScopeSource{}, nil, &ColumnNotFoundError{TableName: firstAliasTable, Id: leaf, Path: append([]Identifier(nil), segs...)}
	}
	all := s.AllSourcesRecursive()
	available := make([]Identifier, 0, len(all))
	for _, src := range all {
		available = append(available, src.Alias)
	}
	return Column{}, ScopeSource{}, nil, &SourceNotFoundError{Alias: qualifier, Available: available, Path: append([]Identifier(nil), segs...)}
}

// AmbiguousColumnError is returned when a column reference matches
// multiple sources at the same scope level — bare (two tables expose
// the name) or qualified (two same-aliased sources both carry the
// column, Java's per-attribute 42702). Carries the conflicting
// identifier and the conflicting source aliases so the user knows
// which tables to qualify against.
type AmbiguousColumnError struct {
	Id Identifier
	// Qualifier is the reference's qualifier for the QUALIFIED form
	// (`a.id` over duplicate aliases both carrying id); zero for a bare
	// reference. Callers render Java's exact message from the reference
	// as written: `Ambiguous reference A.ID` / `Ambiguous reference ID`.
	Qualifier Identifier
	// Path is the reference's FULL segment list when it was resolved as a
	// dotted path (`a.n.sk` → [A N SK]). Qualifier/Id keep the first and last
	// segments so two-segment callers are unaffected, but they cannot render a
	// deeper reference AS WRITTEN — and the rendering is the message operand
	// Java prints, so a three-segment ambiguity would otherwise report a
	// reference the user never typed. Empty for callers that pass no path.
	Path []Identifier
	// Matches is always equal to len(Sources); exists as a
	// convenience accessor for callers who don't need the full
	// alias list. Future API tightening may remove it — prefer
	// len(Sources) for new code.
	Matches int
	// Sources is the list of ScopeSource aliases that matched,
	// allowing the user-facing message to suggest
	// `alias.column` for each candidate.
	Sources []Identifier
}

// Reference renders the ambiguous reference AS WRITTEN (normalized) — Java's
// message operand: `A.ID` for a qualified reference, `ID` for a bare one.
// The callers' user-facing mapping is `Ambiguous reference %s` byte-equal to
// Java's SemanticAnalyzer text (verified for duplicate AND distinct aliases,
// bare AND qualified).
func (e *AmbiguousColumnError) Reference() string {
	if len(e.Path) > 0 {
		parts := make([]string, len(e.Path))
		for i, p := range e.Path {
			parts[i] = p.Name()
		}
		return joinStrings(parts, ".")
	}
	if e.Qualifier.Name() != "" {
		return e.Qualifier.Name() + "." + e.Id.Name()
	}
	return e.Id.Name()
}

func (e *AmbiguousColumnError) Error() string {
	if len(e.Sources) == 0 {
		return fmt.Sprintf("ambiguous column %s (matches %d sources)", e.Reference(), e.Matches)
	}
	names := make([]string, 0, len(e.Sources))
	for _, s := range e.Sources {
		names = append(names, s.Name())
	}
	return fmt.Sprintf("ambiguous column %s (matched by: %s)", e.Reference(), joinStrings(names, ", "))
}

// joinStrings is a tiny strings.Join to avoid pulling strings into
// the package import surface (we already ToUpper via strings
// elsewhere — reuse would be fine but this keeps the error-building
// path cheap).
func joinStrings(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	out := parts[0]
	for _, p := range parts[1:] {
		out += sep + p
	}
	return out
}

// SourceNotFoundError is returned when a qualifier doesn't match
// any FROM-clause alias in the scope chain. Carries the list of
// available aliases (inner-first) so callers can render a "did you
// mean?" suggestion.
type SourceNotFoundError struct {
	Alias     Identifier
	Available []Identifier
	// Path is the column reference as written (`Q.ID`) when a column
	// lookup, not a star expansion, missed the qualifier.
	Path []Identifier
}

// Reference renders the reference as written: the column path when a column
// lookup missed its qualifier, else the qualifier alone.
func (e *SourceNotFoundError) Reference() string {
	if len(e.Path) == 0 {
		return e.Alias.Name()
	}
	parts := make([]string, len(e.Path))
	for i, part := range e.Path {
		parts[i] = part.Name()
	}
	return joinStrings(parts, ".")
}

func (e *SourceNotFoundError) Error() string {
	if len(e.Available) == 0 {
		return fmt.Sprintf("no FROM source aliased as %s", e.Alias)
	}
	names := make([]string, 0, len(e.Available))
	for _, a := range e.Available {
		names = append(names, a.Name())
	}
	return fmt.Sprintf("no FROM source aliased as %s (available: %s)",
		e.Alias, joinStrings(names, ", "))
}

// UnresolvableSourceError reports an attempt to add a scope source with no
// Table — the declared-but-underivable CTE tombstone reaching a resolver.
type UnresolvableSourceError struct {
	Alias Identifier
}

func (e *UnresolvableSourceError) Error() string {
	return "source " + e.Alias.Name() + " has no resolvable schema in this context"
}

// DuplicateAliasError is returned by AddSource when the same alias
// is already registered at this scope level.
type DuplicateAliasError struct {
	Alias Identifier
}

func (e *DuplicateAliasError) Error() string {
	return fmt.Sprintf("duplicate alias %s in FROM clause", e.Alias)
}

// CorrelatedShadowError is returned when a qualified reference resolves to a
// PARENT-scope source (Java's zero-match fallthrough) whose correlation name
// is SHADOWED by a local FROM source that lacks the column — an
// emitted-uncorrelatable case. Emitting QOV(correlation) would bind the local
// (inner) leg's quantifier, so resolution declines LOUDLY (never wrong rows);
// this matches Java (unique quantifier ids) and will flip once cross-scope
// binding ids are supported. Carries the reference as written for the
// surfaced message.
type CorrelatedShadowError struct {
	Qualifier string
	Field     string
}

func (e *CorrelatedShadowError) Error() string {
	return fmt.Sprintf("correlated reference %s.%s is shadowed by a same-named FROM source that lacks the column; cross-scope binding is not yet supported", e.Qualifier, e.Field)
}
