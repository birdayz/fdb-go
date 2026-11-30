// Portions derived from FoundationDB Record Layer (PlannerConfiguration.java,
// RewritingRuleSet.java, QueryCacheKey.java,
// RecordQueryPlannerConfiguration.java, and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"database/sql/driver"
	"sort"
	"strconv"
	"strings"

	"fdb.dev/internal/recordlayer/indexfetch"
	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// plannerOptions is the planner-facing projection of api.Options, resolved
// once into the two things the Cascades planner consumes: a disabled rule-name
// set and a PlannerConfiguration.
//
// Java's relational `PlannerConfiguration.of(readableIndexes, options)` takes a
// readable-index view alongside the options. That view is now carried too — see
// cascadesGenerator.fetchReadableIndexes, which ports
// PlanContext.Builder.getReadableIndexes — and it is resolved by the generator
// rather than here, because it comes from the STORE rather than from the
// connection's options.
//
// It handles the four option names Java's PlannerConfiguration reads —
// DISABLED_PLANNER_RULES, DISABLE_PLANNER_REWRITING, PLAN_RIGHT_DEEP and
// INDEX_FETCH_METHOD (via OptionsUtils.getIndexFetchMethod) — plus Go's own
// planner options.
//
// plannerOptionsFrom is the only place that reads the option names, and
// newCascadesPlanner is the only place that turns the result into a planner.
// Both take the whole plannerOptions value, so no caller of the funnel can
// honor one option and drop another. That is a single-funnel convention, not a
// type-system guarantee: cascades.NewPlanner is exported, so a new file in this
// package could still bypass newCascadesPlanner and get the defaults silently.
// Route new planner construction through the funnel.
type plannerOptions struct {
	// bindQueryLiterals makes the harness plan with production's statement-pool
	// references instead of literals.
	bindQueryLiterals bool
	// useCollectedStatistics is OptPlannerStatistics (RFC-236).
	useCollectedStatistics bool
	// disabledRules is the union of the user's DISABLED_PLANNER_RULES and,
	// when DISABLE_PLANNER_REWRITING is set, the optional rewriting rules.
	// Java merges the two into the same disabledTransformationRules set
	// (setDisabledTransformationRuleNames followed by disableRewritingRules,
	// which itself calls disableTransformationRule per rule), so they are one
	// field here too rather than two flags the planner would have to
	// re-combine. Names use Java's simple-class-name spelling.
	disabledRules map[string]struct{}

	// config is the Cascades PlannerConfiguration these options imply. What the
	// options do not set keeps the Java default, exactly as Java's
	// buildRecordQueryPlannerConfiguration leaves everything it does not set at
	// RecordQueryPlannerConfiguration's default.
	config cascades.PlannerConfiguration

	// Java's three Cascades budgets, 0 = unbounded. They only decide whether
	// planning fails, never which plan wins, so cacheKeyPart leaves them out.
	maxTaskQueueSize, maxTotalTaskCount, maxNumMatchesPerRuleCall int

	// trace attributes the run's work for the no-FDB diagnostics harness; the
	// connection path never sets it.
	trace *cascades.PlannerTrace

	// params are statement parameters the no-FDB harness binds as the
	// connection does (bindStatementParameters), so it plans the statement a
	// caller executes rather than one with untyped placeholders. The
	// connection path binds its own and never sets it.
	params []driver.NamedValue

	// ruleObserver is the no-FDB harness's rule-call observer (WS-F W6 step
	// 1); the connection path never sets it.
	ruleObserver func(cascades.ObservedRuleCall)
}

