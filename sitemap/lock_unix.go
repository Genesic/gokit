//go:build unix

package sitemap

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lock takes dir's flock: no lock file, and the kernel drops it when the
// process ends, however it ends.
func lock(dir string) (func(), error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		d.Close()
		return nil, lockError(dir, err)
	}
	return func() { d.Close() }, nil
}

// lockError is ErrLocked only when another holds the lock; any other failure
// (a filesystem without flock) is reported as it is, not as a run to wait out.
func lockError(dir string, err error) error {
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("%w on %s", ErrLocked, dir)
	}
	return fmt.Errorf("sitemap: lock %s: %w", dir, err)
}
