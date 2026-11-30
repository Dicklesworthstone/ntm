//go:build !linux && !darwin

package rotation

import "errors"

func tryLifecycleFileLock(string) (func() error, error) {
	return nil, errors.New("cross-process pane lifecycle leases are supported on Linux and macOS only")
}
