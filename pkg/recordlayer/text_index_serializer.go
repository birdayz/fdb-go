// Portions derived from FoundationDB Record Layer (
// TextIndexBunchedSerializer.java, bunchedSerializer.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import "fdb.dev/internal/recordlayer/rlcollections"

type (
	bunchedSerializer[K any, V any] = rlcollections.BunchedSerializer[K, V]
	// BunchedEntry is a key-value pair in a BunchedMap.
	BunchedEntry[K any, V any] = rlcollections.BunchedEntry[K, V]
	// TextIndexBunchedSerializer serializes Tuple keys and position lists ([]int) for TEXT indexes.
	// See rlcollections.TextIndexBunchedSerializer.
	TextIndexBunchedSerializer = rlcollections.TextIndexBunchedSerializer
	// BunchedSerializationError is returned when bunched map serialization/deserialization fails.
	BunchedSerializationError = rlcollections.BunchedSerializationError
	// BunchedMapException is the error type for BunchedMap operations.
	BunchedMapException = rlcollections.BunchedMapException
)

// TextIndexBunchedSerializerInstance returns the singleton serializer.
func TextIndexBunchedSerializerInstance() *TextIndexBunchedSerializer {
	return rlcollections.TextIndexBunchedSerializerInstance()
}
