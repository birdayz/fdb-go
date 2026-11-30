package fdb

import "fdb.dev/internal/fdbgo/client"

// LatencyStats is a point-in-time summary of one latency distribution in seconds.
type LatencyStats struct {
	Count  int64
	Sum    float64
	Mean   float64
	Median float64
	P90    float64
	P99    float64
	Min    float64
	Max    float64
}

// MetricsSnapshot is a point-in-time copy of the database's operational
// counters and latency distributions.
type MetricsSnapshot struct {
	TransactionsCommitStarted   int64
	TransactionsCommitCompleted int64

	TransactionsNotCommitted        int64
	TransactionsMaybeCommitted      int64
	TransactionsResourceConstrained int64
	TransactionsProcessBehind       int64
	TransactionsThrottled           int64
	TransactionsTooOld              int64
	TransactionsFutureVersions      int64

	TransactionReadVersionsCompleted          int64
	TransactionBatchReadVersionsCompleted     int64
	TransactionDefaultReadVersionsCompleted   int64
	TransactionImmediateReadVersionsCompleted int64
	GRVCacheHits                              int64
	GRVInBandMaybeDelivered                   int64

	TransactionRetries int64

	TransactionGetRangeRequests int64

	RecoveredPanics               int64
	RecoveredPanicsConsecutiveMax int64

	ClientConnectionFailures int64
	CoordinatorChanges       int64

	ReadLatency        LatencyStats
	CommitLatency      LatencyStats
	GRVLatency         LatencyStats
	TransactionLatency LatencyStats
}

func fromClientLatencyStats(s client.LatencyStats) LatencyStats {
	return LatencyStats{
		Count:  s.Count,
		Sum:    s.Sum,
		Mean:   s.Mean,
		Median: s.Median,
		P90:    s.P90,
		P99:    s.P99,
		Min:    s.Min,
		Max:    s.Max,
	}
}

func fromClientMetricsSnapshot(s client.ClientMetricsSnapshot) MetricsSnapshot {
	return MetricsSnapshot{
		TransactionsCommitStarted:                 s.TransactionsCommitStarted,
		TransactionsCommitCompleted:               s.TransactionsCommitCompleted,
		TransactionsNotCommitted:                  s.TransactionsNotCommitted,
		TransactionsMaybeCommitted:                s.TransactionsMaybeCommitted,
		TransactionsResourceConstrained:           s.TransactionsResourceConstrained,
		TransactionsProcessBehind:                 s.TransactionsProcessBehind,
		TransactionsThrottled:                     s.TransactionsThrottled,
		TransactionsTooOld:                        s.TransactionsTooOld,
		TransactionsFutureVersions:                s.TransactionsFutureVersions,
		TransactionReadVersionsCompleted:          s.TransactionReadVersionsCompleted,
		TransactionBatchReadVersionsCompleted:     s.TransactionBatchReadVersionsCompleted,
		TransactionDefaultReadVersionsCompleted:   s.TransactionDefaultReadVersionsCompleted,
		TransactionImmediateReadVersionsCompleted: s.TransactionImmediateReadVersionsCompleted,
		GRVCacheHits:                              s.GRVCacheHits,
		GRVInBandMaybeDelivered:                   s.GRVInBandMaybeDelivered,
		TransactionRetries:                        s.TransactionRetries,
		TransactionGetRangeRequests:               s.TransactionGetRangeRequests,
		RecoveredPanics:                           s.RecoveredPanics,
		RecoveredPanicsConsecutiveMax:             s.RecoveredPanicsConsecutiveMax,
		ClientConnectionFailures:                  s.ClientConnectionFailures,
		CoordinatorChanges:                        s.CoordinatorChanges,
		ReadLatency:                               fromClientLatencyStats(s.ReadLatency),
		CommitLatency:                             fromClientLatencyStats(s.CommitLatency),
		GRVLatency:                                fromClientLatencyStats(s.GRVLatency),
		TransactionLatency:                        fromClientLatencyStats(s.TransactionLatency),
	}
}

// Metrics returns the database's operational counters and latency distributions,
// so a facade Database can be passed to fdbmetrics.Handler.
func (db Database) Metrics() MetricsSnapshot {
	if db.d == nil || db.d.inner == nil {
		return MetricsSnapshot{}
	}
	return fromClientMetricsSnapshot(db.d.inner.Metrics())
}
