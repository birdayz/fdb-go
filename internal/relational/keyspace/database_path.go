package keyspace

import (
	"regexp"
	"strings"

	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
)

// DatabasePathOf is a DDL statement's database path as Java reads it: the
// path's uid normalized as an identifier (DdlVisitor's visitUid(ctx.path()
// .uid()), IdentifierVisitor.visitUid: normalizeString of the uid's text), so
// an unquoted path folds to upper case whole and a quoted one is kept as
// written (measured against the JVM: `create database /test/x` stores
// /TEST/X; conformance "the DSN's schema option reaches the schema Java's
// does"). Go stored the path verbatim, a database row Java cannot reach.
//
// Every statement that takes a path reads it this way in Java: CREATE/DROP
// DATABASE, CREATE/DROP SCHEMA, SHOW DATABASES WITH PREFIX
// (MetadataPlanVisitor.visitShowDatabasesStatement, whose prefix Java then
// ignores), DESCRIBE SCHEMA and COPY. The first five go through here; DESCRIBE
// SCHEMA (0A000 in Go, RFC-257 WS-E) and COPY (no Go route, WS-K) must when
// they are ported.
func DatabasePathOf(text string) string {
	return functions.NormalizeIdentifier(text)
}

// databaseURIPattern is SemanticAnalyzer.validateDatabaseUri's pattern
// (Java's \w is ASCII [A-Za-z0-9_]).
var databaseURIPattern = regexp.MustCompile(`^/[A-Za-z0-9_][-a-zA-Z0-9_/]*[A-Za-z0-9_]$`)

// ValidateDatabasePath is SemanticAnalyzer.validateDatabaseUri, which Java's
// DDL runs on every database path it parses (CREATE/DROP DATABASE, SHOW
// DATABASES WITH PREFIX, a schema identifier with a path). Whether the path
// names a database of a registered domain is decided later, where Java
// resolves it (keyspace.ToDatabasePath).
func ValidateDatabasePath(p string) error {
	if !databaseURIPattern.MatchString(p) {
		return api.NewErrorf(api.ErrCodeInvalidPath, "invalid database path '%s'", p)
	}
	return nil
}

// ScopePrefixOrEmpty normalizes a session database path into a scope prefix,
// returning "" for any path that cannot scope anything.
//
// Both "" (no database) and "/" (the bare root) reduce to no scope. "/" is not
// a database — validateDatabasePath rejects it — and it is the same fail-open
// hazard as "" wearing a different spelling: the trailing-slash trim reduces it
// to "" and every database path on the cluster starts with "/". Callers treat
// the empty return as "cannot scope, fail closed".
func ScopePrefixOrEmpty(p string) string {
	if strings.TrimSuffix(p, "/") == "" {
		return ""
	}
	return p
}

// DatabaseInPrefix reports whether dbID lies at or under prefix, compared at
// path-segment granularity so /tenant-a does not match /tenant-abc.
//
// A prefix that names no scope matches NOTHING. Without that arm the
// trailing-slash trim would leave "/", and every database path starts with "/"
// — so an absent session database would widen the scope to the whole cluster
// instead of narrowing it. That applies equally to "" and to the bare root "/",
// which trims to the same thing; both are rejected here.
//
// This guard is the ENFORCEMENT point, not a backstop. checkDDLDatabaseScope
// relies on it directly and performs no unscopable-path check of its own — a
// duplicate check there was byte-for-byte indistinguishable in behaviour, so
// there was no way to test it and it was removed rather than left as an
// unverifiable claim. The two read paths (listSessionSchemas and
// execShowStatement) do check first, because they turn an unscopable path into
// an explicit error instead of a silently empty result.
func DatabaseInPrefix(dbID, prefix string) bool {
	if ScopePrefixOrEmpty(prefix) == "" {
		return false
	}
	return dbID == prefix || strings.HasPrefix(dbID, strings.TrimSuffix(prefix, "/")+"/")
}
