package keyspace

import "testing"

func TestValidateDatabasePath(t *testing.T) {
	t.Parallel()
	valid := []string{"/FRL/db", "/domain/db", "/a/b/c"}
	for _, p := range valid {
		if err := ValidateDatabasePath(p); err != nil {
			t.Errorf("ValidateDatabasePath(%q): unexpected error: %v", p, err)
		}
	}
	invalid := []string{"", "noslash", "db/sub", "/", "/trailing/"}
	for _, p := range invalid {
		if err := ValidateDatabasePath(p); err == nil {
			t.Errorf("ValidateDatabasePath(%q): expected error, got nil", p)
		}
	}
}

func TestScopePrefixOrEmpty(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in, want string
	}{
		{"/tenant-a", "/tenant-a"},
		{"/tenant-a/sub", "/tenant-a/sub"},
		{"/tenant-a/", "/tenant-a/"},
		// The two spellings that scope nothing.
		{"", ""},
		{"/", ""},
	}
	for _, c := range cases {
		if got := ScopePrefixOrEmpty(c.in); got != c.want {
			t.Errorf("ScopePrefixOrEmpty(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
