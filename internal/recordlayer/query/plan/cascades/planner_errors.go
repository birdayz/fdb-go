// Portions derived from FoundationDB Record Layer (CascadesRuleCall.java,
// CascadesPlanner.java, RecordQueryPlanComplexityException.java,
// ImplementFilterRule.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"fmt"
)

// ErrPlannerAlreadyUsed signals that PlanWithContext was called more than once
// on the same Planner. A Planner owns one planning attempt; callers must
// construct a fresh Planner to retry after either success or failure.
var ErrPlannerAlreadyUsed = plannerErr("planner: PlanWithContext may be called only once; construct a new Planner for each planning attempt")

// ErrPlannerNilContext signals a programmer error at the planning API
// boundary. Callers that intentionally have no deadline should pass
// context.Background rather than nil.
var ErrPlannerNilContext = plannerErr("planner: nil context; use context.Background when no cancellation is required")

// plannerContextErr preserves the standard context classification and, for
// WithCancelCause callers, the underlying cause. Go permits multiple wrapped
// errors, so errors.Is matches both context.Canceled/DeadlineExceeded and the
// custom cause.
func plannerContextErr(ctx context.Context) error {
	if ctx == nil {
		return ErrPlannerNilContext
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if cause == nil || cause == err {
		return err
	}
	return fmt.Errorf("%w: %w", err, cause)
}

// ErrPlannerCapHit signals that PlanWithContext exited via the MaxTasks
// cap rather than convergence. Callers should treat this as a
// non-termination indicator and report.
var ErrPlannerCapHit = plannerErr("planner: MaxTasks cap hit before convergence")

// ErrPlannerQueueCapHit mirrors Java's "Maximum task queue size was exceeded"
// RecordQueryPlanComplexityException (CascadesPlanner.isTaskQueueSizeExceeded).
var ErrPlannerQueueCapHit = plannerErr("planner: MaxTaskQueueSize cap hit — task queue exceeded the configured bound")

// ErrPlannerRoundCapHit signals a Reference still inserting new exploratory
// members after the round cap — a rule-cycle divergence the memo dedup should
// have collapsed (RFC-180 I2). A planner bug indicator, never load.
var ErrPlannerRoundCapHit = plannerErr("planner: exploration round cap hit — a Reference kept producing new members after 100 rounds (rule-cycle divergence)")

// RewritingCrossingError is Java's Verify(finalMembers.size() == 1) in
// Reference.advancePlannerStage: a group reached the next planner stage with
// other than exactly one final member, so REWRITING did not prune it to its
// winner. A planner defect, never a property of the query.
type RewritingCrossingError struct {
	Finals int
	// Members names the group's exploratory members, for diagnosis.
	Members []string
}

func (e *RewritingCrossingError) Error() string {
	return fmt.Sprintf("planner: a group crossed into the next planner stage with %d final members, want exactly 1 (exploratory members: %v)",
		e.Finals, e.Members)
}

// ErrPlannerRuleMatchCapHit mirrors Java's "Maximum number of matches per rule
// call has been exceeded" (CascadesPlanner.isMaxNumMatchesPerRuleCallExceeded).
var ErrPlannerRuleMatchCapHit = plannerErr("planner: MaxNumMatchesPerRuleCall cap hit — one rule invocation produced more matches than the configured bound")

// plannerErr is a string-error type local to the planner.
type plannerErr string

// Error returns the message.
func (e plannerErr) Error() string { return string(e) }

// PlannerBudgetExceededError reports WHICH planning budget was exhausted and
// how far the run got before it tripped. Java attaches the same pair to its
// RecordQueryPlanComplexityException via addLogInfo (MAX_TASK_COUNT/TASK_COUNT
// and the queue and rule-match equivalents), and the SQL layer propagates them
// as error context; without the numbers a user cannot tell a near-miss from a
// query that is orders of magnitude past the bound. The rule-match budget is the
// exception: like Java, it reports bound+1, that it tripped but not by how much.
//
// Error and Unwrap both delegate to the cap sentinel, so every existing
// errors.Is check and every message assertion keeps working unchanged — this
// type only adds the numbers.
type PlannerBudgetExceededError struct {
	// Budget names the configured bound, matching the Planner field.
	Budget string
	// Limit is the configured bound.
	Limit int
	// Observed is the value that exceeded it; for MaxNumMatchesPerRuleCall it is
	// the bound+1 Java reports, since Java stops at the first binding past it.
	Observed int

	sentinel plannerErr
}

// Error returns the cap sentinel's message.
func (e *PlannerBudgetExceededError) Error() string { return e.sentinel.Error() }

// Unwrap returns the cap sentinel so errors.Is identifies which cap tripped.
func (e *PlannerBudgetExceededError) Unwrap() error { return e.sentinel }

// newTaskCapError reports the MaxTasks budget.
func newTaskCapError(limit, observed int) *PlannerBudgetExceededError {
	return &PlannerBudgetExceededError{
		Budget: "MaxTasks", Limit: limit, Observed: observed, sentinel: ErrPlannerCapHit,
	}
}

func (*PlannerBudgetExceededError) JavaRecordCoreException() {}

// newQueueCapError reports the MaxTaskQueueSize budget.
func newQueueCapError(limit, observed int) *PlannerBudgetExceededError {
	return &PlannerBudgetExceededError{
		Budget: "MaxTaskQueueSize", Limit: limit, Observed: observed, sentinel: ErrPlannerQueueCapHit,
	}
}

// newRuleMatchCapError reports the MaxNumMatchesPerRuleCall budget. Java
// throws at the first binding past the bound, so it observes bound+1.
func newRuleMatchCapError(limit int) *PlannerBudgetExceededError {
	return &PlannerBudgetExceededError{
		Budget: "MaxNumMatchesPerRuleCall", Limit: limit, Observed: limit + 1, sentinel: ErrPlannerRuleMatchCapHit,
	}
}
