package history

import (
	"sync"

	"github.com/Dicklesworthstone/ntm/internal/redaction"
)

var (
	// redactionConfig holds the global redaction config for history writes.
	// If nil, redaction is disabled.
	redactionConfig *redaction.Config
	redactionMu     sync.RWMutex
)

// SetRedactionConfig sets the global redaction config for history writes.
// Pass nil to disable redaction.
func SetRedactionConfig(cfg *redaction.Config) {
	redactionMu.Lock()
	defer redactionMu.Unlock()
	if cfg != nil {
		// bd-pmdpn: deep-copy reference-typed fields so a caller
		// mutating cfg after Set cannot reach into stored state.
		c := cfg.DeepCopy()
		redactionConfig = &c
	} else {
		redactionConfig = nil
	}
}

// RedactEntry applies the global history policy to a copy of the entry.
func RedactEntry(entry *HistoryEntry) *HistoryEntry {
	redactionMu.RLock()
	cfg := redactionConfig
	redactionMu.RUnlock()
	return RedactEntryWithConfig(entry, cfg)
}

// RedactEntryWithConfig also lets a project-scoped caller sanitize its entry
// before Append applies the process-wide history policy. Both block and warn
// redact for persistence, even when delivery is refused or allowed unchanged.
func RedactEntryWithConfig(entry *HistoryEntry, cfg *redaction.Config) *HistoryEntry {
	if entry == nil || cfg == nil || cfg.Mode == redaction.ModeOff {
		return entry
	}

	policy := *cfg
	if policy.Mode == redaction.ModeWarn || policy.Mode == redaction.ModeBlock {
		policy.Mode = redaction.ModeRedact
	}
	redacted := *entry
	redacted.Prompt = redaction.ScanAndRedact(entry.Prompt, policy).Output
	if entry.Error != "" {
		redacted.Error = redaction.ScanAndRedact(entry.Error, policy).Output
	}
	return &redacted
}
