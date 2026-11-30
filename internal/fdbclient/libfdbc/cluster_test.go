//go:build cgo && libfdbc

package libfdbc_test

import (
	"context"
	"os"
	"testing"
	"time"

	foundationdbtc "fdb.dev/pkg/testcontainers/foundationdb"
)

// startCluster is shared by the cross-client differentials in this package. The
// record-layer gold gate (tests/libfdbcdiff) keeps its own copy because it lives
// outside the L1/L2 fdb-client roots.
func startCluster(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// WithDirectIP gives the container a direct bridge IP whose advertised
	// public_address matches what clients dial — required for the libfdb_c client,
	// whose FlowTransport asserts canonicalRemotePort == peerAddress.port (the
	// pure-Go client tolerates port-mapping, libfdb_c does not). ClusterFile then
	// returns that internal bridge-IP file, usable by BOTH clients.
	container, err := foundationdbtc.Run(ctx, "", foundationdbtc.WithDirectIP())
	if err != nil {
		if foundationdbtc.SkipWithoutDocker(err) {
			t.Skipf("FDB not available (no Docker): %v", err)
		}
		t.Fatalf("FDB container startup failed: %v", err)
	}
	t.Cleanup(func() { foundationdbtc.TeardownT(t, container) })
	content, err := container.ClusterFile(ctx)
	if err != nil {
		t.Fatalf("cluster file: %v", err)
	}
	f, err := os.CreateTemp(t.TempDir(), "fdb_cluster_*.txt")
	if err != nil {
		t.Fatalf("temp cluster file: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write cluster file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close cluster file: %v", err)
	}
	return f.Name()
}
