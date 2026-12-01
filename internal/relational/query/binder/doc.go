// Package binder reads the clauses of one SELECT block off its AST: the FROM
// sources and joins in the planner's order, GROUP BY, HAVING and QUALIFY. It is
// purely syntactic. It binds clause slots, not names: resolution stays in
// query/expr and query/semantic. It imports the AST only, never the parser,
// ANTLR or the planner (archdeps R11).
package binder
