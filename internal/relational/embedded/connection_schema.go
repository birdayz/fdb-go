// Portions derived from FoundationDB Record Layer (
// EmbeddedRelationalConnection.java, RecordLayerSchema.java,
// ExceptionUtil.java, ExecuteProperties.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"errors"

	"fdb.dev/internal/relational/catalog"
	"fdb.dev/internal/relational/keyspace"
	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/session"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// cachedLoadSchema returns the api.Schema for (dbPath, schemaName).
//
// AUTO-COMMIT: the session-level cache memoises the lookup for the session's
// lifetime, and a miss reads through the caller's txn — unchanged; there is no
// transaction to bind to and no serializable promise to keep.
//
// EXPLICIT TRANSACTION (RFC-198 Decision 8b): resolution binds to the
// transaction. The TRANSACTION-scoped cache on the embeddedTx is consulted —
// never the session cache, whose entries were populated at other read
// versions and would serve a plan-at-snapshot-A / rows-at-snapshot-B skew
// with no read and no conflict range. A miss reads the catalog INSIDE the
// active transaction, pinning the schema to the transaction's snapshot and
// adding the read conflict range that makes a concurrent DDL conflict this
// transaction loudly (40001) instead of letting it return wrong rows
// silently. This is Java's shape (BackingRecordStore builds on
// conn.getTransaction(); RecordLayerSchema caches per transaction). The
// in-transaction read result is deliberately NOT copied into the session
// cache: it describes one transaction's snapshot, not the session's present.
func (c *EmbeddedConnection) cachedLoadSchema(ctx context.Context, txn api.Transaction, dbPath, schemaName string) (api.Schema, error) {
	key := session.SchemaCacheKey(dbPath, schemaName)
	if tx := c.activeTx; tx != nil {
		if s, ok := tx.schemaCache[key]; ok {
			return s, nil
		}
		var s api.Schema
		_, err := c.runInTx(ctx, func(rctx *recordlayer.FDBRecordContext) (any, error) {
			readTxn := catalog.NewFDBTransaction(rctx)
			var loadErr error
			s, loadErr = c.loadSchemaOfDatabase(readTxn, dbPath, schemaName)
			return nil, loadErr
		})
		if err != nil {
			return nil, err
		}
		if tx.schemaCache == nil {
			tx.schemaCache = make(map[string]api.Schema)
		}
		tx.schemaCache[key] = s
		return s, nil
	}
	if s, ok := c.sess.SchemaCache[key]; ok {
		return s, nil
	}
	if w, ok := c.schemaWitnesses[key]; ok {
		// The statement opens its own schema's store next; that open's first
		// reads ride along with the witness reads. (Other schemas resolved
		// here, system-table loads, open no store.)
		wait := func() {}
		if dbPath == c.sess.DBPath && schemaName == c.sess.Schema {
			wait = c.prefetchSchemaStore(txn, dbPath, schemaName)
		}
		same, err := c.sess.Catalog.SchemaUnchanged(txn, w.witness)
		wait()
		if err != nil {
			return nil, err
		}
		if same {
			c.sess.SchemaCache[key] = w.schema
			return w.schema, nil
		}
		delete(c.schemaWitnesses, key)
	}
	s, w, err := c.loadSchemaOfDatabaseWitnessed(txn, dbPath, schemaName)
	if err != nil {
		return nil, err
	}
	c.sess.SchemaCache[key] = s
	if c.schemaWitnesses == nil {
		c.schemaWitnesses = make(map[string]witnessedSchema)
	}
	c.schemaWitnesses[key] = witnessedSchema{schema: s, witness: w}
	return s, nil
}

// prefetchSchemaStore starts the first reads of opening the schema's store
// (recordlayer.PrefetchStoreState) when its subspace is already resolved.
func (c *EmbeddedConnection) prefetchSchemaStore(txn api.Transaction, dbPath, schemaName string) (wait func()) {
	rctx, ok := txn.Unwrap().(*recordlayer.FDBRecordContext)
	if !ok || c.sess.Keyspace == nil {
		return func() {}
	}
	ss, ok := c.sess.Keyspace.ResolvedSchemaSubspace(dbPath, schemaName)
	if !ok {
		return func() {}
	}
	return recordlayer.PrefetchStoreState(rctx, ss)
}

