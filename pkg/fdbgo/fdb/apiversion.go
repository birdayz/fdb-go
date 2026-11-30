package fdb

import (
	"sync/atomic"

	"fdb.dev/internal/fdbgo/client"
)

// apiVersion is set-once, matching the Apple binding's global-init model
// (fdb_select_api_version_impl). Once set, it can never be changed or unset.
// This is intentional — FDB's API versioning is a process-wide guarantee.
var apiVersion atomic.Int32

// MustAPIVersion is a convenience function equivalent to APIVersion that
// panics on error. Matches Apple's fdb.MustAPIVersion.
func MustAPIVersion(version int) {
	if err := APIVersion(version); err != nil {
		panic(err)
	}
}

// APIVersion must be called before any other fdb function. It selects the
// FDB API version to use: client.MinAPIVersion through client.MaxAPIVersion
// (510-730). Re-selecting the same version is a no-op; any other version once
// one is selected fails with api_version_already_set (2201), and an
// unsupported version with api_version_not_supported (2203).
func APIVersion(version int) error {
	return selectAPIVersion(&apiVersion, version)
}

// selectAPIVersion is APIVersion over explicit state. The already-set check
// precedes the range check, as in the Apple binding's APIVersion.
func selectAPIVersion(cur *atomic.Int32, version int) error {
	if v := cur.Load(); v != 0 {
		if int(v) == version {
			return nil
		}
		return Error{Code: 2201} // api_version_already_set
	}
	if version < client.MinAPIVersion || version > client.MaxAPIVersion {
		return Error{Code: 2203} // api_version_not_supported
	}
	if !cur.CompareAndSwap(0, int32(version)) && int(cur.Load()) != version {
		return Error{Code: 2201}
	}
	return nil
}

// GetAPIVersion returns the API version that has been selected, or 0 if
// none has been selected.
func GetAPIVersion() (int, error) {
	v := apiVersion.Load()
	if v == 0 {
		return 0, Error{Code: 2200} // api_version_unset
	}
	return int(v), nil
}

// IsAPIVersionSelected reports whether an API version has been selected.
// Mirrors the Apple binding's fdb.IsAPIVersionSelected so callers can branch
// on it without catching the api_version_unset error.
func IsAPIVersionSelected() bool {
	return apiVersion.Load() != 0
}

// MustGetAPIVersion returns the selected API version, panicking if none has
// been selected. Mirrors the Apple binding's fdb.MustGetAPIVersion.
func MustGetAPIVersion() int {
	v, err := GetAPIVersion()
	if err != nil {
		panic(err)
	}
	return v
}

// txDefaults snapshots only the facade-owned fields below, not native conflict-reporting defaults.
// OnError replays non-persistent fields without overwriting successfully applied persistent options.
type txDefaults struct {
	timeout        int64 // milliseconds, 0 = disabled
	retryLimit     int64 // -1 = unlimited, 0 = no retries
	hasRetryLimit  bool
	maxRetryDelay  int64 // milliseconds, 0 = use default
	sizeLimit      int64 // bytes, 0 = disabled
	readSystemKeys bool  // allow reading \xff system keys
	// snapshotRywDisableNet is the NET (disables - enables) of the DB-level snapshot-RYW option.
	// libfdb_c's DatabaseContext keeps a cumulative SIGNED counter (int snapshotRywEnabled,
	// DatabaseContext.h:681; ++/-- at NativeAPI.actor.cpp:2156/2160 and
	// ReadYourWrites.actor.cpp:2591/2596) that each new tx is seeded from
	// (ReadYourWrites.actor.cpp:2082) and which is tested as `<= 0` (:402). The threshold is
	// signed and the counter may legitimately go NEGATIVE, so neither a bool nor a
	// clamp-at-zero can model it: SetSnapshotRywEnable();SetSnapshotRywDisable() must net to 0
	// (still enabled). applyTxDefaults replays this net onto the tx's own disable counter.
	snapshotRywDisableNet int
	bypassUnreadable      bool // DB default bypasses accessed_unreadable on each new tx (set-once flag)
	causalReadRisky       bool // DB default sets the GRV causal-read-risky flag on each new tx (set-once flag)
}
