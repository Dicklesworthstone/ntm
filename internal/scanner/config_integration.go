// Package scanner provides UBS scanner integration with config support.
package scanner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/config"
)

// NewScannerWithConfig creates a new Scanner using config for UBS path.
// When UBSPath is configured, it expands leading ~ and validates that the
// binary is resolvable/executable via exec.LookPath, returning ErrNotInstalled
// on failure so CLI/robot callers preserve exit-code-2 NOT_IMPLEMENTED semantics.
func NewScannerWithConfig(cfg *config.ScannerConfig) (*Scanner, error) {
	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.UBSPath); trimmed != "" {
			resolved := config.ExpandHome(trimmed)
			path, err := exec.LookPath(resolved)
			if err != nil {
				return nil, fmt.Errorf("%w: %s", ErrNotInstalled, resolved)
			}
			return &Scanner{binaryPath: path}, nil
		}
	}
	return New()
}

// IsAvailableWithConfig reports whether UBS is available using cfg.UBSPath
// when configured, falling back to PATH lookup via IsAvailable.
func IsAvailableWithConfig(cfg *config.ScannerConfig) bool {
	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.UBSPath); trimmed != "" {
			_, err := exec.LookPath(config.ExpandHome(trimmed))
			return err == nil
		}
	}
	return IsAvailable()
}

// QuickScanWithConfig runs a scan using cfg.UBSPath (when configured) and
// returns (nil, nil) if UBS is not installed.
func QuickScanWithConfig(ctx context.Context, path string, opts ScanOptions, cfg *config.ScannerConfig) (*ScanResult, error) {
	s, err := NewScannerWithConfig(cfg)
	if err != nil {
		if errors.Is(err, ErrNotInstalled) {
			return nil, nil
		}
		return nil, err
	}
	return s.Scan(ctx, path, opts)
}
