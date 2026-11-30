// Portions derived from FoundationDB Record Layer (RangeSet.java, KeyRange.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fdb.dev/internal/recordlayer/rlcollections"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
)

var (
	rangeSetFirstKey = rlcollections.RangeSetFirstKey
	rangeSetFinalKey = rlcollections.RangeSetFinalKey
)

type (
	// RangeSet tracks ranges of completed work in an FDB subspace.
	// See rlcollections.RangeSet.
	RangeSet = rlcollections.RangeSet
	// RangeSetRange represents a gap (missing range) as [Begin, End).
	// See rlcollections.RangeSetRange.
	RangeSetRange = rlcollections.RangeSetRange
	// RangeSetEmptyKeyError is returned when a RangeSet operation receives an empty key.
	RangeSetEmptyKeyError = rlcollections.RangeSetEmptyKeyError
	// RangeSetKeyTooLargeError is returned when a key is >= \xff.
	RangeSetKeyTooLargeError = rlcollections.RangeSetKeyTooLargeError
	// RangeSetInvertedRangeError is returned when begin > end in a range operation.
	RangeSetInvertedRangeError = rlcollections.RangeSetInvertedRangeError
)

// NewRangeSet creates a RangeSet that stores data in the given subspace.
func NewRangeSet(ss subspace.Subspace) *RangeSet {
	return rlcollections.NewRangeSet(ss)
}