// witnessedSchema is a loaded schema and the catalog bytes it was built from.
type witnessedSchema struct {
	schema  api.Schema
	witness *catalog.SchemaWitness
}

// loadSchemaOfDatabaseWitnessed is loadSchemaOfDatabase with the witness of
// its result.
func (c *EmbeddedConnection) loadSchemaOfDatabaseWitnessed(txn api.Transaction, dbPath, schemaName string) (api.Schema, *catalog.SchemaWitness, error) {
	var w *catalog.SchemaWitness
	s, err := c.loadSchemaWith(txn, dbPath, schemaName, func() (api.Schema, error) {
		var s api.Schema
		var err error
		s, w, err = c.sess.Catalog.LoadSchemaWitnessed(txn, dbPath, schemaName)
		return s, err
	})
	return s, w, err
}

// loadSchemaOfDatabase is the catalog's LoadSchema, with Java's report of a
// missing database: Java's connect loads the connection's schema as given and,
// when it is missing and so is the database, refuses the connection with
// UNDEFINED_DATABASE "Database <path> does not exist"
// (RecordLayerStorageCluster.loadDatabase, EmbeddedRelationalDriver.connect).
// Go connects before the first statement reads the catalog (a connection may
// create its own database), so the same answer is given here.
func (c *EmbeddedConnection) loadSchemaOfDatabase(txn api.Transaction, dbPath, schemaName string) (api.Schema, error) {
	return c.loadSchemaWith(txn, dbPath, schemaName, func() (api.Schema, error) {
		return c.sess.Catalog.LoadSchema(txn, dbPath, schemaName)
	})
}

// loadSchemaWith is loadSchemaOfDatabase over the catalog read load.
func (c *EmbeddedConnection) loadSchemaWith(txn api.Transaction, dbPath, schemaName string, load func() (api.Schema, error)) (api.Schema, error) {
	s, err := load()
	var ae *api.Error
	if errors.As(err, &ae) && ae.Code == api.ErrCodeUndefinedSchema {
		if ok, dbErr := c.sess.Catalog.DoesDatabaseExist(txn, dbPath); dbErr == nil && !ok {
			return nil, api.NewErrorf(api.ErrCodeUndefinedDatabase, "Database <%s> does not exist", dbPath)
		}
	}
	if err != nil {
		return nil, err
	}
	// Past the catalog checks Java's connect resolves the database's keyspace
	// path (RecordLayerStorageCluster.loadDatabase → toDatabasePath): a
	// database outside the registered domains is INVALID_PATH.
	if c.sess != nil && c.sess.Keyspace != nil {
		if _, err := c.sess.Keyspace.ToDatabasePath(dbPath); err != nil {
			return nil, err
		}
	} else if _, err := keyspace.ToDatabasePath(dbPath); err != nil {
		return nil, err
	}
	return s, nil
}

func (c *EmbeddedConnection) invalidateSchemaCache(dbPath, schemaName string) {
	c.sess.InvalidateSchema(dbPath, schemaName)
	delete(c.schemaWitnesses, session.SchemaCacheKey(dbPath, schemaName))
	// A DDL issued while an explicit transaction is open (runDDL auto-commits
	// even inside BeginTx — Decision 8f) must also drop the transaction-scoped
	// binding, or the rest of the transaction keeps planning against metadata
	// its own DDL just replaced. Same one-lifecycle rule as the terminal flag,
	// applied to an invalidation that originates outside the transaction's
	// end.
	if c.activeTx != nil {
		delete(c.activeTx.schemaCache, session.SchemaCacheKey(dbPath, schemaName))
		// And the transaction's OPEN STORES with it (RFC-198 Decision 10):
		// a cached store was built with SetMetaDataProvider(cachedMetaData())
		// and holds that metadata for its lifetime, so leaving it in place
		// would let the rest of the transaction execute against metadata this
		// very DDL replaced — the collision Decision 10's cache creates and
		// this invalidation is the resolution to.
		//
		// ALL of them, not just the invalidated schema's: over-invalidating
		// costs one store header read, under-invalidating ships stale
		// metadata, and mapping (dbPath, schemaName) back to a store subspace
		// needs a keyspace lookup that can itself fail — a failure path whose
		// only safe handling is to drop everything anyway.
		c.activeTx.stores = nil
	}
}

