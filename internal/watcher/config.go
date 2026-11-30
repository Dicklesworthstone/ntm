// Package watcher provides file watching with debouncing using fsnotify.
// config.go provides helper functions to create watchers from config.
package watcher

import (
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
)

// FileReservationConfigValues holds the values needed to configure a FileReservationWatcher.
// This struct avoids import cycles by using primitive types instead of config.FileReservationConfig.
type FileReservationConfigValues struct {
	Enabled               bool
	AutoReserve           bool
	AutoReleaseIdleMin    int
	NotifyOnConflict      bool
	ExtendOnActivity      bool
	DefaultTTLMin         int
	PollIntervalSec       int
	CaptureLinesForDetect int
	Debug                 bool
}

// NewFileReservationWatcherFromConfig creates a FileReservationWatcher configured
// from the provided config values.
//
// The dashboard resolves ownership from the target project and the observed
// tmux pane generation. The historical agentName argument is retained for
// caller compatibility; a name alone cannot authorize a pane mutation.
func NewFileReservationWatcherFromConfig(
	cfg FileReservationConfigValues,
	client *agentmail.Client,
	projectDir string,
	agentName string,
	sessionName string,
	conflictCallback ConflictCallback,
) *FileReservationWatcher {
	if !cfg.Enabled {
		return nil
	}

	opts := []FileReservationWatcherOption{
		WithWatcherClient(client),
		WithProjectDir(projectDir),
		WithSessionFilter(sessionName),
		WithAutoReserve(cfg.AutoReserve),
		WithExtendOnActivity(cfg.ExtendOnActivity),
		WithDebug(cfg.Debug),
	}

	// Apply poll interval from config
	if cfg.PollIntervalSec > 0 {
		opts = append(opts, WithReservationPollInterval(time.Duration(cfg.PollIntervalSec)*time.Second))
	}

	// Apply idle timeout from config
	if cfg.AutoReleaseIdleMin > 0 {
		opts = append(opts, WithIdleTimeout(time.Duration(cfg.AutoReleaseIdleMin)*time.Minute))
	}

	// Apply TTL from config
	if cfg.DefaultTTLMin > 0 {
		opts = append(opts, WithReservationTTL(time.Duration(cfg.DefaultTTLMin)*time.Minute))
	}

	// Apply capture lines from config
	if cfg.CaptureLinesForDetect > 0 {
		opts = append(opts, WithCaptureLines(cfg.CaptureLinesForDetect))
	}

	// Notification is a real event even when no optional logging callback is
	// installed. Publish a detached snapshot before invoking caller code.
	if cfg.NotifyOnConflict {
		opts = append(opts, WithConflictCallback(func(conflict FileConflict) {
			publishFileConflict(projectDir, conflict)
			if conflictCallback != nil {
				conflictCallback(conflict)
			}
		}))
	}

	w := NewFileReservationWatcher(opts...)
	w.paneBindings = make(map[string]reservationPaneBinding)
	return w
}
