package fdb

import (
	"crypto/tls"
	"log/slog"
	"time"

	oteltrace "go.opentelemetry.io/otel/trace"

	"fdb.dev/internal/fdbgo/client"
)

// Option configures a database opened via OpenDatabase / OpenWithConnectionString /
// OpenDatabaseFromConfig (e.g. WithTLSConfig, WithDialFunc).
type Option func(*openOptions)

type openOptions struct {
	clientOpts []client.Option
}

func toClientOptions(opts []Option, apiVer int) []client.Option {
	var oo openOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&oo)
		}
	}
	// Thread the selected API version into the client (RFC-149).
	oo.clientOpts = append(oo.clientOpts, client.WithAPIVersion(apiVer))
	return oo.clientOpts
}

// WithTLSConfig connects to the cluster over TLS using a standard
// *crypto/tls.Config (in-memory certs, GetClientCertificate rotation, custom
// VerifyPeerCertificate, cipher/version policy). It takes precedence over the
// FDB_TLS_* environment / cluster-file ":tls" resolution and enables TLS even
// when the cluster string lacks ":tls". It keeps Go's verification, including the
// per-dial host-name check libfdb_c does not make.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithTLSConfig(cfg))
	}
}

// WithDialFunc overrides the dialer used for every connection (advanced / tests).
func WithDialFunc(fn DialFunc) Option {
	return func(o *openOptions) {
		var cfn client.DialFunc
		if fn != nil {
			cfn = client.DialFunc(fn)
		}
		o.clientOpts = append(o.clientOpts, client.WithDialFunc(cfn))
	}
}

// WithCoalesceDelay sets each connection's timer-based batch delay bounds (default
// 0, 0 on D-NG; 10/20 µs on WithLegacyWriter(); the last linger/coalesce option wins).
func WithCoalesceDelay(minDelay, maxDelay time.Duration) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithCoalesceDelay(minDelay, maxDelay))
	}
}

// WithAdaptiveLinger configures Nagle-style adaptive linger on the D-NG writer
// (0 disables; the last linger/coalesce option wins; RFC-282).
func WithAdaptiveLinger(d time.Duration) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithAdaptiveLinger(d))
	}
}

// WithRangeByteCeiling bounds how many bytes a single GetRange may materialize
// before it fails with a *RangeMaterializationLimitError, instead of OOM-ing
// on a runaway unbounded scan. n ≤ 0 (the default) is UNLIMITED, matching libfdb_c.
// An opt-in OOM safety valve; for large result sets prefer the bounded Iterator()
// (which honors StreamingMode). RFC-115 §2.
func WithRangeByteCeiling(n int64) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithRangeByteCeiling(n))
	}
}

// WithTracingSampleRate sets the fraction (0.0–1.0) of transactions whose trace span
// is flagged sampled. Default 0.0 matches C++ TRACING_SAMPLE_RATE — every transaction
// still carries a real (randomly-generated, wire-faithful) SpanContext, flagged
// unsampled. RFC-115 §4.
func WithTracingSampleRate(rate float64) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithTracingSampleRate(rate))
	}
}

// Tracer is an OpenTelemetry tracer used by [WithTracer] and [Config.Tracer].
type Tracer = oteltrace.Tracer

// WithTracer sets the application-owned OpenTelemetry tracer for client spans.
// WithTracingSampleRate gates sampling before the provider's sampler; nil
// disables export without constructing OTel contexts or spans. Managed Transact
// and ReadTransact helpers end spans on every exit, whereas raw
// CreateTransaction handles require commit, OnError, Reset, or Cancel (always
// Cancel or Reset uncommitted handles). Tracer and span-processor callbacks run
// synchronously and must not call transaction methods (including Reset/Cancel);
// the application owns provider flushing and shutdown (Database.Close does not
// shut it down). See also [client.WithTracer] for sampling, span ownership, and
// callback restrictions.
func WithTracer(t oteltrace.Tracer) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithTracer(t))
	}
}

// WithLogger sets the per-handle logger for operational events (transaction
// retries, commit_unknown_result — RFC-097). nil (the default) uses
// slog.Default(), so zero-config apps keep slog.SetDefault; the per-handle
// option exists for multi-tenant hosts and tests.
func WithLogger(l *slog.Logger) Option {
	return func(o *openOptions) {
		o.clientOpts = append(o.clientOpts, client.WithLogger(l))
	}
}

// ClusterFile represents a parsed FoundationDB cluster file or connection string.
// Format: "<description>:<id>@<host>:<port>[,<host>:<port>...]".
type ClusterFile struct {
	Description  string
	ID           string
	Coordinators []string // "host:port" addresses for TCP connection (":tls" suffix stripped)
	UseTLS       bool     // true when coordinators carry the ":tls" suffix
}
