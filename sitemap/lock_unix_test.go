//go:build unix

package sitemap

import (
	"errors"
	"syscall"
	"testing"
)

// Only a lock held by another run is ErrLocked; a filesystem without locks is
// an error to see, not a run to wait out.
func TestLockError(t *testing.T) {
	if err := lockError("d", syscall.EWOULDBLOCK); !errors.Is(err, ErrLocked) {
		t.Errorf("EWOULDBLOCK: %v", err)
	}
	if err := lockError("d", syscall.ENOLCK); errors.Is(err, ErrLocked) || !errors.Is(err, syscall.ENOLCK) {
		t.Errorf("ENOLCK: %v", err)
	}
}
