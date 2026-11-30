// Package relexec is the relational statement executor: it runs a planned
// Cascades statement (SELECT or DML) for the embedded engine, paging it across
// transactions with an engine-private continuation, building its result set,
// translating execution errors to SQLSTATEs and reporting per-statement
// execution stats.
//
// The directory is internal/relational/executor, but the package is named
// relexec so it does not collide with internal/recordlayer/query/executor
// (the record-layer plan evaluator it drives), which its files import by that
// name.
//
// The executor never imports the embedded engine: the connection state it reads
// and the work it delegates (transactions, the record store, the panic
// boundary) reach it through Hooks, which the embedded engine builds per
// connection. archdeps rule R8 enforces the direction.
package relexec
