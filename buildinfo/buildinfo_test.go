package buildinfo

import (
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	saved := commit
	t.Cleanup(func() { commit = saved })

	commit = func() string { return "0123456789abcdef0123456789abcdef01234567" }
	if Version() != "0123456789ab" || Commit() != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("stamped: Version %q Commit %q", Version(), Commit())
	}

	commit = func() string { return "" }
	v := Version()
	if !strings.HasPrefix(v, "dev-") || v != Version() {
		t.Fatalf("unstamped: Version %q, want a stable dev-<start>", v)
	}
	if Commit() != "" {
		t.Fatalf("unstamped: Commit %q", Commit())
	}
}
