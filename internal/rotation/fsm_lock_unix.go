//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package rotation

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

func validateLifecycleDirOwner(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return errors.New("lifecycle lease directory must be owned by the current user")
	}
	return nil
}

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

// probeLifecycleFileLock checks whether another process currently holds an
// exclusive lifecycle lease without creating files or contending with other
// read-only probes. It acquires only a brief shared lock (LOCK_SH|LOCK_NB),
// failing closed if the lock file is tampered with or unreadable.
func probeLifecycleFileLock(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return true, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return true, errors.New("lifecycle lease must be an owned, non-shared regular file with one link")
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		return true, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	held, err := file.Stat()
	if err != nil {
		return true, err
	}
	heldStat, ok := held.Sys().(*syscall.Stat_t)
	if !ok || !os.SameFile(info, held) || !held.Mode().IsRegular() || held.Mode().Perm()&0o022 != 0 || heldStat.Uid != uint32(os.Geteuid()) || heldStat.Nlink != 1 {
		return true, errors.New("lifecycle lease file changed during probe")
	}
	if err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
			return true, nil
		}
		return true, err
	}
	current, lstatErr := os.Lstat(path)
	unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
	if lstatErr != nil || !os.SameFile(held, current) {
		return true, errors.New("lifecycle lease file changed during probe")
	}
	if unlockErr != nil {
		return true, unlockErr
	}
	return false, nil
}
