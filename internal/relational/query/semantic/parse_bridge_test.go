package semantic

import "testing"

func TestFromUidContext_Nil(t *testing.T) {
	t.Parallel()
	if id := FromUidContext(nil, false); !id.IsZero() {
		t.Fatalf("nil ctx should produce zero Identifier, got %q", id)
	}
}
