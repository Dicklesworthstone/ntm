//go:build linux || darwin

package rotation

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

// The rendezvous inode is never removed. A contender must not lock an orphaned
// inode while another process opens a replacement at the same path.
func tryLifecycleFileLock(path string) (func() error, error) {
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	held, err := file.Stat()
	if err == nil {
		stat, ok := held.Sys().(*syscall.Stat_t)
		if !ok || !held.Mode().IsRegular() || held.Mode().Perm()&0o022 != 0 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
			err = errors.New("lifecycle lease must be an owned, non-shared regular file with one link")
		}
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
			return nil, ErrLifecycleLeaseHeld
		}
		return nil, err
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(held, current) {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = file.Close()
		return nil, errors.New("lifecycle lease file changed during acquisition")
	}
	var once sync.Once
	var releaseErr error
	return func() error {
		once.Do(func() {
			releaseErr = errors.Join(syscall.Flock(fd, syscall.LOCK_UN), file.Close())
		})
		return releaseErr
	}, nil
}