// SetPlanCache installs the plan cache this connection plans through: the
// engine-wide cache its driver shares across connections (Java's
// RelationalPlanCache, one per engine).
func (c *EmbeddedConnection) SetPlanCache(cache *RelationalPlanCache) {
	if cache == nil {
		c.planCache = nil
		return
	}
	c.planCache = cache
}

// SharedPlanCache is the engine-wide plan cache this connection plans
// through, or nil when it plans through a cache of its own.
func (c *EmbeddedConnection) SharedPlanCache() *RelationalPlanCache {
	shared, _ := c.planCache.(*RelationalPlanCache)
	return shared
}

// invalidatePlanCache clears all cached query plans. Called after any
// DDL statement that may change table/index metadata. With an engine-wide
// cache this drops every connection's plans: a DDL is rare, and the shared
// key relies on the metadata version only for changes made elsewhere.
func (c *EmbeddedConnection) invalidatePlanCache() {
	if c.planCache != nil {
		c.planCache.Invalidate()
	}
}

// cachedMetaData returns the RecordMetaData for the connection's
// current (DBPath, Schema) if the session schema cache already
// holds it, or nil otherwise. Read-only and synchronous — no
// transaction, no IO. Used by ExplainFn paths that opportunistically
// upgrade text-only logical plans to predicate-tree form when
// metadata is cheap; cold-cache lookups produce nil rather than
// blocking on a catalog fetch, so Explain stays fast and side-
// effect-free.
//
// Returns nil when: cache miss, schema template isn't a
// RecordLayerSchemaTemplate, or the underlying RecordMetaData is
// itself nil. Callers fall back to the text builder on nil.
func (c *EmbeddedConnection) cachedMetaData() *recordlayer.RecordMetaData {
	tmpl := c.cachedSchemaTemplate()
	if tmpl == nil {
		return nil
	}
	if c.activeTx != nil {
		return c.activeTx.withTempFunctions(tmpl.Underlying())
	}
	return tmpl.Underlying()
}

// cachedSchemaTemplate returns the schema template of the connection's current
// (DBPath, Schema) from the cache cachedMetaData reads, under the same rules,
// or nil. Its name is the qualifier a table name may carry (Java's
// SemanticAnalyzer compares a table's qualifier with its metadata catalog's
// name, the template's).
func (c *EmbeddedConnection) cachedSchemaTemplate() *metadata.RecordLayerSchemaTemplate {
	if c.sess == nil {
		return nil
	}
	key := session.SchemaCacheKey(c.sess.DBPath, c.sess.Schema)
	var schema api.Schema
	var ok bool
	if c.activeTx != nil {
		// While an explicit transaction is open, metadata comes from the
		// TRANSACTION-scoped binding only (RFC-198 Decision 8b) — a
		// session-cache entry here was read at some other transaction's
		// read version and serving it would split plan and data across
		// snapshots. A nil return sends the caller through ensureMetaData,
		// which populates the binding inside the transaction.
		schema, ok = c.activeTx.schemaCache[key]
	} else {
		schema, ok = c.sess.SchemaCache[key]
	}
	if !ok || schema == nil {
		return nil
	}
	tmpl, ok := schema.SchemaTemplate().(*metadata.RecordLayerSchemaTemplate)
	if !ok || tmpl.Underlying() == nil {
		return nil
	}
	return tmpl
}

// ensureMetaData loads the schema into the cache if not already present,
// so that cachedMetaData returns non-nil. Runs a read-only FDB transaction
// to fetch the catalog entry. Called by the Cascades generator before
// planning so the planner has access to table/index metadata.
func (c *EmbeddedConnection) ensureMetaData(ctx context.Context) error {
	if c.sess == nil || c.sess.Schema == "" {
		return nil
	}
	if c.cachedMetaData() != nil {
		return nil
	}
	// runInTx, not DB.Run: with an explicit transaction open the catalog read
	// must join it (RFC-198 Decision 8b — this is enumeration site (c)); in
	// auto-commit it joins the statement's shared transaction when one is
	// armed (statement_read.go), else a fresh one.
	_, err := c.runInTx(ctx, func(rctx *recordlayer.FDBRecordContext) (any, error) {
		txn := catalog.NewFDBTransaction(rctx)
		_, loadErr := c.cachedLoadSchema(ctx, txn, c.sess.DBPath, c.sess.Schema)
		return nil, loadErr
	})
	return err
}
