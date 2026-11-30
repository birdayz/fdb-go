// Package planner is the embedded engine's SQL planner: it turns a parsed SQL
// statement into an executable plan. It builds the logical plan (the plan
// visitor, the SELECT/DML logical builders and qualification), plans it through
// the Cascades planner into a physical plan, caches plans (the per-connection
// PlanCache and the engine-wide RelationalPlanCache), and serves the metadata
// statements the engine answers off the catalog (INFORMATION_SCHEMA, SHOW).
//
// The planner never imports the embedded engine: the connection state it reads
// and the work it delegates (schema metadata, transactions, the record store)
// reach it through Hooks, which the embedded engine builds per connection.
// archdeps rule R9 enforces the direction. It plans into relexec.CascadesPlan,
// which the statement executor (internal/relational/executor) runs.
package planner
