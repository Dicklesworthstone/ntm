//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package rotation

import (
	"errors"
	"os"
)

func validateLifecycleDirOwner(os.FileInfo) error {
	return errors.New("cross-process pane lifecycle leases are supported on Unix platforms only")
}

func tryLifecycleFileLock(string) (func() error, error) {
	return nil, errors.New("cross-process pane lifecycle leases are supported on Unix platforms only")
}

func probeLifecycleFileLock(string) (bool, error) {
	return true, errors.New("cross-process pane lifecycle leases are supported on Unix platforms only")
}
