//go:build unix

package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// createFIFO creates a named pipe (FIFO) at the given path.
func createFIFO(path string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeNamedPipe == 0 {
			return fmt.Errorf("refusing to replace existing non-FIFO %q", path)
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove stale FIFO %q: %w", path, err)
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("inspect FIFO path %q: %w", path, err)
	}

	if err := syscall.Mkfifo(path, 0o600); err != nil {
		return fmt.Errorf("create FIFO %q: %w", path, err)
	}
	return nil
}

// openPaneStreamFIFO opens a pane stream FIFO so that closing it interrupts a
// pending Read and releases the descriptor on every Unix platform.
//
// O_RDWR lets the open return before pipe-pane's writer arrives and keeps the
// FIFO from reporting EOF between writers. os.OpenFile never adds a FIFO to the
// darwin kqueue poller (golang/go#24164), so a Read there blocks in read(2), and
// Close neither wakes that read nor closes the descriptor while it is pending:
// a stopped stream kept its reader goroutine and descriptor, and Stop waited for
// them forever (bd-9lap9). os.NewFile does add a descriptor that is already
// non-blocking to the poller, on darwin and Linux alike, so Close wakes the Read
// with os.ErrClosed. The defect Go avoids on darwin, no kqueue event when the
// last writer closes, cannot matter here: this descriptor is itself a writer,
// so the FIFO never reaches EOF.
func openPaneStreamFIFO(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		_ = file.Close()
		return nil, fmt.Errorf("pane stream path %q is not a FIFO", path)
	}
	// Outside the poller a non-blocking Read returns EAGAIN instead of waiting
	// for output, and deadlines are supported exactly when the poller has it.
	if err := file.SetReadDeadline(time.Time{}); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("pane stream FIFO %q is not pollable: %w", path, err)
	}
	return file, nil
}

func openLaunchEnvironmentWriter(ctx context.Context, path string) (*os.File, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
		if err == nil {
			info, statErr := file.Stat()
			if statErr != nil || info.Mode()&os.ModeNamedPipe == 0 {
				_ = file.Close()
				return nil, errors.New("recovery environment transport is not a pipe")
			}
			return file, nil
		}
		if !errors.Is(err, syscall.ENXIO) {
			return nil, err
		}
		if err := waitForSendDelay(ctx, 10*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

// writeLaunchEnvironment writes the whole script, waiting while the FIFO is
// full. Go polls FIFOs on Linux but not on darwin (golang/go#24164), where a
// full FIFO returns EAGAIN instead of blocking until the reader drains it.
func writeLaunchEnvironment(ctx context.Context, writer *os.File, script string) error {
	for script != "" {
		n, err := writer.WriteString(script)
		script = script[n:]
		if err == nil {
			continue
		}
		if !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if err := waitForSendDelay(ctx, 10*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func openLaunchEnvironmentAbort(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		_ = file.Close()
		return nil, errors.New("recovery environment transport is not a pipe")
	}
	return file, nil
}

// OpenLaunchEnvironmentFile avoids following a last-component symlink or
// blocking on a substituted FIFO while opening an operator-owned recovery file.
// Callers still verify permissions, size, and identity against their Lstat.
func OpenLaunchEnvironmentFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open private recovery environment file")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("recovery environment file is not a regular file")
	}
	return file, nil
}