// plannerOptionsFrom resolves the connection's api.Options into the planner's
// view of them. Ports the option-reading half of Java's
// `PlannerConfiguration.of` + `buildRecordQueryPlannerConfiguration`
// (fdb-relational-core .../query/PlannerConfiguration.java).
//
// A nil/empty Options yields the Java defaults (no disabled rules, rewriting
// on, right-deep off), except that an unset INDEX_FETCH_METHOD plans
// SCAN_AND_FETCH where Java's falls back to USE_REMOTE_FETCH_WITH_FALLBACK
// (DIVERGENCES.md).
//
// Unrecognized rule names are carried through rather than rejected: Java's
// setDisabledTransformationRuleNames copies the strings verbatim and never
// resolves them against the rule set, so a name that matches nothing is inert
// in both engines. Rejecting here would fail queries Java accepts.
func plannerOptionsFrom(o *api.Options) plannerOptions {
	po := plannerOptions{config: cascades.DefaultPlannerConfiguration()}
	// Java's buildRecordQueryPlannerConfiguration plans every SQL query with
	// PREFER_INDEX.
	po.config.IndexScanPreference = cascades.PreferIndex
	// PlannerConfiguration.java:161 sets attemptFailedInJoinAsUnionMaxSize(24):
	// an IN-union whose IN-source sizes multiply past 24 fails at execution
	// with "too many IN values". The core default stays Java's 0.
	po.config.AttemptFailedInJoinAsUnionMaxSize = 24
	if o == nil {
		return po
	}

	names := optStringSet(o, api.OptDisabledPlannerRules)
	if optBool(o, api.OptDisablePlannerRewriting, false) {
		// Java's disableRewritingRules(): fold RewritingRuleSet.OPTIONAL_RULES
		// into the same disabled set. FinalizeExpressionsRule is deliberately
		// NOT in that set — it is what stamps an expression FINAL, and
		// planning cannot proceed without it.
		//
		// The option is near-total in Java and partial in Go, and that is not a
		// divergence. Java's RewritingRuleSet has six rules, so disabling five
		// of them empties the phase; Go runs the default expression rules in
		// REWRITING as well, so the same five are five out of roughly forty.
		// Both engines disable BY NAME through the same isRuleEnabled filter and
		// the named set is identical, so the option means the same thing in
		// both: "turn off the optional rewrites". Go's extra REWRITING rules are
		// normalization rules Java also runs, just from its PlanningRuleSet
		// rather than its RewritingRuleSet — a phase-placement difference that
		// predates this option and is not something the option should paper over
		// by disabling rules Java leaves enabled.
		for _, n := range cascades.OptionalRewritingRuleNames() {
			names[n] = struct{}{}
		}
	}
	if len(names) > 0 {
		po.disabledRules = names
	}

	po.config.ShouldJoinRightDeep = optBool(o, api.OptPlanRightDeep, false)
	if o.IsSet(api.OptIndexFetchMethod) {
		// OptionsUtils.getIndexFetchMethod's mapping; an explicit nil keeps the
		// default.
		switch o.Get(api.OptIndexFetchMethod) {
		case api.IndexFetchUseRemoteFetch:
			po.config.IndexFetchMethod = indexfetch.UseRemoteFetch
		case api.IndexFetchUseRemoteFetchWithFallback:
			po.config.IndexFetchMethod = indexfetch.UseRemoteFetchWithFallback
		}
	}
	switch o.Get(api.OptVectorIndexEnginePreference) {
	case api.VectorIndexPreferHNSW:
		po.config.VectorIndexEnginePreference = "HNSW"
	case api.VectorIndexPreferGuardiann:
		po.config.VectorIndexEnginePreference = "GUARDIANN"
	}
	po.useCollectedStatistics = optBool(o, api.OptPlannerStatistics, false)
	po.maxTaskQueueSize = int(relexec.OptInt64(o, api.OptMaxTaskQueueSize, 0))
	po.maxTotalTaskCount = int(relexec.OptInt64(o, api.OptMaxTotalTaskCount, 0))
	po.maxNumMatchesPerRuleCall = int(relexec.OptInt64(o, api.OptMaxNumMatchesPerRuleCall, 0))
	return po
}

