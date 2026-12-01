// Package lower walks the clauses of a SELECT block that the binder reads off
// its AST. It owns which walk each clause is made with and the order of the
// guards before it; the planner supplies the walker and what each path does
// (the scope a clause resolves in, the planning of a subquery, the error a
// failure becomes), so a clause means what it meant when the planner walked it.
// It imports no parser, as the binder does (archdeps R11).
package lower