// cacheKeyPart renders the resolved planner options into a plan-cache key
// component. Java's QueryCacheKey carries the whole PlannerConfiguration for
// this reason: without it, changing a planner option on a connection would
// keep returning the plan built under the previous options — a wrong-plan bug,
// not merely a stale-cost one.
//
// The rendering MUST be injective over (ShouldJoinRightDeep, disabledRules-as-
// -a-set): two materially different option sets that render the same string
// would collide in the plan cache, silently serving one connection's plan to
// another built under different planner options. disabledRules names are
// user-controlled and NOT restricted to identifier characters — an unknown
// name is inert as a rule but still stored and keyed (see optStringSet) — so a
// plain delimiter between names is not safe: {"A", "B"} and {"A,B"} would both
// render ",A,B" under a comma join. Each name is therefore length-prefixed
// instead, the same scheme values.ProjectionOutputIdentityKey uses for the
// analogous problem: a leading decimal byte count followed by exactly that
// many bytes for the name means the boundary is never inferred from content,
// so no character (or sequence of characters) inside a name can be mistaken
// for a separator, whatever it is. Lengths are rendered via strconv.Itoa, a
// canonical decimal encoding, so no two byte counts render the same digits.
// The "rd" prefix stays distinguishable from the names because a names-only
// rendering always starts with a decimal digit (a length prefix), never the
// letter 'r'.
//
// The all-defaults case renders the empty string. planCacheScope still emits
// it, as a ZERO-LENGTH component ("0" + delimiter) — it must not be dropped.
// Omitting a component on emptiness would make the component COUNT depend on
// component CONTENT, which is the same boundary ambiguity the length prefixes
// exist to remove, one level up: a decoder could no longer tell a scope with
// an empty trailing component from one with fewer components. The cost of
// keeping it is two bytes on every plan-cache lookup.
func (p plannerOptions) cacheKeyPart() string {
	readable := p.config.ReadableIndexes
	// SingleReadVersion joins the early-return condition because it CHANGES THE
	// PLAN: it is what licenses the secondary-UNIQUE DISTINCT proof, so two
	// statements differing only in it plan differently and must not share a
	// cache entry. Leaving it out of the key is how an explicit transaction's
	// elided plan gets served to an auto-commit statement that may not have it.
	// PLANNER_STATISTICS belongs in BOTH halves of this function, and the early
	// return is the half that is easy to miss: with only a render arm below, a
	// flag-ON connection whose other options are default would render "" —
	// byte-identical to flag-off — and share its cache entry, serving a
	// statistics-planned plan to a connection that asked for none. That is this
	// function's own "wrong-plan bug, not merely a stale-cost one".
	if len(p.disabledRules) == 0 && !p.config.ShouldJoinRightDeep &&
		!p.config.SingleReadVersion && !p.useCollectedStatistics &&
		p.config.VectorIndexEnginePreference == "" &&
		p.config.IndexFetchMethod == indexfetch.ScanAndFetch &&
		!readable.IndexStatesEstablished() {
		return ""
	}
	names := make([]string, 0, len(p.disabledRules))
	for n := range p.disabledRules {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	if p.config.ShouldJoinRightDeep {
		b.WriteString("rd")
	}
	if p.useCollectedStatistics {
		b.WriteString("stat")
	}
	if p.config.SingleReadVersion {
		b.WriteString("srv")
	}
	switch p.config.VectorIndexEnginePreference {
	case "HNSW":
		b.WriteString("vh")
	case "GUARDIANN":
		b.WriteString("vg")
	}
	// Java's QueryCacheKey keys on the whole configuration, the fetch method
	// included: each index plan carries it.
	switch p.config.IndexFetchMethod {
	case indexfetch.UseRemoteFetch:
		b.WriteString("fr")
	case indexfetch.UseRemoteFetchWithFallback:
		b.WriteString("fw")
	}
	for _, n := range names {
		b.WriteString(strconv.Itoa(len(n)))
		b.WriteByte(':')
		b.WriteString(n)
	}
	// The readable-index allow-list, when one is present, is part of the key:
	// which indexes may back a plan decides the plan. Java carries the whole
	// PlannerConfiguration — readableIndexes included — in QueryCacheKey
	// (QueryCacheKey.java:127,142) for exactly this reason.
	//
	// The rendering has to stay injective against the disabled-rule names
	// above, which are user-controlled and length-prefixed for that reason.
	// A distinct 'i' prefix opens the section, and each index name is
	// length-prefixed by the same scheme, so no index name can be mistaken for
	// a rule name, a boundary, or the section marker.
	//
	// All THREE index-state views must key apart, not two: UNKNOWN and
	// asserted-all-readable can now produce different plans for the same SQL,
	// because only the latter licenses a metadata-property proof (RFC-210
	// §5.1.1). UNKNOWN emits no section at all — so a caller that never
	// consulted a store keys exactly as it did before this existed —
	// all-readable emits "ir", and restricted emits "i" followed by
	// length-prefixed names. The three are unambiguous because a restricted
	// section's first byte after 'i' is always a decimal digit (a length
	// prefix) and never the letter 'r'.
	switch {
	case readable.IsRestricted():
		b.WriteString("i")
		for _, n := range readable.SortedNames() {
			b.WriteString(strconv.Itoa(len(n)))
			b.WriteByte(':')
			b.WriteString(n)
		}
	case readable.IndexStatesEstablished():
		b.WriteString("ir")
	}
	return b.String()
}

// newCascadesPlanner builds the Cascades planner for a user query. It is the
// ONLY planner-construction site in the embedded engine, so the planner
// options cannot be honored on one query path and silently dropped on
// another: the rule set, the disabled-rule filter and the PlannerConfiguration
// all come from the same plannerOptions value.
//
// planningRules are the phase-PLANNING expression rules the callsite needs
// (BatchA for SELECT, BatchA + DML wrappers for DML).
//
// Java's SQL layer sets no planner budget, so planning is bounded only by the
// caller's context unless the connection configures one.
func newCascadesPlanner(
	md *recordlayer.RecordMetaData,
	popts plannerOptions,
	planningRules []cascades.ExpressionRule,
	stats properties.StatisticsProvider,
) *cascades.Planner {
	rules := cascades.DefaultExpressionRules()
	rules = append(rules, cascades.RewritingRules()...)
	planCtx := buildCascadesPlanContext(md, popts.config)
	planner := cascades.NewPlanner(rules, planCtx).
		WithImplementationRules(cascades.DefaultImplementationRules()).
		WithPlanningExpressionRules(planningRules).
		WithStatistics(stats).
		WithMaxTasks(popts.maxTotalTaskCount)
	planner.MaxTaskQueueSize = popts.maxTaskQueueSize
	planner.MaxNumMatchesPerRuleCall = popts.maxNumMatchesPerRuleCall
	planner.DisabledRules = popts.disabledRules
	planner.WithTrace(popts.trace)
	return planner
}

// optBool reads an option as a bool, returning fallback when the option is
// absent or of an unexpected type. Companion to optInt64.
func optBool(opts *api.Options, name api.OptionName, fallback bool) bool {
	if v, ok := opts.Get(name).(bool); ok {
		return v
	}
	return fallback
}

// optStringSet reads a collection-typed option into a set. Java's
// DISABLED_PLANNER_RULES contract is CollectionContract<String>; Go stores it
// as []string, which is the only slice-typed option value the api package
// produces (see api.defaultOptionValues). Any other dynamic type is a caller
// bug, and it is handled the same way optBool handles a non-bool: fall back to
// the default rather than guess. There is no properties/DSN decoder in the
// repo today that could hand us a []any, so no speculative arm exists for one;
// if one is added it must set the declared type, not a lookalike.
//
// Two classes of entry are dropped, both inert by construction:
//
//   - blank names, which can never match a rule; and
//   - names containing planCacheScopeDelim. A Go rule's simple type name is a
//     Go identifier and can hold no control character, so such a name never
//     matches a rule either, and dropping it therefore cannot change how any
//     query plans.
//
// The second drop is NOT what keeps the plan-cache scope injective, and must
// not be relied on for that. It once was, and that was the wrong place for the
// property: a filter has to be proved complete against every component that
// ever reaches the scope, and the readable-index component defeated it — index
// names are quotable SQL identifiers, arrive from the STORE rather than from
// options, and never pass through here. planCacheScope now length-prefixes each
// component, which is unambiguous for arbitrary bytes and cannot be defeated by
// a cleverer name. This drop remains only because a delimiter-bearing rule name
// is meaningless to begin with.
func optStringSet(opts *api.Options, name api.OptionName) map[string]struct{} {
	out := map[string]struct{}{}
	names, ok := opts.Get(name).([]string)
	if !ok {
		return out
	}
	for _, s := range names {
		if s = strings.TrimSpace(s); s == "" || strings.Contains(s, planCacheScopeDelim) {
			continue
		}
		out[s] = struct{}{}
	}
	return out
}
